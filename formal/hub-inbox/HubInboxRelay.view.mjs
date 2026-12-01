export const title = "Hub inbox write and --op-id crash recovery";

const totalInFlight = (v) => (v.amqInFlight?.t1 ?? 0) + (v.amqInFlight?.t2 ?? 0);
const totalInbox = (v) => (v.amqInbox?.t1 ?? 0) + (v.amqInbox?.t2 ?? 0);

export const state = (v) => {
  const inflight = totalInFlight(v);
  const delivered = totalInbox(v);

  if (v.everSettledHubOnly && inflight + delivered > 0) {
    return "Bug: Hub-only sent to AMQ";
  }
  if (inflight + delivered > 1 || (v.amqOutbox ?? 0) > 1) {
    return "Bug: duplicate AMQ delivery";
  }
  if (v.inboxEntry === "none") {
    return "Empty";
  }
  if (v.callerPc === "ready_to_attempt" && v.sidecarCorrupt) {
    return "Kept, retry past corrupt sidecar";
  }
  if (v.callerPc === "ready_hub_only" || v.callerPc === "ready_to_attempt") {
    return "Kept, delivery pending";
  }
  if (v.callerPc === "attempt_marked") {
    return "Attempt marked";
  }
  if (v.callerPc === "amq_running") {
    return "AMQ send running";
  }
  if (v.callerPc === "post_failed_reconcile") {
    return "AMQ failed, reconciling";
  }
  if (v.callerPc === "post_delivered") {
    return "AMQ delivered, recording sidecar";
  }
  // Idle states after entry is kept
  if (v.sidecarCorrupt) {
    if (v.sidecar === "hub_only") return "Hub-only (corrupt sidecar)";
    if (v.sidecar === "delivered") return "Delivered (corrupt sidecar)";
    if (inflight > 0) return "Orphan AMQ running (corrupt sidecar)";
    return "Attempted (corrupt sidecar)";
  }
  if (v.sidecar === "hub_only") return "Settled Hub-only";
  if (v.sidecar === "delivered") return "Settled delivered";
  if (v.sidecar === "attempted") {
    if (inflight > 0) return "Attempted (orphan AMQ running)";
    if (delivered > 0) return "Attempted (delivered, unrecorded)";
    return "Attempted (unresolved)";
  }
  return "Kept, delivery pending";
};

export const group = (v) => {
  const inflight = totalInFlight(v);
  const delivered = totalInbox(v);
  if (
    (v.everSettledHubOnly && inflight + delivered > 0) ||
    inflight + delivered > 1 ||
    (v.amqOutbox ?? 0) > 1
  ) {
    return "Violation";
  }
  if (v.inboxEntry === "none") return "Initial";
  if (v.sidecar === "delivered" || v.sidecar === "hub_only") {
    return v.sidecarCorrupt ? "Fault" : "Settled";
  }
  if (v.sidecarCorrupt) return "Fault";
  return "InFlight";
};

export const colors = {
  Initial: "tan",
  InFlight: "blue",
  Settled: "teal",
  Fault: "orange",
  Violation: "pink",
};

export const step = (action, from, to) => {
  switch (action) {
    case "AppendTornCrash":
      return "writer crashes mid-line";
    case "AppendFirstLive":
    case "AppendFirstHubOnly":
      return "keep in Hub inbox";
    case "RetryConflictRefused":
      return "refuse conflicting op-id reuse";
    case "NoteNarratorHubOnly":
      return "record Hub-only sidecar";
    case "NoteNarratorHubOnlySidecarFail":
      return "Hub-only sidecar write fails";
    case "NoteAttemptMark":
      return "record attempt marker";
    case "NoteAttemptFail":
      return "attempt marker write fails";
    case "ParentCrashBeforeAMQ":
      return "caller crashes before AMQ";
    case "SpawnAMQPost":
      return "spawn AMQ delivery";
    case "ParentCrashDuringAMQ":
      return "caller killed while AMQ runs";
    case "AMQChildFailClean":
    case "AMQChildDeliverInboxThenFail":
      return "AMQ exits with error";
    case "AMQChildDeliverAndSucceed":
      return "AMQ delivers and returns id";
    case "OrphanAMQDeliver":
      return "orphan AMQ finishes delivery";
    case "OrphanAMQFail":
      return "orphan AMQ exits without delivering";
    case "PostFailRecover":
      return "recover delivery from mailbox";
    case "PostFailUncertain":
      return "mailbox read uncertain";
    case "PostFailCleanNegativeClear":
      return "clean negative, clear marker";
    case "NoteDeliveryDelivered":
      return "record delivered sidecar";
    case "NoteDeliverySidecarFail":
      return "delivered sidecar write fails";
    case "RotateTarget":
      return "live target changes";
    case "CorruptSidecar":
      return "sidecar becomes unreadable";
    case "RetryReplaySettled":
      return "retry replays settled outcome";
    case "RetryRecoverFromMailbox":
      return "retry reconciles delivery from mailbox";
    case "RetryRefuseAttempted":
      return "retry refuses unresolved attempt";
    case "RetryRefuseUncertain":
      return "retry refuses uncertain mailbox";
    case "RetryAllowPendingLive":
      return "retry proceeds to AMQ send";
    case "RetryAllowPendingHubOnly":
      return "retry settles Hub-only";
    case "Done":
      return "quiescent";
    default:
      return action;
  }
};
