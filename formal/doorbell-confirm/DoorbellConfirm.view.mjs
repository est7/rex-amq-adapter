export const title = "Doorbell Inject, Turn Ledger, and Watchdog Confirmation";

export const colors = {
  waiting: "blue",
  injecting: "purple",
  resolved: "teal",
  blocked: "orange",
  alerted: "yellow",
};

export const state = (v) => {
  if (v.erasedUserDraft) return "User draft erased";
  if (v.falseAccepted) return "False acceptance";
  if (v.seqRegressed) return "Turn sequence regressed";
  if (v.wdFalseWorking) return "False watchdog working alarm";

  if (v.lastOutcome === "accepted") return "Doorbell accepted";

  if (v.injPC === "pre_write") return "Pending write boundary";
  if (v.injPC === "confirming") {
    if (v.box === "ours") return "Confirming (doorbell in box)";
    return "Confirming (box cleared)";
  }

  if (v.wdReported) return "Watchdog reported stuck";
  if (v.pending) return "Leftover pending recovery";

  if (v.turnPhase === "working") {
    return v.turnQuietStale ? "Working turn stale quiet" : "Working turn backed";
  }
  if (v.box === "user_draft") return "At prompt with user draft";
  if (v.box === "missing") return "At prompt without box";
  if (v.turnPhase === "absent" || v.turnPhase === "stale_inc") {
    return v.oscWorking ? "Unconfirmed OSC working" : "Ready at prompt";
  }
  return "Ready at prompt";
};

export const group = (v) => {
  if (v.lastOutcome === "accepted") return "resolved";
  if (v.injPC !== "idle" || v.pending) return "injecting";
  if (v.wdReported) return "alerted";
  if (v.box === "user_draft" || v.box === "missing") return "blocked";
  return "waiting";
};

export const step = (action, from, to) => {
  switch (action) {
    case "InjClearLeftover":
      return from.box === "ours"
        ? "clear leftover doorbell"
        : "drop stale pending (keep box)";
    case "InjClearLeftoverFail":
      return "leftover erase unverified";
    case "InjAssessAndPend":
      return to.injPC === "pre_write"
        ? "record pending doorbell"
        : "defer doorbell";
    case "InjWriteBoundaryAbort":
      return "abort write (turn started)";
    case "InjWriteDoorbell":
      return "paste doorbell + Enter";
    case "InjWriteDoorbellFail":
      return "write failed (keep pending)";
    case "InjConfirmPollTurnSeq":
      return to.lastOutcome === "accepted"
        ? "confirm via new turn seq"
        : "fence competing turn";
    case "InjConfirmPollOSCRise":
      return to.lastOutcome === "accepted"
        ? "confirm via OSC rise"
        : "fence competing OSC rise";
    case "InjConfirmPollEmptyBox":
      return to.lastOutcome === "accepted"
        ? "confirm via two empty polls"
        : "poll empty box";
    case "InjConfirmTimeout":
      if (to.lastOutcome === "accepted") return "confirm via two empty polls";
      if (from.box === "ours") return "timeout: erase leftover doorbell";
      if (from.box === "user_draft") return "timeout: leave user draft";
      return "timeout: unconfirmed";
    case "InjConfirmCaptureOrEraseFail":
      return "confirm capture/erase failed";
    case "InjCrash":
      return "injector crashes";
    case "AgentSubmitDoorbell":
      return "harness submits doorbell";
    case "HookOpenTurn":
      return "hook opens working turn";
    case "HookStopSettled":
      return "hook settles turn idle";
    case "PaneTitleObserveWorking":
      return "PaneTitle reads working seq";
    case "PaneTitleHealIdleCAS":
      return from.turnPhase === "working" && to.turnPhase === "idle"
        ? "PaneTitle CAS heals idle"
        : "stale PaneTitle CAS ignored";
    case "QuietTimeoutMaxQuiet":
      return "turn quiet exceeds MaxQuiet";
    case "UserTypesDraft":
      return "user types draft";
    case "OSCRiseNormal":
      return "OSC rises to working";
    case "OSCHealIdleNormal":
      return "OSC settles idle";
    case "ClockAdvanceStuckFor":
      return "deferral holds for StuckFor";
    case "WatchdogReport":
      return "watchdog reports stuck";
    case "Done":
      return null;
    default:
      return action;
  }
};
