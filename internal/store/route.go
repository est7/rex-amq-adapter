package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/fsutil"
)

// A Hub rings whichever of its personal agents the user spoke to last
// (C26): activity/<handle> is touched at each prompt a personal agent
// submits; its mtime is when the user last spoke to it. Derived state,
// written without the lease's CAS: a lost touch only makes the recency
// older.

func (p Paths) activity() string { return filepath.Join(p.Home, "activity") }

func (s Store) activityPath(h core.Handle) string {
	return filepath.Join(s.P.activity(), fileKey(string(h)))
}

// TouchActivity records that h's user spoke to it now.
func (s Store) TouchActivity(h core.Handle, at time.Time) error {
	path := s.activityPath(h)
	if err := os.Chtimes(path, at, at); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(s.P.activity(), 0o700); err != nil {
		return err
	}
	if err := fsutil.WriteAtomic(path, nil); err != nil {
		return err
	}
	return os.Chtimes(path, at, at)
}

// ActivityAt is when h's user last spoke to it; ok is false when never.
func (s Store) ActivityAt(h core.Handle) (time.Time, bool, error) {
	st, err := os.Stat(s.activityPath(h))
	if errors.Is(err, fs.ErrNotExist) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	return st.ModTime(), true, nil
}
