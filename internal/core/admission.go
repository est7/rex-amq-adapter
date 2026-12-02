package core

import "fmt"

// Admission (Claim C25): a Rex session is a Hub's or an Epic's, never both.
// A session with a Hub policy or a live personal agent holds only personal
// agents; a personal agent lives only in such a session. Adoption, join, and
// summon all ask AdmitRole, under the lifecycle lock, before anything
// changes. It is the adapter's admission policy, not an OS sandbox.

// Reasons an admission refuses (details.reason of a guard_denied refusal).
const (
	// ReasonRoleLocked: a personal agent never takes another role, and a
	// narrator never takes another role either (a one-way lock).
	ReasonRoleLocked = "personal_role_locked"
	// ReasonSessionPure: a Hub session holds personal agents only; work
	// for other agents opens an Epic.
	ReasonSessionPure = "personal_session_pure"
	// ReasonNoPersonal: an Epic session (its policy, crew, or a live worker)
	// holds no personal agent.
	ReasonNoPersonal = "epic_session_no_personal"
	// ReasonConsultLaunchOnly: a consultant is admitted only from its
	// launch receipt, in a Hub session; a label or a join never makes one.
	ReasonConsultLaunchOnly = "consultant_launch_only"
)

// HostMode is what a Rex session's recorded policy makes it: a Hub's, an
// Epic's, or neither (no policy recorded yet). It is resolved once, from the
// policy alone; what the session's live agents make it is SessionFacts.Live.
type HostMode uint8

const (
	HostNone HostMode = iota
	HostHub
	HostEpic
)

// SessionFacts is what admission reads of one Rex session, leaving out the
// agent being admitted.
type SessionFacts struct {
	Policy HostMode // what the session's recorded policy makes it
	Crew   bool     // the session works as a crew
	// Live is the placements its live agents hold (RoleCaps(role).Standing).
	Live Standings
}

// Hub reports whether the session is a Hub's: its policy says so, or a
// personal agent lives in it.
func (f SessionFacts) Hub() bool { return f.Policy == HostHub || f.Live.Has(StandPersonal) }

// Epic reports whether the session is an Epic's for a personal agent's
// admission: its policy, its crew, or a live crew member says so.
func (f SessionFacts) Epic() bool { return f.Policy == HostEpic || f.Crew || f.Live.Has(StandCrew) }

// liveEpicAgent reports whether a live agent that belongs to an Epic (a
// crew member or an observer) is in the session.
func (f SessionFacts) liveEpicAgent() bool { return f.Live.Has(StandCrew) || f.Live.Has(StandObserver) }

// Conflict reports a session that is both: one mixed before admission was
// enforced. It admits nothing new and changes no role; nothing in it is
// killed or changed.
func (f SessionFacts) Conflict() bool {
	return f.Hub() && (f.Policy == HostEpic || f.Crew || f.liveEpicAgent())
}

// AdmitRole decides whether an agent whose role is from ("" for none, or a
// new agent) may hold role to in a session with facts f, on its record, its
// pane label, a role join, or a summon: "" admits it, otherwise the reason
// it is refused. A consultant is never admitted so (AdmitConsultant is its
// one way in), and a personal agent, a narrator, and a consultant never
// take another role.
func AdmitRole(f SessionFacts, from, to string) string {
	switch {
	case roleLocked(from) && to != from:
		return ReasonRoleLocked
	case to == ConsultantRole && f.Hub():
		return ReasonSessionPure
	case to == ConsultantRole:
		return ReasonConsultLaunchOnly
	case to == PersonalRole && f.Epic():
		return ReasonNoPersonal
	case to != PersonalRole && f.Hub():
		return ReasonSessionPure
	}
	return ""
}

// AdmitConsultant decides whether an agent whose role is from ("" for a new
// one) is admitted as the consultant whose open launch receipt its adoption
// matched, in the session the receipt names, with facts f: only in a Hub
// session that is not mixed.
func AdmitConsultant(f SessionFacts, from string) string {
	switch {
	case from != "" && from != ConsultantRole:
		return ReasonRoleLocked
	case !f.Hub() || f.Conflict():
		return ReasonSessionPure
	}
	return ""
}

// roleLocked reports whether an agent of role keeps it for good.
func roleLocked(role string) bool {
	return role == PersonalRole || role == NarratorRole || role == ConsultantRole
}

// AutoPersonal reports whether an agent adopted with no role becomes the
// session's personal agent: nothing launched it for another purpose (no
// role label, no summon, not unattended), the session is no Epic's (an
// Epic's policy beats its directory: an Epic opened in the Hub stays an
// Epic), and it works in a Hub directory or the session is a Hub's already.
func AutoPersonal(f SessionFacts, labelled, summoned, unattended, inHub bool) bool {
	return !labelled && !summoned && !unattended && f.Policy != HostEpic && !f.Crew && !f.liveEpicAgent() && (inHub || f.Hub())
}

// HubRefusalNotice is what an agent refused admission to a Hub session is
// told instead of an identity.
const HubRefusalNotice = "AMQ: this Rex session is a Hub, for personal agents only, so this agent got no AMQ identity, mailbox, or lease. A question to watch in a pane beside the personal agent is a consult: `rex-amq-adapter consult open <name> --cwd <dir> --asked \"<the user's words>\"` (L2); multi-agent work opens an Epic: `rex-amq-adapter epic open <name> --cwd <dir> --asked \"<the user's words>\"` (L3)."

// ObligationNotice is the start-notice line for n (> 0) Epics linked to a
// personal agent's Hub whose hand-back waits for it; "" for none.
func ObligationNotice(n int) string {
	switch {
	case n <= 0:
		return ""
	case n == 1:
		return "1 linked Epic has a pending hand-back: `rex-amq-adapter epic list`."
	}
	return fmt.Sprintf("%d linked Epics have pending hand-backs: `rex-amq-adapter epic list`.", n)
}
