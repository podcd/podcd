// Package atomicfile writes files via rename, so readers never see a partial write.
package atomicfile

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Write creates or replaces path with data, atomically, with the given mode.
func Write(path string, data []byte, mode os.FileMode) error {
	s, err := Stage(path, data, mode)
	if err != nil {
		return err
	}
	defer s.Discard()
	return s.Commit()
}

// Staged is a file written in full beside its target, not yet in place.
type Staged struct {
	tmp, path string
}

// Stage writes data to a temporary file in path's folder, syncs it and reads it back, so that a full disk or an
// unwritable folder fails here and not when the file is put in place. Commit or Discard it.
func Stage(path string, data []byte, mode os.FileMode) (*Staged, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return nil, err
	}
	s := &Staged{tmp: tmp.Name(), path: path}
	err = tmp.Chmod(mode)
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		var back []byte
		if back, err = os.ReadFile(s.tmp); err == nil && !bytes.Equal(back, data) {
			err = fmt.Errorf("%s reads back different from what was written", s.tmp)
		}
	}
	if err != nil {
		s.Discard()
		return nil, err
	}
	return s, nil
}

// Commit puts the staged file in place with one rename.
func (s *Staged) Commit() error {
	if err := os.Rename(s.tmp, s.path); err != nil {
		return err
	}
	// fsync the directory so the rename survives a power cut.
	if d, err := os.Open(filepath.Dir(s.path)); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// Discard removes the staged file; after a Commit there is nothing left to remove.
func (s *Staged) Discard() { _ = os.Remove(s.tmp) }

// Sweep removes the files a Stage for path left behind when its process died before Commit or Discard. Call
// it only while no other Stage for path can be in progress.
func Sweep(path string) error {
	dir, base := filepath.Split(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var errs []error
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "."+base+".tmp") {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !os.IsNotExist(err) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}
