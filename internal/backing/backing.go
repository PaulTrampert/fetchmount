// Package backing stores hydrated file content locally.
//
// M0 uses a cache directory keyed by node ID under the profile's state
// directory. M1 replaces it with the shadowed-directory store (PLAN.md §6),
// behind the same small API.
package backing

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

// Dir is a node-ID-keyed content store.
type Dir struct {
	root string
}

// Open creates (if needed) and opens a store rooted at dir, and removes any
// temporary files left over from a previous run.
func Open(dir string) (*Dir, error) {
	d := &Dir{root: dir}
	for _, sub := range []string{"content", "tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return nil, err
		}
	}
	tmps, err := os.ReadDir(filepath.Join(dir, "tmp"))
	if err != nil {
		return nil, err
	}
	for _, e := range tmps {
		os.Remove(filepath.Join(dir, "tmp", e.Name()))
	}
	return d, nil
}

// Path returns where the content of node id lives.
func (d *Dir) Path(id int64) string {
	return filepath.Join(d.root, "content", strconv.FormatInt(id, 10))
}

// Exists reports whether content for id is present.
func (d *Dir) Exists(id int64) bool {
	_, err := os.Stat(d.Path(id))
	return err == nil
}

// OpenFile opens the content of id for reading.
func (d *Dir) OpenFile(id int64) (*os.File, error) {
	return os.Open(d.Path(id))
}

// CreateTemp creates a temporary file for downloading the content of id.
func (d *Dir) CreateTemp(id int64) (*os.File, error) {
	return os.CreateTemp(filepath.Join(d.root, "tmp"), fmt.Sprintf("%d-*", id))
}

// Commit syncs tmp and atomically makes it the content of id. tmp is closed.
func (d *Dir) Commit(tmp *os.File, id int64) error {
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), d.Path(id)); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

// Discard closes and removes a temporary file.
func (d *Dir) Discard(tmp *os.File) {
	tmp.Close()
	os.Remove(tmp.Name())
}

// Remove deletes the content of id, if any.
func (d *Dir) Remove(id int64) error {
	err := os.Remove(d.Path(id))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Root returns the store's root directory.
func (d *Dir) Root() string { return d.root }
