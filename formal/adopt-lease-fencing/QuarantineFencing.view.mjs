export const title = "Quarantine Fencing Under Concurrent Role and Placement Changes";

export const state = (v) => {
  if (v.wrongfulQuarantine) return "Bug: allowed message quarantined";
  if (v.gatePC === "aborted_moved") return "Gate aborted (reader moved or replaced)";
  if (v.gatePC === "kept") return "Message kept in inbox";
  if (v.gatePC === "done" && v.msgState === "quarantined") return "Denied message quarantined";
  if (v.gatePC === "done") return "Gate done (empty or drained)";
  if (v.gatePC === "prepared") {
    return v.sess !== v.snapSess || v.epoch !== v.snapEpoch || v.live !== v.snapLive
      ? "Reason prepared, reader moved or replaced"
      : "Reason prepared, placement unchanged";
  }
  if (v.gatePC === "snapshotted") {
    if (v.msgState === "inbox" && v.role === "lead" && v.snapRole === "none") {
      return "Stale snapshot, relay in inbox";
    }
    if (v.msgState === "inbox") return "Fresh snapshot, relay in inbox";
    if (v.role === "lead" && v.snapRole === "none") return "Stale snapshot, role changed";
    return "Snapshot held, inbox empty";
  }
  return v.role === "lead" ? "Idle, reader is the lead" : "Idle, reader has no role";
};

export const group = (v) => {
  if (v.wrongfulQuarantine) return "violation";
  if (v.gatePC === "aborted_moved" || v.gatePC === "kept" || v.gatePC === "done") return "settled";
  if (v.gatePC === "prepared") return "fencing";
  return "active";
};

export const colors = {
  active: "blue",
  fencing: "orange",
  settled: "teal",
  violation: "pink",
};

export const step = (action, from, to) => {
  switch (action) {
    case "GateReadSnapshot":
      return "gate reads agent snapshot";
    case "CommitRoleChange":
      return "agent becomes the lead";
    case "OperatorRelay":
      return "Operator relays to the lead";
    case "MoveReader":
      return "reader moves to another Epic";
    case "ReplaceOrDepartReader":
      return "reader departs or is replaced";
    case "ReaderDrainInbox":
      return "reader drains inbox";
    case "GateEmptyInbox":
      return "gate finds inbox empty";
    case "GateJudgeAndPrepare":
      return to.gatePC === "kept" ? "gate allows message" : "gate denies and writes reason";
    case "GateCommitQuarantine":
      if (to.wrongfulQuarantine) return "locked re-check uses stale role and quarantines";
      if (to.gatePC === "aborted_moved") return "locked fence aborts and drops reason";
      if (to.gatePC === "kept") return "locked re-check allows and drops reason";
      return "locked move finishes";
    case "Done":
      return null;
    default:
      return action;
  }
};
