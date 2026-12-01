package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/est7/rex-amq-adapter/internal/core"
	"github.com/est7/rex-amq-adapter/internal/fsutil"
)

// A consult (app: consult open) is one launch of a consultant in a tab of a
// live Hub session. Its receipt is the one record of that launch, kept
// outside the session's policy and every Epic record: it is written before
// Rex is asked for the tab, the launch's pre-exec bootstrap binds its
// process to it, adoption is authenticated against it, and close stamps it.
// A receipt is never deleted: an op id replays its outcome after close too.

// ConsultReceipt is one consult launch.
type ConsultReceipt struct {
	// ID is the launch nonce: what the launch carries in ConsultEnv and the
	// bootstrap's argument, and the receipt's file name.
	ID string `json:"id"`
	// OpID names the request; RequestHash is what was asked under it.
	OpID        string `json:"op_id,omitempty"`
	RequestHash string `json:"request_hash"`
	// Server, SessionID, and Hub are the host: the live Hub session the tab
	// opens in, and its Hub key.
	Server    string      `json:"server"`
	SessionID string      `json:"session_id"`
	Hub       core.HubKey `json:"hub,omitempty"`
	Harness   core.Kind   `json:"harness"`
	Cwd       string      `json:"cwd"`
	Name      string      `json:"name"`
	// Opener is the personal agent that opened it; "" for an outside
	// Operator (the user's shell, a Desktop agent).
	Opener core.Handle `json:"opener,omitempty"`
	// Window and Block are the tab Rex opened; both empty until its reply
	// came. Unbound marks a launch whose reply was lost: the tab may exist,
	// and the receipt can no longer tell which one, so it fails closed.
	Window  string `json:"window,omitempty"`
	Block   string `json:"block,omitempty"`
	Unbound bool   `json:"unbound,omitempty"`
	// Process is the launch's bootstrap process, recorded by the bootstrap
	// itself before it executes the harness (the same process after exec).
	Process Incarnation `json:"process,omitzero"`
	// Handle is the consultant's AMQ handle once adopted.
	Handle   core.Handle `json:"handle,omitempty"`
	OpenedAt time.Time   `json:"opened_at"`
	ClosedAt time.Time   `json:"closed_at,omitzero"`
	// Closed says how it ended: ConsultClosed (consult close) or
	// ConsultExited (its tab or harness went away on its own).
	Closed string `json:"closed,omitempty"`
}

// How a consult ended (ConsultReceipt.Closed).
const (
	ConsultClosed = "closed"
	ConsultExited = "exited"
)

// Open reports whether the consult has not ended.
func (r ConsultReceipt) Open() bool { return r.ClosedAt.IsZero() }

func (p Paths) consults() string { return filepath.Join(p.Home, "consults") }

func (s Store) consultPath(id string) string {
	return filepath.Join(s.P.consults(), fileKey(id)+".json")
}

// opIndexPath is where the receipt id an op id named is kept: one file per
// op id, under a hash so an op id of any spelling names one file.
func (s Store) opIndexPath(opID string) string {
	sum := sha256.Sum256([]byte(opID))
	return filepath.Join(s.P.consults(), "ops", hex.EncodeToString(sum[:16]))
}

// PutConsult writes r whole: a reader sees the old receipt or the new one.
// The caller holds LockLifecycle. An op id is indexed once, to the first
// receipt that named it.
func (s Store) PutConsult(r ConsultReceipt) error {
	if r.ID == "" || r.SessionID == "" {
		return errors.New("a consult receipt needs its id and its session")
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if err := fsutil.WriteAtomic(s.consultPath(r.ID), b); err != nil {
		return err
	}
	if r.OpID == "" {
		return nil
	}
	if _, err := os.Stat(s.opIndexPath(r.OpID)); err == nil {
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return fsutil.WriteAtomic(s.opIndexPath(r.OpID), []byte(r.ID))
}

// Consult reads the receipt id; ok is false when there is none.
func (s Store) Consult(id string) (ConsultReceipt, bool, error) {
	var r ConsultReceipt
	if id == "" {
		return r, false, nil
	}
	b, err := os.ReadFile(s.consultPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return r, false, nil
	}
	if err != nil {
		return r, false, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, false, fmt.Errorf("decode the consult receipt %s: %w", id, err)
	}
	return r, true, nil
}

// ConsultByOp reads the receipt op id names; ok is false when none does.
func (s Store) ConsultByOp(opID string) (ConsultReceipt, bool, error) {
	if opID == "" {
		return ConsultReceipt{}, false, nil
	}
	b, err := os.ReadFile(s.opIndexPath(opID))
	if errors.Is(err, fs.ErrNotExist) {
		return ConsultReceipt{}, false, nil
	}
	if err != nil {
		return ConsultReceipt{}, false, err
	}
	return s.Consult(string(b))
}

// Consults reads every receipt, oldest first.
func (s Store) Consults() ([]ConsultReceipt, error) {
	entries, err := os.ReadDir(s.P.consults())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []ConsultReceipt
	for _, en := range entries {
		if en.IsDir() || filepath.Ext(en.Name()) != ".json" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(s.P.consults(), en.Name()))
		if err != nil {
			return nil, err
		}
		var r ConsultReceipt
		if err := json.Unmarshal(b, &r); err != nil {
			return nil, fmt.Errorf("decode the consult receipt %s: %w", en.Name(), err)
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].OpenedAt.Before(out[j].OpenedAt) })
	return out, nil
}
