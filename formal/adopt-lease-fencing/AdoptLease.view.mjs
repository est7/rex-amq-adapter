export const title = "Identity and Lease (I1-I4) with 3-Phase Adopt";

export const state = (v) => {
  if (v.badRelease) return "Bug: bad release (I4)";
  if (v.stoleLiveInc) return "Bug: stole live incumbent";
  if (v.staleEvict) return "Bug: stale probe evicted occupant";
  if (v.reapedLiveGhost) return "Bug: ghost reap evicted live agent";
  if (v.supersededLabelStart) return "Bug: superseded reconcile started label write";
  if (v.supersededFinish) return "Bug: superseded reconcile finished adoption";
  if (v.staleFinish) return "Bug: finished after move";
  for (const h of ["h1", "h2"]) {
    if (!v.identities[h].exists && v.occupant[h]) return "Bug: forgotten handle kept occupant state";
  }

  const a1 = v.adopter.a1.pc;
  const a2 = v.adopter.a2.pc;
  const liveCount = (v.leases.h1.live ? 1 : 0) + (v.leases.h2.live ? 1 : 0);

  if (a1 === "reconcile_label_rpc" || a2 === "reconcile_label_rpc") {
    return "RenameBlock RPC holding pane lock";
  }
  if (a1 === "probing" || a1 === "probed" || a2 === "probing" || a2 === "probed") {
    return liveCount > 0 ? "Probing with live lease" : "Probing empty pane";
  }
  if (a1.startsWith("reconcile_") || a2.startsWith("reconcile_")) {
    return "Committed, reconciling";
  }
  if (liveCount > 0) return "Settled with live lease";
  return "Idle or departed";
};

export const group = (v) => {
  if (
    v.badRelease ||
    v.stoleLiveInc ||
    v.staleEvict ||
    v.reapedLiveGhost ||
    v.supersededLabelStart ||
    v.supersededFinish ||
    v.staleFinish ||
    ["h1", "h2"].some((h) => !v.identities[h].exists && v.occupant[h])
  ) {
    return "violation";
  }
  const a1 = v.adopter.a1.pc;
  const a2 = v.adopter.a2.pc;
  if (a1.startsWith("reconcile_") || a2.startsWith("reconcile_")) return "reconcile";
  if (a1 === "probing" || a1 === "probed" || a2 === "probing" || a2 === "probed") return "probe";
  return "settled";
};

export const colors = {
  probe: "yellow",
  reconcile: "orange",
  settled: "teal",
  violation: "pink",
};

export const step = (action, from, to) => {
  switch (action) {
    case "StartAdopt":
      return "hook starts adoption";
    case "StartClear":
      return "same process runs /clear";
    case "ProbeAdoption":
      return "probe reads Rex without lock";
    case "CommitAdoption":
      return "commit writes identity and lease under lock";
    case "ReconcileLabelStart":
      return "labelPane locks pane and verifies binding";
    case "ReconcileLabelDone":
      return "labelPane RenameBlock succeeds and unlocks pane";
    case "ReconcileLabelFail":
      return "labelPane RenameBlock fails nonfatally and unlocks pane";
    case "ReconcileFinishAdoption":
      return "reconcile clears adopting under lock";
    case "ProcessDies":
      return "incumbent process exits";
    case "ServerRestarts":
      return "Rex server restarts to a new instance";
    case "MoveBlockSession":
      return "block moves to new Rex session";
    case "SnapshotDepart":
      return "SessionEnd snapshots binding";
    case "CommitDepart":
      return "releaseBound checks epoch and binding";
    case "OccupantWrites":
      return "running occupant leaves notes and activity";
    case "ForgetOccupantState":
      return "forget removes the occupant's files first";
    case "ForgetDepartedIdentity":
      return "forget removes the identity last";
    case "Done":
      return null;
    default:
      return action;
  }
};
