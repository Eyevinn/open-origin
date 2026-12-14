# open-origin — The documents

Every document the repository owns, with the question it answers, the question it **refuses**, and
who is asking. A refusal is not a gap: it is a claim that the question has a better home, and it
names that home. The test of this page is that you can name the document that answers a question
from here alone, without opening one to find out you were wrong.

Placing a **new** paragraph is the same map read backwards, and § 3 is that rule.

---

## 1. Inventory

### Root

| File | The question it answers |
|---|---|
| [`README.md`](../README.md) | What is this, what does it do today, and where is everything else? |
| [`CONTEXT.md`](../CONTEXT.md) | What does this word mean here, and which word should I use? |
| [`REQUIREMENTS.md`](../REQUIREMENTS.md) | What is in scope, at what priority, under what ID, built on which reused library? |
| [`CLAUDE.md`](../CLAUDE.md) | What must an agent know before its first edit in this repository? |
| [`AGENTS.md`](../AGENTS.md) | Which operating rules, learned by losing work, does no gate or other document state? |
| [`CHANGELOG.md`](../CHANGELOG.md) | What changed for a user of the binary or `pkg/`, release by release? It refuses the why: that is the commit message's and the PR's. |
| [`CONTRIBUTING.md`](../CONTRIBUTING.md) | How do I report a bug or propose a change, and under what terms? It refuses the how of the change: that is the developer guide's. |
| [`LICENSE`](../LICENSE) | Under what terms may I use, change and redistribute this code? |

### The guides

| File | The question it answers |
|---|---|
| [`user-guide.md`](user-guide.md) | I am running this binary — what do I do, what will I see, and what will it cost me? |
| [`developer-guide.md`](developer-guide.md) | I am changing this code — where does it live, what rule governs it, which gate proves it, and why is it built this way? |
| [`runbook.md`](runbook.md) | Something fired at 3am — what is the threshold, why that number, and what do I do? |
| [`verification.md`](verification.md) | How do we know a claim about the node is true — which judge, which gate, what each layer cannot see, and how is the picture re-run when the system grows? It refuses the gates' own recipes (developer guide § 4), the test conventions (§ 6), the contract's prose (user guide) and any number measured on a date (a record). |

### The timing contract — `timing/`

Living documents by ID, cited by issues, named shapes and the map records; each row states what the node does at HEAD and names the open issue that departs from it.

| File | The question it answers |
|---|---|
| [`timing/predicates.md`](timing/predicates.md) | What may a stream do, and what does the node do inside and outside each clause of the timing contract (C1–C16)? It refuses the operator's prose (user guide), the thresholds' arguments (ADR-0008) and any measurement (the map records). |
| [`timing/invariants.md`](timing/invariants.md) | What is true of the timing stage's state after every unit (A1–E2), and which decision or issue does each statement encode? It refuses the checker's mechanism (developer guide) and the oracle's laws (`timing/predicates.md` § 4). |

### Design authority

| File | The question it answers |
|---|---|
| [`system-architecture.md`](system-architecture.md) | What would the full 24/7 + events + retrieval + VOD/FAST system look like, and which of four candidate architectures does it take? |
| [`architecture.md`](architecture.md) | What does the code actually do today, in 4+1 views, at a commit it names? |
| [`landscape.md`](landscape.md) | Why build this rather than wrap Shaka, GPAC, ffmpeg or GStreamer, and which external library does what? |

### Contracts

| File | The question it answers |
|---|---|
| [`contracts/assumptions.md`](contracts/assumptions.md) | What does one component assume of another, of a door, or of a channel before its first read, and what holds it? It refuses the timing stage's own contract (the timing documents, `timing/`), thresholds (the runbook), measurements (the records) and rationale (the ADRs). |
| [`contracts/state-machines.md`](contracts/state-machines.md) | What states can this be in, and what moves it? It answers for eighteen machines no type states: a channel's lifecycle against its content word, a door's loss latch, the node drain and a missing span (SM1–SM4); the two halves of the hand-off (SM5, SM6), the hls-pull follower (SM7), a resumed channel's catch-up (SM8), the SRT door's deferred bind (SM9), a committing spill pack (SM10), the timing reference's epoch and step wait (SM11), the map a restart, takeover or catch-up adopts (SM12), the owed step (SM13), the follow (SM14), the Restart press outcome (SM15), held writes (SM16), and the two ends of a takeover (SM17, SM18); each with the code that moves it and the test that holds it. It refuses thresholds (the runbook), measurements (the records), rationale (the ADRs), and the states of any machine it does not list. |
| [`contracts/constants.md`](contracts/constants.md) | Where does this value come from, and what holds it? It answers for every value the node runs on that no configuration document sets (named constants, inline durations, Go fallbacks, schema defaults), each with its source, the test that fails when it moves, and what the milestone #7 triage did with it. It refuses thresholds an operator acts on (the runbook), measurements (the records) and rationale (the ADRs). |

### ADRs — 17 files

Each answers "what was decided, between which alternatives, and what does it commit us to".

| File | The decision |
|---|---|
| [`adr/0001`](adr/0001-architecture-b-target.md) | Architecture B (write-through archive + stateless views) is the target; A is its single-node profile |
| [`adr/0002`](adr/0002-grid-anchor-and-conditional-active-active.md) | Grid anchoring by wall-clock snap; active/active is conditional |
| [`adr/0003`](adr/0003-multi-node-ha-leader-follower.md) | Multi-node HA is a goal: leader/follower archive with content-fingerprint alignment |
| [`adr/0004`](adr/0004-channel-intervals.md) | Channel Configurations and Intervals: per-configuration grid, monotonic IDs |
| [`adr/0005`](adr/0005-at-rest-encryption-key-model.md) | At-rest encryption: optional, stable per-channel key, rotation as an interval boundary |
| [`adr/0006`](adr/0006-fast-virtual-channels.md) | FAST / virtual channels: scheduler-written timeline, presented as live |
| [`adr/0007`](adr/0007-recordings-epg-driven.md) | Recordings: EPG-driven, retain-in-place or export, trimmed and rebased |
| [`adr/0008`](adr/0008-discontinuity-detection-classification.md) | Discontinuity detection and classification: conceal / re-anchor / reconfigure |
| [`adr/0009`](adr/0009-archive-storage-tiers-packing.md) | Archive storage: tiers, packed objects, sidx/mfra index, configurable granularity |
| [`adr/0010`](adr/0010-thumbnail-subsystem.md) | Thumbnail subsystem: tiled JPEG image track, pluggable generator, archived |
| [`adr/0011`](adr/0011-configuration-management.md) | Configuration management: CUE-validated, templated, transactional — and the config-plane/media-plane word collision |
| [`adr/0012`](adr/0012-missing-data-and-multi-input.md) | Missing data: don't serve, signal, track — and multi-input ABR |
| [`adr/0013`](adr/0013-deployment-topology-node-roles.md) | Deployment topology: node roles, co-location boundary, channel sharding |
| [`adr/0014`](adr/0014-av1-support.md) | AV1 support: `av01` packaging, inband sequence headers, hiav1 slate — *decided, and not built in M3* |
| [`adr/0015`](adr/0015-pull-ingest.md) | Pull ingest: `hls-pull`, the outbound-request policy (`allowHosts`) and the `hls-program-date-time` anchor — *decided; the input and the first read are built (#1248), the per-segment PDT offset and its refusals are #1249's* |
| [`adr/0016`](adr/0016-programme-last-position-trim.md) | A programme's last position is trimmed at delivery: the one exception to ARC-4's no media rewrite |
| [`adr/0017`](adr/0017-takeover.md) | A takeover: a new process takes a running node's sockets and writer beside resume and mint (`serve --takeover`); the term it switches on is one node's, not HA-2's lease |

### Records — `internal/`

Evidence taken at a commit. Each answers "what was run, on what, and what it showed" — not "what
is true now". The index is [`internal/README.md`](internal/README.md): three living files at that
level (the generated `interface-freeze.md`, `ffmpeg-references.md`, `reuse-risks.md`), a routing
table from question to record, and [`internal/archive/`](internal/archive/README.md) holding every
record written up to the close of Milestone 3. A reader picks a record there, not here.

### Tool and fixture READMEs — outside `docs/`

Eight documents live beside the thing they document, under the rule in § 2.4.

| File | The question it answers |
|---|---|
| [`hack/player/README.md`](../hack/player/README.md) | How do I put a real browser player — hls.js, dash.js, Safari's own engine — against a running node? |
| [`hack/viewer/README.md`](../hack/viewer/README.md) | How do I list a node's programmes and play one, live or from its start, in a browser? |
| [`hack/tsfeed/README.md`](../hack/tsfeed/README.md) | How do I feed something other than one clean stream: damaged TS, a cut leg of a ladder? |
| [`hack/macos/README.md`](../hack/macos/README.md) | How does the one lane no Linux runner can run — `mediastreamvalidator`, `hlsreport`, `safaridriver` — compose and report? |
| [`hack/live/README.md`](../hack/live/README.md) | What do the committed live templates own, and what does the Go harness own? |
| [`hack/inspect/README.md`](../hack/inspect/README.md) | How do I dump MP4 boxes while diagnosing, and why is that not a gate? |
| [`internal/channel/testdata/README.md`](../internal/channel/testdata/README.md) | Which of the two layouts in this directory is a given fixture in, and what changes when it moves? |
| [`internal/demux/psi/testdata/README.md`](../internal/demux/psi/testdata/README.md) | Where did these section bytes come from, and who is vouching for them? |

Three of `architecture.md`'s views are also rendered as interactive pages in
[`diagrams/`](diagrams/), with a `.architecture.json` source beside each. Edit the JSON, not the
HTML. A fourth page, [`domain-diagrams.html`](diagrams/domain-diagrams.html), draws `CONTEXT.md`'s
timeline and contribution terms; its source is `domain-diagrams.py` beside it, which names the
entries and code it is drawn from.

---

## 2. The map

### 2.1 The front door and the guides

**[`README.md`](../README.md) — the front door.**

- **Answers:** what is this, what does it do *today*, what is it deliberately not going to do, and
  where is everything else? The roadmap table is the milestone-by-milestone claim, and the
  non-goals are load-bearing.
- **Refuses:** how to run it (user guide), how to change it (developer guide), what number to alarm
  at (runbook), and why any decision went the way it did (the ADRs). It also refuses to be the index
  of every document — that is this page.
- **Audience:** someone who has just found the repository and has not decided to care yet.

**[`user-guide.md`](user-guide.md) — the operator's guide.**

- **Answers:** I am running this binary. What do I type, what will I see, what does each knob cost
  me, and what happens when the feed stops? Configuration, the doors, the always-on channel, what a
  restart costs a deploy.
- **Refuses:** *why* the packager behaves that way — that is developer guide § 8 — and thresholds,
  which are the runbook's. It also refuses code layout.
- **Audience:** an operator, assumed to have no prior knowledge of the project and no intention of
  reading Go.

**[`developer-guide.md`](developer-guide.md) — the contributor's guide.**

- **Answers:** I am changing this code. Where does the thing I am touching live, what rule governs
  it, which gate proves it, which tool version is pinned, how do I debug it — and **why is it built
  this way**? Section 8 holds the arguments the user guide refuses.
- **Refuses:** what to type to run a channel (user guide), what is in scope and at what priority
  (`REQUIREMENTS.md`), and what a decision was *between*. The developer guide states the mechanism a
  decision produced; the ADR states the alternatives it beat. A paragraph beginning "we considered X
  and rejected it" is an ADR's.
- **Audience:** a contributor with the tree checked out. It assumes Go and it assumes `make`.

**[`runbook.md`](runbook.md) — the alerting runbook.**

- **Answers:** what is alarmable, at what number, on what argument for that number, and what to do
  when it fires. Also the two questions only this document asks: what is watched and deliberately
  **not** alarmed (§ 7), and what cannot fire at all in this build (§ 8) — because from a dashboard,
  an absent rule and a rule that cannot fire look identical.
- **Refuses:** how to configure the thing being measured, and why the mechanism behind the metric
  works. A rough test: **a paragraph with no number in it is usually not the runbook's.** The drain
  (§ 13) is the exception that proves it — an operational procedure with no threshold, so it has a
  section of its own rather than a home under the alarms.
- **Audience:** whoever is on call, at the moment a pager goes off.
- **Two mechanical constraints, before editing it at all.** `internal/monitor/alerts_test.go` fails
  `make check` if a rule's `runbook_url` points at a heading that no longer exists, or if an exported
  `open_origin_*` family is named by no rule and nowhere on that page — so renaming an alarm heading is
  a code change, and trimming § 7 can turn the gate red. The weight table between the
  `BEGIN GENERATED` / `END GENERATED` markers is written by `internal/hub/cost_test.go` — never
  hand-edited.

**[`verification.md`](verification.md) — the verification guide.**

- **Answers:** how do we know a claim about the node is true? Which judge (law, invariant, lane or
  trial check) and which gate carry it, what each layer cannot see, what a green gate means, and how
  the picture is re-run when the system grows.
- **Refuses:** the gates' own recipes (developer guide § 4), the test conventions (§ 6), the
  contract's prose (user guide), and any number measured on a date (a record).
- **Audience:** a reviewer reading a PR body or an audit, and a lead re-running the picture; an
  agent is sent here by `AGENTS.md`.

### 2.2 Design authority

**[`REQUIREMENTS.md`](../REQUIREMENTS.md)** — answers what is in scope, under which ID, at what
priority, and against which reused library. Refuses to say whether a requirement is **built**: its
`BEGIN UNBUILT` block answers a narrower question — "has any `.go` or `.cue` file ever named this
ID" — and `make conventions` keeps that list exact in both directions. Audience: whoever is deciding
what to build next, or citing an ID in a package charter.

**[`CONTEXT.md`](../CONTEXT.md)** — answers what a word means here and which word to use, with an
`_Avoid_` line per term. Refuses implementation and rationale (the term's ADR). Audience: anyone
writing prose, code, a commit message or an issue here; `make conventions` greps for three of its
rulings and requires every package charter to cite it.

**The two architecture documents are split by tense, and each says so in its opening paragraph.**
`system-architecture.md` argues between four candidate architectures — **future tense** — so a
paragraph of it read as a description of the build is a design option mistaken for a shipped fact.
`architecture.md` describes the code at a commit it names, every structural claim with its source
path — **past tense** — and a claim in it is true of that commit and owed a re-grep at any other.
The test is one line: a capability in `system-architecture.md` and not in `architecture.md` has not
been built. `make conventions` holds `architecture.md`'s build-unit table to the packages under
`internal/`.

**[`landscape.md`](landscape.md)** — answers why this is built rather than wrapped around Shaka,
GPAC, ffmpeg or GStreamer, which external library covers which part, and what no engine gives you.
Refuses to describe what was actually built. Note the date on each claim.

**[`CLAUDE.md`](../CLAUDE.md)** — answers what an agent must know before its first edit. Refuses
everything else, deliberately: it is a pointer file and its job is to be read in full every session.

**[`AGENTS.md`](../AGENTS.md)** — answers which operating rules an agent in a worktree must know that
no gate enforces and no other document states. `CLAUDE.md` imports it. Refuses any rule the tree
already holds, which it points at instead, and any rule true only on one machine. Each rule cites
its row in the dated harvest record under `internal/archive/audit/`.

### 2.3 Trees with their own rule

**[`adr/`](adr/) — decisions, fixed at their date.** An ADR answers what was decided, between which
alternatives, on what evidence, and what it commits us to. It refuses to say what the code does now;
that is the point of the form. The rule for the tree: an ADR is appended to, never rewritten. A
decision that no longer holds gets a **new** ADR that names the one it supersedes.

**[`internal/`](internal/README.md) — records, not a fifth guide.** Every record answers "what was
run, on what, and what it showed", at a named commit, on a named date, and collectively they refuse
"what is true now" — evidence ages without becoming wrong. So they are never rewritten to match the
present, and a guide must not cite a record for a claim about current behaviour: it cites the record
for the *measurement* and states the current behaviour itself. Three files at that level are not
records: `interface-freeze.md` is generated by `go generate ./pkg/api` and gated by `make api-freeze`
(never edit it; run `make generate`); `ffmpeg-references.md` and `reuse-risks.md` are living
references, dated claim by claim. Superseding evidence goes in a new record under `archive/`;
nothing outside the tree edits anything inside it.

### 2.4 Documentation outside `docs/`, and why it is exempt

> **A document whose subject is a directory belongs in that directory.**

`hack/tsfeed/README.md` answers "how do I run these three scripts"; a reader arrives by opening the
directory, not by searching the guides. The exemption covers how to run the thing and what its
output means. It does not license an argument about how the packager works (developer guide), a
threshold (runbook), or what a run of it proved on a date (`internal/archive/`).

| Question | Where it goes |
|---|---|
| How do I run the thing in this directory? | that directory's README |
| What do its outputs mean? | that directory's README |
| Why is the system it exercises built this way? | developer guide |
| What number makes its output alarming? | runbook |
| What did a run of it prove, on what date? | `internal/archive/` |

---

## 3. Which document takes this paragraph

Four documents answer four questions, and a paragraph rarely announces which one it is. A paragraph
that answers two readers at once is in the wrong document for one of them.

| Document | Its one question | The reader's next move |
|---|---|---|
| `README.md` | What is this, what does it do today, and where is everything else? | decides whether to keep reading at all |
| `user-guide.md` | I am running this binary — what do I do, what will I see, what will it cost me? | **types** something |
| `developer-guide.md` | I am changing this code — where is it, what rule governs it, which gate proves it, and why is it built this way? | **edits** something |
| `runbook.md` | Something fired — what is the threshold, why that number, what do I do? | **decides whether to act now** |

Read the paragraph and ask what its reader does in the next sixty seconds. Then apply these in
order and stop at the first that fires:

1. **Does it carry a number something should alarm at, with an argument for that number?** →
   **runbook**. A threshold stated anywhere else is a second copy that will drift from
   `deploy/alerts.yaml`. Inverted: a paragraph with no number in it is usually not the runbook's.
2. **Does it record what was measured, on what, on a date?** → **`internal/archive/`**, as a record.
   A guide cites the record and states the current behaviour in its own words.
3. **Does it say what was decided and what it was decided *against*?** → **`adr/`**. The developer
   guide holds the mechanism a decision produced; an ADR holds the alternatives it beat.
4. **Does it answer "why is it built this way"?** → **developer guide § 8**.
5. **Does it answer "what do I do and what will it cost me"?** → **user guide**.
6. **Is it a claim about the project as a whole — what ships, what is deliberately not being built,
   where to start?** → **README**.

Nothing reaches the bottom of that list. A paragraph that seems to is usually two paragraphs: split
it, and pay the cost the split creates — **every pointer names where the content went**. Code
comments cite section numbers, so `grep -rn 'user-guide\|developer-guide\|runbook' --include='*.go'`
is part of moving a section, not an afterthought.

**The documents this rule does not govern.** `CONTEXT.md` takes a paragraph only when it is a
definition. `REQUIREMENTS.md` only when it changes what is in scope or at what priority — and citing
a requirement ID in a new `.go` or `.cue` file is a documentation change too, since `make
conventions` gates its `UNBUILT` block. `CLAUDE.md` takes nothing. `AGENTS.md` takes a paragraph
only when it is an operating rule an agent has tripped and no other document states: one sentence
and the harvest row that argues for it. `CHANGELOG.md` takes one or two lines under `[Unreleased]`
per change a user would notice, naming the affected command, flag, config key or API. The seven
READMEs outside `docs/` follow § 2.4.

**Adding a document** is a new row in § 1, in the same commit, and the row is not finished until it
can state what the document **refuses**. If the honest refusal is "anything the others don't take",
the document does not have a question of its own yet, and its paragraphs belong in one of the four
above.
