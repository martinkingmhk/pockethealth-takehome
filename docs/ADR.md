# Architecture Decision Records

fourteen decisions, each as context, what was chosen, what was rejected, and what
it costs.

| # | Decision |
|---|---|
| [0001](#0001-receive-over-http-keep-ingestion-transport-agnostic) | Receive over HTTP, keep ingestion transport-agnostic |
| [0002](#0002-status-codes-answer-will-a-retry-help) | Status codes answer "will a retry help?" |
| [0003](#0003-retain-every-payload-verbatim) | Retain every payload verbatim |
| [0004](#0004-identity-is-msh-3-msh-4-msh-10) | Identity is (MSH-3, MSH-4, MSH-10) |
| [0005](#0005-last-write-wins-non-destructively) | Last-write-wins, non-destructively |
| [0006](#0006-hand-roll-the-parser) | Hand-roll the parser |
| [0007](#0007-conformance-rules-are-loaded-configuration) | Conformance rules are loaded configuration |
| [0008](#0008-select-profiles-on-msh-9-alone) | Select profiles on MSH-9 alone |
| [0009](#0009-truncation-is-an-inference-not-a-reason) | Truncation is an inference, not a reason |
| [0010](#0010-reject-multi-message-payloads-whole) | Reject multi-message payloads whole |
| [0011](#0011-unsupported-message-types-are-not-dead-letters) | Unsupported message types are not dead letters |
| [0012](#0012-assume-utf-8-but-verify-it) | Assume UTF-8, but verify it |
| [0013](#0013-model-the-order-group-positionally) | Model the order group, positionally |
| [0014](#0014-reject-multi-patient-messages) | Reject multi-patient messages |

---

## 0001: Receive over HTTP, keep ingestion transport-agnostic

**Context.** The brief specifies HTTP. Most HL7 v2 feeds ride MLLP over TCP, and
three more providers are queued behind Woodbine.

**Decision.** Serve HTTP, but confine all HTTP knowledge to `internal/httpapi`.
`internal/ingest` takes bytes and metadata and has no HTTP import.

**Consequences.** An MLLP listener becomes a second package rather than a
rewrite, and the ingestion policy is testable against the real samples with no
server running. Costs one indirection for a service with one transport today.

## 0002: Status codes answer "will a retry help?"

**Context.** Woodbine's sender retries on any non-2xx, and Maya has previously
been taken down by a provider retrying too hard. The status code is control flow
on someone else's machine.

**Decision.** 2xx = we hold it and processed it, stop retrying. 4xx = we hold it,
it is permanently unprocessable and is in the dead letter queue with a reason,
retrying identical bytes cannot help. 5xx = we do not consider it successfully
received, so retry — we may still hold a copy for forensics. `422` rather than
`400` for an unprocessable payload, since the HTTP request itself was well
formed; `503` with `Retry-After` where a resend has a real chance of working
(see 0009).

**Rejected.** *2xx plus a quarantine record* — avoids the retry loop, but a 200
makes the defect invisible on the sender's side and we absorb a bug only they can
fix.

**Consequences.** A permanently-broken message is retried forever and there is no
rate limiting. Accepted exposure; the honest mitigation is a rate limiter, not a
status code. Can use supression if sending same broken messages multiple times.

## 0003: Retain every payload verbatim

**Context.** Rules will be wrong, the parser will have gaps, and someone will ask
what a provider actually sent three months ago.

**Decision.** Every payload is written to `raw_messages` as a `BLOB` before any
verdict — accepted, dead-lettered or unsupported alike. Bytes, never a Go string,
since terminators are `\r` and the encoding is undeclared.

**Consequences.** Reprocessing after a parser fix is possible and provenance is
answerable. Costs storage and a second copy of PHI, which makes retention policy
an obligation rather than a nicety.

## 0004: Identity is (MSH-3, MSH-4, MSH-10)

**Context.** MSH-10 is unique per sender, not globally.

**Decision.** Sending application, sending facility and control ID together,
enforced by the partial unique index `idx_messages_current` rather than by
application code. All three mappings are mandatory in a profile.

**Rejected.** *MSH-10 alone* — two providers collide. *Facility plus control ID*
— a hospital routinely runs a RIS and a PACS with independent sequences, so
`RIS MSG00001` would silently supersede `PACS MSG00001`.

**Consequences.** Omitting a mapping silently *narrows* the key rather than
failing loudly, hence the load-time check. Identity is still asserted by the
sender, since these fields come from the payload.

## 0005: Last-write-wins, non-destructively

**Context.** A repeated control ID is either a benign retry or an amended report,
and at MSH-10 alone the two are indistinguishable. Radiology reports do get
amended.

**Decision.** Newest wins, but the previous row is marked `superseded_at` rather
than overwritten. The unique index applies `WHERE superseded_at IS NULL`, so one
current version coexists with full history.

**Rejected.** *Reject duplicates* — silently swallows a correction. *Overwrite in
place* — lets a truncated resend clobber a good report with no way back.

**Consequences.** Daniel's answer decides whether this is aimed at the right problem. 
If amendments reuse the control ID, it is exactly right. If they arrive with a new one, 
a repeat is always a benign retry, the versioning is unnecessary, and the real gap is elsewhere 
— an amendment would land as an unrelated row, and linking it to the report it corrects 
needs OBR-3 or the OBX-11 status transition, not MSH-10.

## 0006: Hand-roll the parser

**Context.** How malformed input degrades is the substance of this problem. The
Go HL7 ecosystem is thin and unevenly maintained for code handling PHI.

**Decision.** Write the ER7 parser directly. All five delimiters read from
MSH-1/MSH-2 rather than assumed; all four nesting levels resolved, defaulting to
the first repetition and first subcomponent so a mapping naming only a component
still yields `DOE` from `DOE&SMITH`.

**Rejected.** A third-party HL7 library: error behaviour on malformed input would
be someone else's decision, and "the library did it" is a weak answer.

**Consequences.** Scope is explicitly limited.

## 0007: Conformance rules are loaded configuration

**Context.** No interface specification exists for any of the four providers,
Woodbine included. Every rule is inferred from four sample messages, and every
HL7 v2 feed is a dialect.

**Decision.** Required fields, cardinality and field mappings live in
`config/profiles/*.yaml`, loaded at startup. The Go contains no HL7 field
knowledge. The service refuses to start with no valid profiles.

**Rejected.** *Rules as a Go table* (the version before this) — correct, but only
editable by someone who builds Go. *Embedding profiles with `go:embed`* — a rule
change would need a rebuild, which defeats the purpose.

**Consequences.** A new message type is a file and a restart. The new failure
mode is a profile that is quietly wrong, so the loader rejects unknown keys,
undeclared segments, missing identity mappings and duplicate claims, and the test
suite loads every shipped profile. Adds one dependency (`yaml.v3`), chosen over
JSON because provider quirks need comments.

## 0008: Select profiles on MSH-9 alone

**Context.** With rules in config, per-provider rulebooks became possible.

**Decision.** `match.message_type` reads MSH-9 and is the only criterion.
`ORU^R01` beats a bare `ORU`; exactly one profile may claim a pattern.

**Rejected.** *Matching on MSH-3, MSH-4 and MSH-12* Those fields are 
populated by the sender, so choosing the rulebook from what the message 
claims about itself lets a sender pick their own validation —
contradicting the argument that MSH-4 is untrustworthy as an identity.

**Consequences.** One rulebook per message type, shared by everyone, so it must
be safe for a provider nobody has looked at. `oru-r01.yaml` therefore does not
require OBX-3, though every Woodbine sample carries it.

## 0009: Truncation is an inference, not a reason

**Context.** Truncation is two problems. Cut off *in transit* means we never
received the message — retry fixes it, 5xx. Cut off *by the sender* means the
request arrived complete and the HL7 inside is short — retry yields identical
garbage, 4xx.

**Decision.** Report the rule that broke (`missing_required_field`,
`missing_required_segment`) and carry the cause as a separate `likely_truncated`
flag and column. The inference is "damage confined to the tail".

The inference also decides the status code. A truncated message is answered
`503` with `Retry-After`, not `422`: a sender that mis-maps a field leaves a hole
with later fields still present, while a clean run-off the end is what an
interrupted write looks like — and only the second can be fixed by sending the
same message again. It is the one rejection where a resend is worth inviting.

**Consequences.** The two below break the same rule, and the flag is what
separates them — one is answered `503`, the other `422`. A spike in the first is
a wire problem across a run of messages; a spike in the second is their interface
engine mis-mapping one field. Different people fix them, so it gets its own
column.

The cost of inviting the resend: if the truncation is in fact permanent, every
retry writes another `raw_messages` and `dead_letters` row. `Retry-After` paces
that but does not bound it; suppressing repeats by payload hash is the fix, and
is not built.

```
OBX|1|TX|71020^CHEST^CPT||Lung fields are    → cut off, transmission defect
OBX|1||71020^CHEST^CPT||Report body.|...|F   → hole at OBX-2, mapping defect
```

## 0010: Reject multi-message payloads whole

**Context.** Sample 06 is two complete, individually well-formed ORU messages in
one payload — a real sender framing bug.

**Decision.** One POST is one message. More than one MSH is dead-lettered entire,
checked before conformance, since reporting the second message's fields as
violations of the first would be misleading.

**Rejected.** Splitting on MSH boundaries and ingesting both. Loses less data —
but silently normalising a sender's framing bug means nobody ever fixes it, which
is how four providers each ship a different quirk.

**Consequences.** Nothing is lost; raw bytes are retained and both messages are
recoverable. Until someone works the queue, two real reports sit unprocessed.

## 0011: Unsupported message types are not dead letters

**Context.** Sample 08 is a well-formed ADT^A01. It parses fine; it just isn't a
type we handle.

**Decision.** Store it, mark the outcome `unsupported`, count it in `/stats`,
return 2xx.

**Rejected.** Dead-lettering it. Putting working-as-intended traffic into a queue
that means "something needs fixing" trains whoever reads that queue to ignore it
— which is how a real defect gets missed.

**Consequences.** A provider whose outbound is broad by design is not treated as
broken. A genuinely misconfigured filter still surfaces, as a rising count.

## 0012: Assume UTF-8, but verify it

**Context.** MSH-18 is empty in every sample, so no character set is declared.

**Decision.** Assume UTF-8 and validate it, rejecting invalid sequences with a
distinct reason code.

**Rejected.** Trusting the assumption. The failure mode of guessing wrong is not
an error — it is a silently mangled patient name found months later, and accented
names are routine in Ontario.

**Consequences.** Converts silent corruption into a loud, attributable rejection.
A sender legitimately using latin-1 is rejected until someone adds a decode step.

## 0013: Model the order group, positionally

**Context.** Real ORU^R01 nests `ORDER_OBSERVATION`: one message can report
several orders, each with its own OBR and OBX set. Flattened, a patient's chest
X-ray and CT arriving together merged into one report — a wrong answer, not a
tidiness problem.

**Decision.** An `orders` table, one row per OBR, with `observations` pointing at
`order_id`. In a profile the order is a nested `mapping.order` block carrying its
own `observations`. **Every OBX belongs to whichever OBR most recently preceded
it** — the nesting the standard expresses structurally, expressed positionally.

**Rejected.** *Full segment groups* in the profile model, which is what the
standard actually describes. Positional attribution gets the same answer for
every conforming message at a fraction of the complexity. Also rejected:
*normalising the schema without changing the parser* — an `orders` table the
parser cannot populate correctly is worse than an honest flat one, because it
looks like it handles the case.

**Consequences.** Correct only while OBR precedes its own OBX segments, which
conforming senders do. An OBX before any OBR starts an implicit empty order
rather than being dropped, so the result is preserved and visibly unattributed.
Malformed *ordering* would misattribute rather than fail — the residual risk of
choosing position over structure.

## 0014: Reject multi-patient messages

**Context.** `PATIENT_RESULT` also repeats: one ORU^R01 may legally carry results
for more than one patient. The parser tracks segments as a flat list and has no
notion of which OBR belongs to which PID.

**Decision.** `PID` is `max: 1` in the profile. A second PID dead-letters the
message.

**Rejected.** Accepting it and attributing everything to the first PID.

**Why.** That failure is worse than a rejection, not milder: a second patient's
results would be filed silently under the first patient's demographics. A dead
letter is visible and recoverable; a misattributed report is neither, and it is
the kind of error that reaches a clinician.

**Consequences.** A conforming multi-patient sender is rejected until segment
groups exist. Recorded in the profile as a cardinality rule with the reasoning
inline, so whoever relaxes it sees why it was set.
