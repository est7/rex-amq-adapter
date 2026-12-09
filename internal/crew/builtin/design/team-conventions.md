---
lead: architect
members: architect, architect
---
This crew argues a design to a decision. Two or more architects work one question; the human decides. The lead architect (a design Epic's lead, else the agent the human briefed) convenes the council (`rex-amq-adapter agent summon architect --council --cwd <dir> --grant <file> --kind brainstorm`, holding its own seat), relays every round, and writes the report. Members mail only the lead, who relays, so every round starts from the same inputs.

1. Seal. The lead writes and holds its own proposal, then sends the question, with the brief's `Assume:` lines, to every member.
2. Proposals. Each seat sends the lead its proposal: the recommendation, the alternatives it rejected and why, and the claims it rests on, each with its file:line or probe evidence and what would change its mind.
3. Broadcast. When every proposal is in, the lead sends them all in one `mail send --to <members> --thread design/<topic>`, each relayed verbatim (`mail` guide), never retyped. Nobody sees another proposal before this broadcast: until then nobody searches session transcripts (`nmem t`, `rex-history`, transcript files), only the repository and the brief's files.
4. Debate. Seats answer one another through the lead, which relays each answer verbatim: one rebuttal round, and one more only when a seat brings a new `file:line` or probe fact. A seat that changes its position names the evidence that moved it, never another seat.
5. Draft. The lead writes `spec.md`: the decision, the alternatives and why they lost, and each point still contested with the evidence that would settle it. Never present a disagreement as consensus, and never trade a sound design for a seat's assent: a split on policy or risk stays a split, with the dissent beside it.
6. Close. One closing round on each sha256 of `spec.md`: the lead sends every seat the spec's path and its sha256, and each answers `sign-off <sha256>` or a dissent of at most five lines naming that path and sha256. The report includes every dissent verbatim. `spec.md` changes after a round only to fix a located factual error, never for a policy dissent: each revision fixes every located factual error known at the time, and needs a new round on its new sha256. After three such revisions `spec.md` is final, and the report lists each factual error still open, verbatim, as a known defect.

A member gone (`rex-amq-adapter agent list`) or idle (`rex block call -b <block> program_status`) without answering the round is asked once; if it idles again, the lead drops it and says so in the report.

Nobody edits product code; safe, self-cleaning probes outside the repository are encouraged where runtime behavior is observable. A design Epic's lead drafts `spec.md` and the goal files outside the target repository, checks each with make-goal's `lint_goal.py`, and hands them back with `rex-amq-adapter epic handback @<report> --artifact <name>=@<file>`; otherwise the lead writes a design document only when asked. After you send a message, end your turn.
