package app

import (
	"errors"

	"github.com/est7/rex-amq-adapter/internal/fault"
)

// ErrNoRexClient is an operation on a record refused because no Rex client
// reaches the server the record names.
var ErrNoRexClient = errors.New("no Rex client reaches the record's server")

// rexOf is the one selection of the Terminal an operation on a record goes
// through: the client of server, the Rex server the record names. Rex ids are
// minted per server, so a block or session id means nothing on another one.
// With no client for server (an Env without RexOn, or one whose RexOn has
// none for it), it refuses, and never
// falls back to the caller's server. A record that names no server, written
// before records carried one, is the caller's. A block name handed to an Env
// already bound to its server (e.Rex after rexOf or envOn) needs no second
// selection.
func (e Env) rexOf(server string) (Terminal, error) {
	switch {
	case server != "" && e.RexOn != nil:
		if t := e.RexOn(server); t != nil {
			return t, nil
		}
	case server == "" && e.Rex != nil:
		return e.Rex, nil
	}
	return nil, fault.New(fault.RexUnavailable, "%v: %q", ErrNoRexClient, server).WithCause(ErrNoRexClient)
}

// envOn is e with Rex bound to server (rexOf).
func (e Env) envOn(server string) (Env, error) {
	t, err := e.rexOf(server)
	if err != nil {
		return e, err
	}
	e.Rex = t
	return e, nil
}
