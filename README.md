# HL7 ORU Ingestion Server

Receives HL7 v2 radiology reports (ORU^R01) over HTTP, parses them, and persists
them to SQLite. Go 1.24, Echo, `mattn/go-sqlite3`.

Every conformance rule and field position lives in `config/profiles/*.yaml`, not
in Go. Onboarding a provider — or supporting a new message type from one we
already have — is a file plus a restart.

## Run

```bash
docker compose up --build
```

Listens on `http://localhost:8080`. Conformance profiles are read from
`config/profiles/` at startup, mounted read-only into the container — the
service refuses to start if that directory is empty.

## Test

```bash
go test ./...
```

Then end-to-end against the supplied samples:

```bash
for f in samples/*.hl7; do
  printf '%-32s ' "$(basename $f)"
  curl -s -o /dev/null -w "HTTP %{http_code}\n" \
    -X POST http://localhost:8080/messages \
    -H "Content-Type: text/plain" --data-binary @"$f"
done
```

Expected:

```
01_oru_valid_minimal.hl7         HTTP 202
02_oru_valid_01.hl7              HTTP 202
03_oru_valid_02.hl7              HTTP 202
04_oru_duplicate_retry.hl7       HTTP 202   (supersedes 02)
05_malformed.hl7                 HTTP 422
06_malformed_double_msh.hl7      HTTP 422
07_malformed_truncated.hl7       HTTP 503
08_adt_wrong_type.hl7            HTTP 202   (stored, not processed)
```

Then look at what landed:

```bash
curl -s localhost:8080/stats                    # counts by outcome
curl -s localhost:8080/messages                 # current reports
curl -s "localhost:8080/messages?include_superseded=true"
curl -s localhost:8080/messages/4               # one report + observations
curl -s localhost:8080/dead-letters             # what was rejected, and why
curl -s localhost:8080/raw/6                    # original bytes, unmodified
```

## API

| Method | Path | Purpose |
|---|---|---|
| `POST` | `/messages` | Ingest one HL7 message (`text/plain`, raw body) |
| `GET` | `/messages` | Current reports; `?include_superseded=true` for history |
| `GET` | `/messages/:id` | One report with its observations |
| `GET` | `/raw/:id` | Original bytes as received |
| `GET` | `/dead-letters` | Rejected payloads with reason codes |
| `GET` | `/stats` | Counts by outcome |
| `GET` | `/healthz` | Liveness |

---

## Documentation

| Document | What's in it |
|---|---|
| [`docs/ADR.md`](docs/ADR.md) | Fourteen architecture decision records — context, what was chosen, what was rejected, what it costs |
| [`docs/dataflow.md`](docs/dataflow.md) | Diagrams: ingestion path and every place a payload can stop, what gets written, the read path, and startup validation |
| [`config/profiles/README.md`](config/profiles/README.md) | How conformance profiles are chosen and written |
| [`PLAN.md`](PLAN.md) | Working log |

The sections below summarise the decisions that matter most; the ADRs carry the
full reasoning and the alternatives that were rejected.

## Decisions and Tradeoffs

### 1. The response code answers "will a retry help?", not "was this valid?"

**Picked.** A three-way contract, because Woodbine's sender retries on any
non-2xx — the status code is control flow on their machine, not documentation.

| | Meaning to the sender |
|---|---|
| **2xx** | We hold it and processed it. Stop retrying. |
| **4xx** | We hold it, it is permanently unprocessable, and it is in the dead letter queue with a reason. Retrying identical bytes cannot help. |
| **5xx** | We hold it. Retry is the correct remedy. |

**Rejected.** *2xx plus a quarantine record* for unprocessable messages. It
avoids the retry loop entirely and is arguably the more literal reading of "will
a retry help".

**Why.** A 200 makes the defect invisible on the sender's side — their error
queue stays clean, their ops team never notices, and we permanently absorb a bug
only they can fix.

Truncation is reported as an *inference* (`likely_truncated`) alongside the rule
that was broken, never as a reason code — the rule is fact, the cause is a guess.
It earns its own column because a spike in truncation is a problem on the wire
affecting a run of messages, while a spike in field violations is their interface
engine mis-mapping one field across every message. Different diagnosis, different
person fixes it.

### 2. Duplicates are last-write-wins, non-destructively

**Picked.** Identity is **(MSH-3, MSH-4, MSH-10)** — sending application, sending
facility, control ID. The newest message wins; the previous row is marked
`superseded_at` rather than overwritten, enforced by a partial unique index on
that key `WHERE superseded_at IS NULL`.

**Rejected.** *Reject duplicates outright.* *Overwrite in place.* *Key on MSH-10
alone, or on facility plus control ID.*

**Why.** At MSH-10 alone, a benign network retry and a clinically amended report
are indistinguishable. Rejecting duplicates silently swallows a correction;
overwriting in place lets a truncated resend clobber a good report with no way
back. One extra row removes both. The key needs MSH-3 as well as MSH-4 because a
hospital routinely runs a RIS and a PACS with independent control-ID sequences —
without it, `RIS MSG00001` would silently supersede `PACS MSG00001`.

Requires: Daniel confirms whether an
amendment arrives with a new control ID or the same one re-sent.

### 3. Hand-rolled parser, with the rules as loaded configuration

**Picked.** An ER7 parser written directly, resolving all four HL7 nesting levels
and reading all five delimiters from MSH-1/MSH-2 rather than assuming `|^~\&`.
Every conformance rule and field position lives in `config/profiles/*.yaml`,
loaded at startup — the Go contains no HL7 field knowledge. Profiles are selected
on **MSH-9 alone**.

**Rejected.** *A third-party HL7 library.* *Rules as a Go table* (the first
version).

**Why.** Hand-rolled parser provide greater control over how to handle edge cases rather
than one inherited from a dependency. Rules moved out of Go
because there is no interface specification for any of the providers, so
every rule is inferred from samples and will be wrong; making it a file means
that discovery costs a YAML edit rather than a release, and can be done by
whoever is talking to the provider. Embedding would quietly defeat that.

Selection is on MSH-9 alone because MSH-3 and MSH-4 are populated by the
*sender*: letting them choose the rulebook lets a sender choose their own
validation. The consequence is one rulebook per message type shared by everyone,
so it must be safe for a provider nobody has looked at — `oru-r01.yaml`.
The message type control should also be related to business use cases.

**What that produces, on the supplied samples:**

| Sample | | Outcome |
|---|---|---|
| 01–03 valid ORU | 202 | parsed and stored |
| 04 duplicate control ID | 202 | superseded; v1 retained |
| 05 broken MSH | 422 | `missing_required_field` — MSH-9, MSH-10 |
| 06 two MSH segments | 422 | `multiple_msh_segments` |
| 07 truncated | 503 | `missing_required_field` + `likely_truncated`, `Retry-After` set |
| 08 ADT | 202 | `unsupported` — valid HL7, no rulebook for it |

Two of those are judgement calls rather than consequences of the rules. **Sample
06** could have been split and both messages ingested — they are individually
well-formed. Rejected whole instead: one POST is one message, and normalising a
sender's framing bug means nobody ever fixes it. Nothing is lost; the raw bytes
are retained and both are recoverable. **Sample 08** is deliberately not a dead
letter — it parsed fine, it just isn't ours, and putting working-as-intended
traffic in a queue that means "something needs fixing" trains whoever reads that
queue to ignore it.

---

*Full reasoning and the alternatives rejected for every decision are in
[`docs/ADR.md`](docs/ADR.md); the data flow is in
[`docs/dataflow.md`](docs/dataflow.md).*

---

## What I'd Do With More Time

**Get the two open answers from Daniel.** Does MSH-10 recycle, and does an
amended report arrive with a new control ID or the same one re-sent? The second
would probably change decision 2 — it is the difference between deduplication
being bookkeeping and being a mechanism that can swallow a corrected result.

**Rate limiting per sending facility.** The honest mitigation for the retry
exposure decision 1 accepts: a token bucket keyed on the sender, plus a circuit
breaker when one facility's error rate spikes. A status code can only remove the
*incentive* to retry.

**Hash-based suppression of known-bad payloads.** A payload already dead-lettered
short-circuits to a hash lookup instead of a parse and a write — which is also
what bounds the 503 path above, where each invited retry currently writes another
row. Needs cache invalidation on deploy, or a parser fix leaves newly-processable
messages rejected from cache.

**Reprocessing endpoint.** `POST /dead-letters/:id/reprocess`. Every payload is
retained precisely so a queue can be recovered after a parser fix — that is the
main reason for storing raw bytes, and it is the piece that isn't built.

**Value transforms in profiles.** Mappings store a field verbatim, so the first
provider with a different date format or sex-code convention puts
provider-specific logic back into Go. A declarative transform belongs in the
profile.

**Field-level encryption or masking, and the rest of PHI handling.** Encryption
at rest, masking of identifiers in operational views, and a retention and
deletion policy. None is specified yet, and all three become obligations the
moment real patient data flows rather than test messages.

---

## Notes for the Reviewer

**Layout.**

```
cmd/server/         wiring, config, graceful shutdown
internal/hl7/       parser + profile engine — decides what a payload IS
internal/ingest/    policy    — decides what we DO about it
internal/httpapi/   transport — decides how that's expressed over the wire
internal/store/     persistence
config/profiles/    the conformance rules themselves (see its README)
```

Those seams are the point. `internal/ingest` has no HTTP dependency, so its tests
run the real sample files through the real policy with no server, and an MLLP
listener would reuse it unchanged.

**Everything is retained.** Accepted, dead-lettered or unsupported, the raw bytes
go to `raw_messages` verbatim. They're stored as `BLOB`, never as a Go string,
and there's a test asserting byte-identical round-trip for all eight samples.
Without that, reprocessing after a parser fix is impossible and "what exactly did
they send us" is unanswerable.
