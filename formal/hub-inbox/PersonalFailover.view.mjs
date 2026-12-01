export const title = "Personal agent routing and mid-delivery failover";

export const state = (v) => {
  const anyRead = v.inbox?.p1 === "read" || v.inbox?.p2 === "read";
  const liveHasUnread =
    (v.pState?.p1 === "live" && v.inbox?.p1 === "unread") ||
    (v.pState?.p2 === "live" && v.inbox?.p2 === "unread");
  const anyLive = v.pState?.p1 === "live" || v.pState?.p2 === "live";
  const anyDeparting = v.depPc?.p1 !== "none" || v.depPc?.p2 !== "none";
  const anySweep = v.adoptSweep?.p1 !== "none" || v.adoptSweep?.p2 !== "none";

  if (v.sendPc === "init") return "Ready to route";
  if (v.sendPc === "routed") {
    return v.target === "hub" ? "Routed to Hub inbox" : "Routed to live personal";
  }
  if (v.sendPc === "refused") return "Refused before Hub append";
  if (v.sendPc === "admitted") {
    return v.target === "hub" ? "Admitted for Hub-only" : "Admitted before Hub append";
  }
  if (v.sendPc === "kept") {
    return v.pState?.[v.target] === "live"
      ? "Kept in Hub, target live"
      : "Kept in Hub, target left";
  }
  if (v.sendPc === "posting") {
    const ts = v.pState?.[v.target];
    if (ts === "live") return "AMQ posting (target live)";
    if (ts === "departing") return "AMQ posting (target departing)";
    return "AMQ posting (target departure finished)";
  }
  if (v.sendPc === "post_done") {
    return v.pState?.[v.target] === "live"
      ? "AMQ landed on live target"
      : "AMQ landed on departed target";
  }
  // sendPc === "done"
  if (v.target === "hub") return "Settled Hub-only";
  if (anyRead) return "Read by personal agent";
  if (liveHasUnread) return "Visible in live personal inbox";
  if (!anyLive) return "Waiting for next personal adoption";
  if (anyDeparting || anySweep) return "Failover sweep in progress";
  return v.adoptCount < 1
    ? "Stranded in departed inbox (peer live)"
    : "Stranded in departed inbox (peer live, no further adoption)";
};

export const group = (v) => {
  const anyRead = v.inbox?.p1 === "read" || v.inbox?.p2 === "read";
  const liveHasUnread =
    (v.pState?.p1 === "live" && v.inbox?.p1 === "unread") ||
    (v.pState?.p2 === "live" && v.inbox?.p2 === "unread");
  const anyLive = v.pState?.p1 === "live" || v.pState?.p2 === "live";
  const anyDeparting = v.depPc?.p1 !== "none" || v.depPc?.p2 !== "none";
  const anySweep = v.adoptSweep?.p1 !== "none" || v.adoptSweep?.p2 !== "none";

  if (
    v.sendPc === "done" &&
    v.target !== "hub" &&
    !anyRead &&
    !liveHasUnread &&
    anyLive &&
    !anyDeparting &&
    !anySweep
  ) {
    return "Stranded";
  }
  if (v.sendPc === "done" || v.sendPc === "refused") return "Delivered";
  if (v.sendPc === "posting" || v.sendPc === "post_done") return "MidDelivery";
  return "Routing";
};

export const colors = {
  Routing: "tan",
  MidDelivery: "blue",
  Delivered: "teal",
  Stranded: "pink",
};

export const step = (action, from, to) => {
  switch (action) {
    case "RouteNarratorMail":
      return to.target === "hub"
        ? "route to Hub inbox (no live personal)"
        : "route to live personal agent";
    case "AdmitsPass":
      return "pre-append gateway check passes";
    case "AdmitsRefuse":
      return "pre-append gateway check refuses departed peer";
    case "KeepInHubInbox":
      return to.sendPc === "done"
        ? "keep in Hub inbox and settle Hub-only"
        : "keep in Hub inbox before AMQ";
    case "StartAMQPost":
      return "start AMQ delivery";
    case "StartAMQPostRefused":
      return "post gateway refuses departed peer (fall back to Hub)";
    case "AMQPostDeliver":
      return "AMQ writes target inbox";
    case "FinishNarratorPost":
      return "repair wakers and finish send";
    case "PersonalDepart":
      return "personal agent departs";
    case "FinishDepScan":
      return "departure snapshots unread mail";
    case "FinishDepLockSelect":
      return "departure locks message and selects live peer";
    case "RedelAMQWrite":
      return "departure writes failover copy";
    case "RedelPutRecord":
      return "record redelivery";
    case "StoreFinishDeparture":
      return "check binding and finish departure";
    case "AdoptPersonal":
      return "publish adopted personal lease";
    case "AdoptProvision":
      return "provision adopted personal under handle lock";
    case "AdoptSweepScan":
      return "adoption snapshots departed peer unread mail";
    case "AdoptSweepLockSelect":
      return "adoption locks message and selects live peer";
    case "AdoptSweepAMQWrite":
      return "adoption writes failover copy";
    case "AdoptSweepPutRecord":
      return "adoption records redelivery";
    case "PersonalRead":
      return "live personal agent reads mail";
    case "Done":
      return "quiescent";
    default:
      return action;
  }
};
