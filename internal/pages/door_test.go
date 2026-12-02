package pages

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestDoorRoutesOwnerCRUDAndList(t *testing.T) {
	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	var calls [][]string
	d := &pageDoor{
		bin:      "/fake/cccd",
		cooldown: time.Minute,
		run: func(_ context.Context, _ string, args []string, stdin []byte) ([]byte, int, error) {
			calls = append(calls, append([]string(nil), args...))
			switch args[1] {
			case "get":
				if args[3] == "missing" {
					return []byte(`{"found":false}`), 0, nil
				}
				return []byte(`{"key":"rec.1","value":{"schema":"s@1","data":{"ok":true}},"version":3,"updated_at":123}`), 0, nil
			case "put":
				var v Value
				if err := json.Unmarshal(stdin, &v); err != nil || v.Schema != "s@1" {
					t.Fatalf("bad stdin: %q %v", string(stdin), err)
				}
				return []byte(`{"version":4}`), 0, nil
			case "del":
				return []byte(`{"deleted":true}`), 0, nil
			case "list":
				return []byte(`{"keys":[{"key":"rec.1","value":{"schema":"s@1","data":{}},"version":1}],"cursor":null}`), 0, nil
			default:
				return nil, 75, nil
			}
		},
	}
	c := &Client{Base: srv.URL, Slug: "meetings-test", Bearer: "alice:tok", door: d}
	ctx := context.Background()

	o, err := c.Record(ctx, "rec.1")
	if err != nil || o.Version != 3 || o.Value.Schema != "s@1" {
		t.Fatalf("Record: %+v %v", o, err)
	}
	if _, err := c.Record(ctx, "missing"); Code(err) != "no_such_object" {
		t.Fatalf("missing Record: want no_such_object, got %v", err)
	}
	v, err := c.CAS(ctx, "rec.1", "s@1", map[string]bool{"ok": true}, 3)
	if err != nil || v != 4 {
		t.Fatalf("CAS: %d %v", v, err)
	}
	if err := c.Delete(ctx, "rec.1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	all, err := c.List(ctx, "rec.")
	if err != nil || len(all) != 1 || all[0].Key != "rec.1" {
		t.Fatalf("List: %+v %v", all, err)
	}
	if httpHits.Load() != 0 {
		t.Fatalf("expected 0 HTTP hits, got %d", httpHits.Load())
	}
	if len(calls) != 5 {
		t.Fatalf("expected 5 door calls, got %d", len(calls))
	}
}

func TestDoorConflictAndFallback(t *testing.T) {
	var httpHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"key":"rec.2","value":{"schema":"s@1","data":{}},"version":2}`))
	}))
	defer srv.Close()

	now := time.Unix(1000, 0)
	d := &pageDoor{
		bin:      "/fake/cccd",
		cooldown: 30 * time.Second,
		now:      func() time.Time { return now },
		run: func(_ context.Context, _ string, args []string, _ []byte) ([]byte, int, error) {
			if args[1] == "put" {
				return []byte(`{"error":"conflict","code":"version_conflict","version":9}`), 4, nil
			}
			return []byte(`{"error":"down","code":"door_unavailable"}`), 75, nil
		},
	}
	c := &Client{Base: srv.URL, Slug: "meetings-test", Bearer: "alice:tok", door: d}
	ctx := context.Background()

	_, err := c.CAS(ctx, "rec.2", "s@1", map[string]int{"x": 1}, 1)
	var pe *Error
	if !errors.As(err, &pe) || pe.Status != 409 || pe.Code != "version_conflict" || pe.Version != 9 {
		t.Fatalf("conflict: got %v", err)
	}
	if httpHits.Load() != 0 {
		t.Fatalf("conflict must not fall back to HTTP")
	}

	o, err := c.Record(ctx, "rec.2")
	if err != nil || o.Version != 2 {
		t.Fatalf("fallback Record: %+v %v", o, err)
	}
	if httpHits.Load() != 1 {
		t.Fatalf("expected 1 HTTP fallback hit, got %d", httpHits.Load())
	}
}
