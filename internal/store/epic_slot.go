package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/est7/rex-amq-adapter/internal/core"
)

// An Epic's worktree is a git-slot slot, and each one an `epic open` asks
// git-slot for is owned by one acquisition record (SlotAcquisition), from
// before git-slot is asked until git-slot releases it:
//
//   - epic-slots/<id>.json: one acquisition; its id is derived from the
//     open's --op-id when there is one (so a retry finds it), random
//     otherwise.
//
// The record proves nothing about the slot by itself: the one ownership
// proof is git-slot's lease, which the record holds once git-slot answered
// that the slot is attached (held), and every release is a park fenced on
// it. Writers hold LockEpicLifecycle, except the open that made the record,
// which holds it when it has an op id and is alone with a random id when it
// has none.

// Acquisition states. dispatched is written before git-slot is asked to
// assign; held once its answer named the lease; released and ended are the
// ends of the occupancy, and kept and uncertain are the releases that did
// not happen, listed until one does.
const (
	// AcqDispatched: an assign may have run; no answer was recorded. Read
	// later, it is uncertain: no second assign is ever sent for it.
	AcqDispatched = "dispatched"
	// AcqHeld: git-slot attached the slot under Lease.
	AcqHeld = "held"
	// AcqReleased: a park under the lease released the slot.
	AcqReleased = "released"
	// AcqEnded: the occupancy is over, and no park of ours ended it: the
	// slot is free, another occupancy holds it, or it is gone.
	AcqEnded = "ended"
	// AcqKept: git-slot refused the park and changed nothing (dirty work,
	// unpushed commits, a hook, a lock): the slot stays held.
	AcqKept = "kept"
	// AcqUncertain: no answer says what became of the slot (a kill, a
	// timeout, an unreadable repository), or an assign may have run with
	// no receipt.
	AcqUncertain = "uncertain"
)

// SlotAcquisition is one git-slot assign an `epic open` asked for, and what
// became of the slot.
type SlotAcquisition struct {
	ID   string `json:"id"`
	OpID string `json:"op_id,omitempty"`
	// RequestHash is the op's request hash (with OpID): a retry uses this
	// acquisition only when its own request hash is the same.
	RequestHash string `json:"request_hash,omitempty"`
	Name        string `json:"name"`
	State       string `json:"state"`
	// Hub is the Hub directory the Epic was opened for, "" for none; with
	// none, OpenerSessionID is the session of the agent that opened it
	// (personal or standalone), "" for the user with no agent. epic list
	// shows an acquisition only to its own Hub, or with none to that agent,
	// and to the user every one.
	Hub             string `json:"hub,omitempty"`
	OpenerSessionID string `json:"opener_session_id,omitempty"`
	Server          string `json:"server,omitempty"`
	// Repo is the repository's top level; Branch the branch asked for,
	// starting at Base.
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	Base   string `json:"base"`
	// Slot, Path, and Lease are git-slot's answer: the slot attached for
	// this occupancy, and the lease that alone proves it is this one.
	Slot  string `json:"slot,omitempty"`
	Path  string `json:"path,omitempty"`
	Lease string `json:"lease,omitempty"`
	// Partial says the assign attached the slot and then failed (exit 7):
	// its lease authorizes releasing the slot, never starting a lead in it.
	Partial bool `json:"partial,omitempty"`
	// SessionID is the Epic's session once Rex created it; LeadHandle and
	// LeadLaunch name the lead's launch before then, so a close finds an
	// acquisition whose open died before recording its session.
	SessionID  string      `json:"session_id,omitempty"`
	LeadHandle core.Handle `json:"lead_handle,omitempty"`
	LeadLaunch string      `json:"lead_launch,omitempty"`
	// Reason is git-slot's error code, or why the state is uncertain; Detail
	// its message; ObservedBranch the branch git-slot saw in the slot.
	Reason         string    `json:"reason,omitempty"`
	Detail         string    `json:"detail,omitempty"`
	ObservedBranch string    `json:"observed_branch,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Open reports whether the acquisition may still hold its slot: neither
// released nor ended.
func (a SlotAcquisition) Open() bool { return a.State != AcqReleased && a.State != AcqEnded }

func (p Paths) epicSlots() string { return filepath.Join(p.Extensions(), "epic-slots") }

// AcquisitionID is the id of the acquisition of an open: derived from opID,
// so a retry finds it, else random.
func AcquisitionID(opID string) (string, error) {
	if opID != "" {
		sum := sha256.Sum256([]byte(opID))
		return "op-" + hex.EncodeToString(sum[:16]), nil
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "anon-" + hex.EncodeToString(b), nil
}

func (s Store) slotAcquisitionPath(id string) string {
	return filepath.Join(s.P.epicSlots(), id+".json")
}

// SlotAcquisitionPath is where acquisition id is recorded.
func (s Store) SlotAcquisitionPath(id string) string { return s.slotAcquisitionPath(id) }

var acqStates = []string{AcqDispatched, AcqHeld, AcqReleased, AcqEnded, AcqKept, AcqUncertain}

func validAcquisitionID(id string) bool {
	return id != "" && !strings.ContainsAny(id, `/\.`) && len(id) <= 128
}

// PutSlotAcquisition records a whole.
func (s Store) PutSlotAcquisition(a SlotAcquisition) error {
	switch {
	case !validAcquisitionID(a.ID):
		return fmt.Errorf("an acquisition id %q", a.ID)
	case a.Repo == "" || a.Branch == "" || a.Base == "":
		return errors.New("an acquisition needs its repository, branch, and base")
	case !slices.Contains(acqStates, a.State):
		return fmt.Errorf("an acquisition state %q", a.State)
	case a.State == AcqHeld && (a.Lease == "" || a.Slot == "" || a.Path == ""):
		return errors.New("a held acquisition needs its slot, path, and lease")
	}
	return writeJSON(s.slotAcquisitionPath(a.ID), a)
}

// SlotAcquisition reads acquisition id; ok is false when there is none.
func (s Store) SlotAcquisition(id string) (SlotAcquisition, bool, error) {
	var a SlotAcquisition
	if !validAcquisitionID(id) {
		return a, false, fmt.Errorf("an acquisition id %q", id)
	}
	ok, err := readJSON(s.slotAcquisitionPath(id), &a)
	if err != nil {
		return a, false, fmt.Errorf("the acquisition %s: %w", id, err)
	}
	if ok && a.ID != id {
		return a, false, fmt.Errorf("the acquisition %s names %q", id, a.ID)
	}
	return a, ok, nil
}

// SlotAcquisitions is every acquisition recorded, by id.
func (s Store) SlotAcquisitions() ([]SlotAcquisition, error) {
	ents, err := os.ReadDir(s.P.epicSlots())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []SlotAcquisition
	for _, ent := range ents {
		id, ok := strings.CutSuffix(ent.Name(), ".json")
		if !ok || !validAcquisitionID(id) {
			continue
		}
		a, found, err := s.SlotAcquisition(id)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, a)
		}
	}
	return out, nil
}

// DeleteSlotAcquisition removes acquisition id: one whose assign attached
// nothing. None is not an error.
func (s Store) DeleteSlotAcquisition(id string) error {
	if err := os.Remove(s.slotAcquisitionPath(id)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
