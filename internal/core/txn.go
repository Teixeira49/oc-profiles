package core

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
)

// fileState is a file's bytes before a change, or its absence.
type fileState struct {
	path    string
	data    []byte
	existed bool
}

func captureFile(path string) (fileState, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return fileState{path: path}, nil
	}
	if err != nil {
		return fileState{}, err
	}
	return fileState{path: path, data: data, existed: true}, nil
}

// restore puts the file back as captured. A file that still holds the
// captured bytes is left alone.
func (f fileState) restore() error {
	cur, err := os.ReadFile(f.path)
	switch {
	case !f.existed:
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err := os.Remove(f.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	case err == nil && bytes.Equal(cur, f.data):
		return nil
	}
	return writeFileAtomic(f.path, f.data, 0o644)
}

// Transaction records the store files before a change so that a failed
// apply can be undone: the store files and, if apply already wrote it,
// opencode.json (from the backup apply made first).
type Transaction struct {
	paths      Paths
	files      []fileState
	dirExisted bool
}

// BeginTransaction captures profiles.json and templates.json (present or
// not) and whether the store directory exists.
func BeginTransaction(p Paths) (*Transaction, error) {
	t := &Transaction{paths: p, dirExisted: dirExists(p.StoreDir)}
	for _, path := range []string{p.ProfilesFile(), p.TemplatesFile()} {
		f, err := captureFile(path)
		if err != nil {
			return nil, err
		}
		t.files = append(t.files, f)
	}
	return t, nil
}

// restoreStore puts the store files back; files that did not exist are
// removed, and so is a store directory the change created (if empty).
func (t *Transaction) restoreStore() error {
	var errs []error
	for _, f := range t.files {
		if err := f.restore(); err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", f.path, err))
		}
	}
	if !t.dirExisted {
		_ = os.Remove(t.paths.StoreDir) // only succeeds when empty
	}
	return errors.Join(errs...)
}

// Rollback undoes a failed apply. res is what Apply returned with its error:
// when it carries a backup path, opencode.json may already have been
// replaced, so it is restored from that backup.
func (t *Transaction) Rollback(res ApplyResult) error {
	var errs []error
	if res.Backup != "" {
		data, err := os.ReadFile(res.Backup)
		if err == nil {
			if cur, rerr := os.ReadFile(t.paths.OpencodeJSON()); rerr != nil || !bytes.Equal(cur, data) {
				err = writeFileAtomic(t.paths.OpencodeJSON(), data, 0o644)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("opencode.json may differ from the store; restore it from %s (%v)", res.Backup, err))
		}
	}
	if err := t.restoreStore(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// RolledBackError is an apply failure whose changes were undone: the store
// files and opencode.json are as they were before. The one exception is the
// one-time SDD cleanup (store flag sddCleanup): if apply already deleted
// retired SDD prompt/skill files and the legacy snapshot, those deletions
// cannot be undone and are listed in RemovedFiles.
type RolledBackError struct {
	Err          error
	RemovedFiles []string // SDD files apply deleted before failing (not restored)
}

func (e *RolledBackError) Error() string { return e.Err.Error() + e.IrreversibleNote() }
func (e *RolledBackError) Unwrap() error { return e.Err }

// IrreversibleNote describes what the rollback could not undo, or "".
func (e *RolledBackError) IrreversibleNote() string {
	return irreversibleNote(e.RemovedFiles)
}

func irreversibleNote(files []string) string {
	if len(files) == 0 {
		return ""
	}
	return fmt.Sprintf("the one-time SDD cleanup is not reversible: %s already removed (%s) and the legacy snapshot may be gone",
		CountNoun(len(files), "retired SDD file"), strings.Join(files, ", "))
}

// RunTransaction captures the store, runs write (which saves the store files
// and returns the store to apply), then applies it. If write fails, the
// store files are restored. If apply fails, everything is rolled back and
// the returned error is a *RolledBackError wrapping the apply error; if the
// rollback itself fails, the error says what may be left inconsistent.
func RunTransaction(p Paths, write func() (*Store, error)) (ApplyResult, error) {
	t, err := BeginTransaction(p)
	if err != nil {
		return ApplyResult{}, err
	}
	s, err := write()
	if err != nil {
		if rbErr := t.restoreStore(); rbErr != nil {
			return ApplyResult{}, fmt.Errorf("%v; restoring the store also failed: %w", err, rbErr)
		}
		return ApplyResult{}, err
	}
	res, err := s.Apply()
	if err != nil {
		if rbErr := t.Rollback(res); rbErr != nil {
			if note := irreversibleNote(res.RemovedFiles); note != "" {
				rbErr = fmt.Errorf("%w; %s", rbErr, note)
			}
			return res, fmt.Errorf("apply failed (%v) and the rollback failed: %w", err, rbErr)
		}
		return res, &RolledBackError{Err: err, RemovedFiles: res.RemovedFiles}
	}
	return res, nil
}
