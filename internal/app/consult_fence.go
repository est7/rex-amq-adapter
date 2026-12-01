package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"syscall"

	"github.com/est7/rex-amq-adapter/internal/fault"
	"github.com/est7/rex-amq-adapter/internal/store"
)

// The pre-adoption fence. A consult's tab runs the adapter's bootstrap
// (`rex-amq-adapter __internal consult-exec <receipt> -- <harness argv>`),
// which records its own process (pid and start time) on the launch receipt
// and then executes the harness in place: the harness is that same process,
// so nothing stays resident. From then on, every process descending from it
// is the consult's, however its environment was rewritten (`env -i`
// included): GuardOperator and the human-only gate refuse one before its
// adoption, after a refused adoption, and after it, until the receipt is
// closed. Its adoption is authenticated by the same ancestry.

// ConsultEnv names the launch receipt a consult's process runs under. It is
// only a pointer: what admits the consultant is the bootstrap's process
// binding on that receipt, which a copied variable does not carry.
const ConsultEnv = "REX_AMQ_CONSULT"

// GuardConsult is the details.reason of a command refused because it runs
// in a consult's process tree.
const GuardConsult = "consult_process"

// ConsultExec is the bootstrap: it binds this process to the open receipt
// id, then executes argv in place. It returns only on failure.
func (e Env) ConsultExec(ctx context.Context, id string, argv []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("%w: consult-exec needs a command", ErrUsage)
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	if err := e.bindConsultProcess(ctx, id, os.Getpid()); err != nil {
		return err
	}
	env := append(slices.DeleteFunc(os.Environ(), func(kv string) bool { return len(kv) > len(ConsultEnv) && kv[:len(ConsultEnv)+1] == ConsultEnv+"=" }), ConsultEnv+"="+id)
	return syscall.Exec(path, argv, env)
}

// bindConsultProcess records pid as the receipt's bootstrap process, once:
// a receipt bound already, closed, or unknown refuses, so no second process
// takes over a launch.
func (e Env) bindConsultProcess(ctx context.Context, id string, pid int) error {
	unlock, err := e.Store.LockLifecycle(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	r, ok, err := e.Store.Consult(id)
	switch {
	case err != nil:
		return err
	case !ok:
		return fmt.Errorf("no consult launch %s", id)
	case !r.Open():
		return fmt.Errorf("the consult launch %s is closed", id)
	case r.Process.PID != 0:
		return fmt.Errorf("the consult launch %s already runs as pid %d", id, r.Process.PID)
	}
	start, err := processStartTime(pid)
	if err != nil {
		return fmt.Errorf("read the start time of pid %d: %w", pid, err)
	}
	r.Process = store.Incarnation{PID: pid, StartTime: start}
	return e.Store.PutConsult(r)
}

// consultAncestor is the open consult whose bootstrap process is among
// ancestors (this process first), when there is one.
func (e Env) consultAncestor(ancestors []proc) (store.ConsultReceipt, bool, error) {
	rs, err := e.Store.Consults()
	if err != nil {
		return store.ConsultReceipt{}, false, err
	}
	for _, r := range rs {
		if !r.Open() || r.Process.PID <= 1 {
			continue
		}
		if slices.ContainsFunc(ancestors, func(p proc) bool { return p.PID == r.Process.PID }) && sameStartStrict(r.Process) {
			return r, true, nil
		}
	}
	return store.ConsultReceipt{}, false, nil
}

// sameStartStrict reports whether inc's process still runs as the one
// recorded: unlike sameStart, a start time that cannot be read now does not
// match (the bootstrap always records one).
func sameStartStrict(inc store.Incarnation) bool {
	st, err := processStartTime(inc.PID)
	return err == nil && st == inc.StartTime
}

// fenceConsult refuses a command whose process descends from an open
// consult's bootstrap: guard_denied (exit 6), before anything else is read.
func (e Env) fenceConsult() error {
	ancestors, err := e.ancestors()
	if err != nil {
		return fmt.Errorf("tell which agent runs this command: %w", err)
	}
	r, ok, err := e.consultAncestor(ancestors)
	if err != nil || !ok {
		return err
	}
	return fault.New(fault.GuardDenied, "%s: this command runs in consult %s's process (block %s), which never acts as the Operator or the user", ErrRefused, r.Name, r.Block).
		WithCause(ErrRefused).With("reason", GuardConsult).
		WithHint("a consultant answers in its pane and mails its Hub's personal agents; the user or a personal agent runs this command")
}

// consultOfAdoption is the open receipt an adopting hook's process belongs
// to: the one its ancestry names, in session. ok is false for a hook of no
// consult; a hook whose environment names a receipt its ancestry does not
// is refused (ErrConsultForged), never adopted otherwise.
//
// An ancestry that cannot be read proves nothing: with a token the hook is
// refused (fail closed), without one it is admitted as it would be with no
// consult at all; its tab's label (consultant | ...) still keeps it from
// becoming a personal agent.
func (e Env) consultOfAdoption(token, session string) (store.ConsultReceipt, bool, error) {
	ancestors, err := e.ancestors()
	if err != nil {
		if token != "" {
			return store.ConsultReceipt{}, true, ErrConsultForged
		}
		return store.ConsultReceipt{}, false, nil
	}
	r, ok, err := e.consultAncestor(ancestors)
	if err != nil {
		return store.ConsultReceipt{}, false, err
	}
	switch {
	case !ok && token == "":
		return r, false, nil
	case !ok || r.ID != token && token != "" || r.SessionID != session:
		return r, true, ErrConsultForged
	}
	return r, true, nil
}

// ErrConsultForged is an adoption whose consult evidence does not hold: a
// launch token no bootstrap of its ancestry recorded, or a consult process
// outside the session its receipt names.
var ErrConsultForged = errors.New("consult launch evidence does not match this process")
