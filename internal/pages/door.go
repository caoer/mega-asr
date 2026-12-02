package pages

// The host's page door (`cccd page`):
// when the local daemon holds a live socket on the page, reads are answered from
// its in-memory copy and plain writes ride that socket, costing the page store
// no HTTP request. Exit 75 (or no presence file / no cccd binary / an unsent
// write) falls back to the direct HTTP path in client.go.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	doorTimeout  = 35 * time.Second // doorclient.DefaultWait (30s) + margin
	doorCooldown = 30 * time.Second // skip re-probing a missing/refusing door briefly; recover in daemons
)

// errDoorFallback signals that the page door did not serve the call and nothing
// was sent to the store; the caller should take its HTTP path.
var errDoorFallback = errors.New("page door unavailable")

type pageDoor struct {
	bin      string // explicit cccd path (optional; empty auto-discovers)
	uccHome  string // override UCC_HOME for run/page-door.json (optional)
	run      func(ctx context.Context, bin string, args []string, stdin []byte) (stdout []byte, exitCode int, err error)
	cooldown time.Duration
	now      func() time.Time

	mu        sync.Mutex
	shutUntil time.Time
}

func defaultDoor() *pageDoor {
	if os.Getenv("PAGE_DATA_DOOR") == "off" || os.Getenv("MEGAMEET_PAGE_DOOR") == "off" {
		return nil
	}
	return &pageDoor{cooldown: doorCooldown}
}

func (c *Client) getDoor() *pageDoor {
	if c.DoorOff {
		return nil
	}
	c.doorOnce.Do(func() {
		if c.door == nil {
			c.door = defaultDoor()
		}
	})
	return c.door
}

func (d *pageDoor) clock() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func (d *pageDoor) shut() {
	cd := d.cooldown
	if cd <= 0 {
		cd = doorCooldown
	}
	d.mu.Lock()
	d.shutUntil = d.clock().Add(cd)
	d.mu.Unlock()
}

func (d *pageDoor) homeDir() string {
	if d.uccHome != "" {
		return d.uccHome
	}
	if dir := os.Getenv("UCC_HOME"); dir != "" {
		return dir
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".local", "share", "ucc")
	}
	return ""
}

func (d *pageDoor) findBin() string {
	if d.bin != "" {
		return d.bin
	}
	if p, err := exec.LookPath("cccd"); err == nil {
		return p
	}
	var candidates []string
	if h := d.homeDir(); h != "" {
		candidates = append(candidates, filepath.Join(h, "bin", "cccd"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", "cccd"))
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return c
		}
	}
	return ""
}

func isLoopbackBase(base string) bool {
	u, err := url.Parse(base)
	if err != nil {
		return false
	}
	h := u.Hostname()
	return h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func (d *pageDoor) open(c *Client) (bin, login string, ok bool) {
	if d == nil || c.Bearer == "" {
		return "", "", false
	}
	login, _, hasSep := strings.Cut(c.Bearer, ":")
	if !hasSep || login == "" {
		return "", "", false
	}
	d.mu.Lock()
	shut := d.clock().Before(d.shutUntil)
	d.mu.Unlock()
	if shut {
		return "", "", false
	}
	if d.run != nil {
		return d.bin, login, true
	}
	if isLoopbackBase(c.Base) {
		return "", "", false
	}
	h := d.homeDir()
	if h == "" {
		d.shut()
		return "", "", false
	}
	if _, err := os.Stat(filepath.Join(h, "run", "page-door.json")); err != nil {
		d.shut()
		return "", "", false
	}
	bin = d.findBin()
	if bin == "" {
		d.shut()
		return "", "", false
	}
	return bin, login, true
}

func execDoor(ctx context.Context, bin string, args []string, stdin []byte) ([]byte, int, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.Bytes(), 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return stdout.Bytes(), ee.ExitCode(), nil
	}
	return nil, -1, err
}

func (d *pageDoor) call(ctx context.Context, c *Client, stdin []byte, args ...string) ([]byte, error) {
	bin, login, ok := d.open(c)
	if !ok {
		return nil, errDoorFallback
	}
	full := append([]string{"page"}, args...)
	full = append(full, "--base", c.Base, "--login", login)

	dctx, cancel := context.WithTimeout(ctx, doorTimeout)
	defer cancel()

	runner := d.run
	if runner == nil {
		runner = execDoor
	}
	out, code, err := runner(dctx, bin, full, stdin)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		d.shut()
		return nil, errDoorFallback
	}
	trimmed := bytes.TrimSpace(out)
	switch code {
	case 0:
		if len(trimmed) == 0 || !json.Valid(trimmed) {
			d.shut()
			return nil, errDoorFallback
		}
		return trimmed, nil
	case 1, 4:
		var e struct {
			Error   string `json:"error"`
			Code    string `json:"code"`
			Version int    `json:"version"`
		}
		if json.Unmarshal(trimmed, &e) != nil || e.Code == "" || e.Code == "door_unavailable" {
			d.shut()
			return nil, errDoorFallback
		}
		if e.Code == "unsent" {
			return nil, errDoorFallback
		}
		return nil, &Error{
			Status:  doorStatusForCode(e.Code, code),
			Code:    e.Code,
			Message: e.Error,
			Version: e.Version,
		}
	case 75:
		d.shut()
		return nil, errDoorFallback
	default:
		d.shut()
		return nil, errDoorFallback
	}
}

func doorStatusForCode(code string, exitCode int) int {
	switch code {
	case "version_conflict":
		return 409
	case "no_such_page", "no_such_object":
		return 404
	case "unauthorized", "page_locked":
		return 401
	case "not_owner", "data_disabled", "slug_entropy", "scope_mismatch", "role_insufficient", "csrf_header_required", "origin_mismatch", "not_creator":
		return 403
	case "too_many_writes", "too_many_hits", "too_many_upgrades", "too_many_sockets":
		return 429
	case "internal_error", "unlock_unavailable", "stale", "unacked", "view_error", "view_budget":
		return 503
	default:
		if exitCode == 4 {
			return 409
		}
		return 400
	}
}

func isDoorPrivateKey(key string) bool {
	return strings.HasPrefix(strings.ToLower(key), "private.")
}

func isDoorPrivatePrefix(prefix string) bool {
	lp := strings.ToLower(prefix)
	return strings.HasPrefix(lp, "private.") || strings.HasPrefix("private.", lp)
}

func isDoorWriteKey(key string) bool {
	return key != "release" && !strings.HasPrefix(key, "f.") && !isDoorPrivateKey(key)
}

func (d *pageDoor) record(ctx context.Context, c *Client, key string) (Object, error) {
	var o Object
	if strings.HasPrefix(key, "~") || isDoorPrivateKey(key) {
		return o, errDoorFallback
	}
	b, err := d.call(ctx, c, nil, "get", c.Slug, key)
	if err != nil {
		return o, err
	}
	var nf struct {
		Found *bool `json:"found"`
	}
	if json.Unmarshal(b, &nf) == nil && nf.Found != nil && !*nf.Found {
		return o, &Error{Status: 404, Code: "no_such_object", Message: "no such object"}
	}
	if err := json.Unmarshal(b, &o); err != nil {
		return o, fmt.Errorf("pages: door get %s: %w", key, err)
	}
	return o, nil
}

func (d *pageDoor) cas(ctx context.Context, c *Client, key string, body []byte, version int) (int, error) {
	if !isDoorWriteKey(key) {
		return 0, errDoorFallback
	}
	b, err := d.call(ctx, c, body, "put", c.Slug, key, "--v", strconv.Itoa(version))
	if err != nil {
		return 0, err
	}
	var out struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return 0, fmt.Errorf("pages: door put %s: %w", key, err)
	}
	return out.Version, nil
}

func (d *pageDoor) del(ctx context.Context, c *Client, key string) error {
	if !isDoorWriteKey(key) {
		return errDoorFallback
	}
	b, err := d.call(ctx, c, nil, "del", c.Slug, key)
	if err != nil {
		return err
	}
	var out struct {
		Deleted *bool `json:"deleted"`
	}
	if err := json.Unmarshal(b, &out); err != nil || out.Deleted == nil {
		return fmt.Errorf("pages: door delete %s: bad answer", key)
	}
	if !*out.Deleted {
		return &Error{Status: 404, Code: "no_such_object", Message: "no such object"}
	}
	return nil
}

func (d *pageDoor) list(ctx context.Context, c *Client, prefix string) ([]Object, error) {
	if isDoorPrivatePrefix(prefix) {
		return nil, errDoorFallback
	}
	var all []Object
	after := ""
	for {
		args := []string{"list", c.Slug, "--values", "--limit", "100"}
		if prefix != "" {
			args = append(args, "--prefix", prefix)
		}
		if after != "" {
			args = append(args, "--after", after)
		}
		b, err := d.call(ctx, c, nil, args...)
		if err != nil {
			return nil, err
		}
		var page struct {
			Keys   []Object `json:"keys"`
			Cursor *string  `json:"cursor"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			return nil, fmt.Errorf("pages: door list %s: %w", prefix, err)
		}
		all = append(all, page.Keys...)
		if page.Cursor == nil || *page.Cursor == "" {
			return all, nil
		}
		after = *page.Cursor
	}
}
