//go:build darwin

package mac

import (
	"io/fs"
	"os"
	"path/filepath"
)

// macOS compiles text recognition's models for each app at its first
// reading, which takes many seconds, and keeps them in the app's caches.
// When the disk is short of space it empties that cache, and a process
// that is running then fails every reading (ErrModels). The files are
// small; with a copy of them put back, a running process reads again at
// once and a fresh one reads without compiling.

// modelCache is where macOS keeps this app's compiled recognition models:
// in its caches, under the app's bundle id, or the program's name when it
// runs outside an app bundle.
func modelCache() string {
	var id string
	WithPool(func() {
		id = goString(send(send(class("NSBundle"), "mainBundle"), "bundleIdentifier"))
	})
	if id == "" {
		id = filepath.Base(os.Args[0])
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, "Library", "Caches", id, "com.apple.e5rt.e5bundlecache")
}

// SaveModels copies this app's compiled recognition models into dir: each
// file dir lacks or holds at another size. It removes nothing from dir, so
// a cache emptied in part costs the copy nothing. It returns how many
// files it wrote.
func SaveModels(dir string) (int, error) { return copyNew(modelCache(), dir) }

// RestoreModels puts the copy in dir back where macOS keeps the compiled
// models: each file missing there. It returns how many it put back.
func RestoreModels(dir string) (int, error) { return copyNew(dir, modelCache()) }

// copyNew copies the regular files under from that to lacks or holds at
// another size, making their folders.
func copyNew(from, to string) (n int, err error) {
	if from == "" || to == "" {
		return 0, nil
	}
	err = filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil // a file gone while walking is one the next copy takes
		}
		rel, err := filepath.Rel(from, p)
		if err != nil {
			return err
		}
		src, err := d.Info()
		if err != nil {
			return nil
		}
		dst := filepath.Join(to, rel)
		if have, err := os.Stat(dst); err == nil && have.Size() == src.Size() {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		tmp := dst + ".part"
		if err := os.WriteFile(tmp, b, 0o600); err != nil {
			return err
		}
		if err := os.Rename(tmp, dst); err != nil {
			return err
		}
		n++
		return nil
	})
	if os.IsNotExist(err) {
		err = nil
	}
	return n, err
}
