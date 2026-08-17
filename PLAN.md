# Plan

Working log, kept as I went rather than reconstructed afterwards.

---

## Requirements gathering and setup

**Brainstorm with Claude.** Two documents doing different jobs: Maya's email is
the input, the engineering note underneath is the acceptance criteria, and the
gap between them is the exercise. Three things in her email set the direction —
*"the format is 'standard' (whatever that means)"* is already half-aware that it
isn't; *"they currently send to another vendor"* means their outbound is already
stable and already shaped to someone else's expectations, so we inherit whatever
those two negotiated; *"3 other providers lined up"* is framed as upside but is
really scope, because the second integration is where you find out what you
hardcoded in the first.

**My setup: idempotency, deduplication strategy, status code behaviour.**
The answer that mattered most: their sender retries on any non-2xx, and Maya has previously
been taken down by a provider retrying too hard. That one fact drove the whole
response-code design.

**Identity is (MSH-3, MSH-4, MSH-10); last-write-wins, non-destructive.**
Control IDs are unique per sender, not globally, so MSH-10 alone lets two
providers clobber each other. Facility plus control ID isn't enough either — one
hospital routinely runs a RIS and a PACS with independent sequences, so without
MSH-3 in the key `RIS MSG00001` would silently supersede `PACS MSG00001`. The
previous version is marked `superseded_at` rather than overwritten, enforced by a
partial unique index: rejecting duplicates would swallow an amended report, and
overwriting in place would let a truncated resend destroy a good one.

**Claude questions: transport, encoding standard, PHI handling.** Transport is
HTTP, confirmed — asked first because HL7 v2 usually rides MLLP over TCP, and if
Woodbine's engine only spoke MLLP an HTTP endpoint would be a demo rather than an
integration. Encoding: assume UTF-8 and document it, which I implemented as
assume *and verify*, because guessing wrong isn't an error, it's a silently
mangled patient name found months later. PHI: encrypted in transit and
audit-logged, the rest my call.

**Ask Claude to set up an Echo server template.** Bare `POST /messages` taking a
raw body, so there was something to run against the samples before any HL7 logic
existed.

**Set up migrations and env file.** `golang-migrate` over embedded SQL, applied
at startup, so the schema is versioned from the first commit rather than
retrofitted — which is what made the order-group change in step 3 a migration
instead of a rewrite.

**Open questions:**

- Does MSH-10 recycle?
- **Does an amended report arrive with a new control ID or the same one re-sent?**
  This decides whether deduplication is aimed at the right problem at all. If
  amendments reuse the control ID, the versioning is exactly right. If they
  arrive with a new one, a repeat is always a benign retry, the versioning is
  unnecessary, and the real gap is linking an amendment to the report it corrects
  — which needs OBR-3 or the OBX-11 status transition, not MSH-10.

---

## Architecture setup

Goal: remain flexible for the service to support different service providers.

**Transport layer: HTTP** (can be replaced with other sources). All HTTP
knowledge is confined to `internal/httpapi`; `internal/ingest` has no HTTP
import, so its tests run the real sample files through the real policy with no
server involved, and an MLLP listener would reuse it unchanged.

**Policy: support a different MSH-9 type by adding a config file.** Every
conformance rule and field position lives in `config/profiles/*.yaml`; the Go
carries no HL7 field knowledge. Profiles are selected on **MSH-9 alone** —
MSH-3 and MSH-4 are populated by the sender, and letting them choose the rulebook
lets a sender choose their own validation.

```
transport      HTTP today, possibly MLLP for the next provider
    ↓  raw bytes + provenance
policy         what we do about a payload, and what we tell the sender
    ↓
parsing        what a payload actually IS
    ↓
persistence
```

```
2xx  we hold your message and processed it        → stop retrying
4xx  we hold your message, it is permanently bad  → retry cannot help
5xx  we hold your message                         → retry is correct
```

The alternative was 2xx plus a quarantine record, which avoids the retry loop
entirely. Rejected on visibility: a 200 makes the defect invisible on Daniel's
side — his error queue stays clean, his ops team never notices, and we
permanently absorb a bug only they can fix. Note that 4xx still means custody was
taken; nothing is ever discarded.

**Sample 06 rejected whole rather than split.** Both messages are individually
well-formed and I could have ingested them. One POST is one message, and
normalising their framing bug means nobody ever fixes it. Nothing is lost — the
raw bytes are retained and both are recoverable.

**Sample 07 should be 5xx status code.** Truncation is two problems, and it is an
inference rather than a rule: cut off *in transit* means we never received the
message, cut off *by the sender* means the request arrived complete and the HL7
inside it is short. The reason code reports the rule that broke
(`missing_required_field`) and `likely_truncated` carries the cause I'm guessing
at — damage confined to the tail. When that flag is set the answer is `503` with
`Retry-After` rather than `422`, because a resend has a real chance of working.
It is the one rejection worth inviting a retry for. The cost, stated rather than
hidden: if the truncation is in fact permanent, every invited retry writes
another row. `Retry-After` paces that but doesn't bound it — payload-hash
suppression would, and isn't built.

**Sample 08 is not a dead letter.** It parsed fine, it just isn't ours. Their
outbound may be broad by design, and putting working-as-intended traffic in a
queue that means "something needs fixing" trains whoever reads that queue to
ignore it.

**1st Claude version: hardcode value to bypass the 3 failed test cases.** Three
hand-written checks — MSH shorter than its delimiters, OBX missing field 11, zero
OBX segments. Every test passed, because the tests were derived from the same
three broken samples as the checks. It enforced exactly the rules my test data
happened to need. "All tests pass" was evidence of nothing.

**2nd Claude version: generalized version but hardcode the config file.** Rules
as a Go table, validated generically: every violation reported instead of the
first, unmodelled segments carried along untouched rather than dead-lettering an
otherwise good report, and one redundant reason code (`no_observations`)
eliminated — it was just a missing required segment one level up.

**3rd Claude version: allow multiple config files.** The table moved out of Go
entirely. There is no interface specification for any of the four providers,
Woodbine included, so every rule I have is inferred from four samples and some of
them are wrong; making the rules data means that discovery costs a YAML edit
rather than a release, and can be done by whoever is actually talking to the
provider. `TestNewMessageTypeNeedsOnlyAFile` proves it: the ADT sample goes from
`unsupported_message_type` to fully parsed without a line of Go changing. The new
failure mode is a profile that is quietly wrong, so the loader rejects unknown
keys, mappings pointing at undeclared segments, missing identity mappings and
duplicate claims, and refuses to start rather than degrade.

**Added delimiter test cases.** Which found that the parser read all five
delimiters and split on only three: `MR~PT002` came back as an identifier type
and `DOE&SMITH` as a family name. None of the eight samples contain a `~` or an
`&` in a position that would expose it, so every test had passed. Second time in
this exercise that green tests meant my tests shared my code's blind spot.

---

## 3. Documentation

Polish documentation to make it concise and readable. `docs/ADR.md` carries each
decision as context / chosen / rejected / cost, `docs/dataflow.md` the diagrams,
and the README a summary that points at both.

**1 round of code review:**

**Express segment groups.** The model was flat. Real ORU^R01 nests
PATIENT_RESULT / ORDER_OBSERVATION, so a message carrying results for two
separate orders flattened into one report — a patient's chest X-ray and CT
arriving together merged, which is a wrong answer rather than a tidiness problem.

Fixed rather than logged: migration `0002_order_groups` adds an `orders` table,
one row per OBR, with `observations` repointed at `order_id`, and the profile
gains a nested `mapping.order` block carrying its own `observations`. Attribution
is positional — **every OBX belongs to whichever OBR most recently preceded it**
— which is the nesting the standard expresses structurally, at a fraction of the
complexity, and gets the same answer for every conforming message.

The other half of the group is *not* modelled: PATIENT_RESULT also repeats, and
the parser has no notion of which OBR belongs to which PID. So `PID` is `max: 1`
and a second patient dead-letters the message. Accepting it would file a second
patient's results silently under the first patient's demographics, which is worse
than a rejection, not milder — a dead letter is visible and recoverable, a
misattributed report is neither.
