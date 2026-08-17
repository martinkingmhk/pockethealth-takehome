# Data flow

How a payload moves through the service, where it can stop, and what is written
at each stop.

Three things are true at every branch below and are worth holding onto:

1. **Nothing is discarded.** Every payload reaches `raw_messages` verbatim before
   any verdict, whatever that verdict turns out to be.
2. **The response tells the sender whether a retry can help**, not whether we
   liked the message — including the one rejection worth resending, where the
   damage looks like an interrupted write rather than a mis-mapped field. See
   [ADR-0002](ADR.md#0002-status-codes-answer-will-a-retry-help) and
   [ADR-0009](ADR.md#0009-truncation-is-an-inference-not-a-reason).
3. **No PHI is written to logs or to the audit trail.** Both carry identifiers
   only — an id, a hash, a control ID, a reason code.

---

## Ingestion

```mermaid
flowchart TD
    Sender(["Sending facility — RIS / PACS interface engine"])
    Sender -->|"POST /messages"| Limit

    subgraph HTTP["internal/httpapi"]
        Limit{"within 1 MiB?"}
        Read{"whole body received?"}
        Empty{"non-empty?"}
    end

    Limit -->|no| R413["413 payload exceeds limit"]
    Limit -->|yes| Read
    Read -->|"no — cut off in transit"| R500A["500 incomplete message — retry is correct"]
    Read -->|yes| Empty
    Empty -->|no| R400["400 empty payload"]
    Empty -->|yes| Hash

    subgraph POLICY["internal/ingest"]
        Hash["hash payload, build raw record"]
    end

    Hash --> Parse

    subgraph PARSE["internal/hl7"]
        Parse{"structural parse"}
        Multi{"exactly one MSH?"}
        Routing{"MSH-1, 2, 9, 10 present?"}
        Lookup{"a profile claims this MSH-9?"}
        Conform{"satisfies the profile?"}
        Build["map fields via profile"]
    end

    Parse -->|"not HL7"| Reject
    Parse -->|ok| Multi
    Multi -->|"2 messages in 1 payload"| Reject
    Multi -->|yes| Routing
    Routing -->|"cannot select a rulebook"| Reject
    Routing -->|yes| Lookup
    Lookup -->|"valid HL7, not ours"| Unsup
    Lookup -->|yes| Conform
    Conform -->|"violations"| Reject
    Conform -->|yes| Build
    Build --> Accept

    subgraph STORE["internal/store — one transaction each"]
        Accept["SaveAccepted + supersede prior"]
        Unsup["SaveUnsupported"]
        Reject["SaveDeadLetter + reason"]
    end

    Accept --> R202A["202 accepted / superseded"]
    Unsup --> R202B["202 unsupported_message_type"]
    Reject -->|"likely truncated"| R503["503 dead_lettered + Retry-After<br/>held; resend may work"]
    Reject -->|otherwise| R422["422 dead_lettered — held; retry cannot help"]
    Accept & Unsup & Reject -->|"store error"| R500B["500 could not store — NOT held; please retry"]

    classDef ok fill:#1f6f43,stroke:#16532f,color:#fff
    classDef warn fill:#8a6d1f,stroke:#665014,color:#fff
    classDef bad fill:#8a2f2f,stroke:#661f1f,color:#fff
    class R202A,R202B ok
    class R422,R400,R413 warn
    class R503 bad
    class R500A,R500B bad

    style HTTP fill:#f7f7f5,stroke:#d8d8d3
    style POLICY fill:#f7f7f5,stroke:#d8d8d3
    style PARSE fill:#f7f7f5,stroke:#d8d8d3
    style STORE fill:#f7f7f5,stroke:#d8d8d3
```

### Why the branch order is what it is

- **Multi-MSH before conformance.** "There are two messages here" explains every
  downstream oddity. Reporting the second message's fields as violations of the
  first would be actively misleading.
- **Routing fields before profile lookup.** Without MSH-9 and MSH-10 no rulebook
  can be chosen, and validating against a profile picked by guesswork would
  report violations of rules the sender never agreed to. The dead letter says so
  explicitly.
- **Profile lookup before conformance.** An ADT should be reported as an
  unsupported type, not as an ORU with a pile of missing segments.

---

## What gets written

```mermaid
flowchart LR
    P["payload"] --> RAW

    RAW[("raw_messages<br/><br/>verbatim BLOB, sha256,<br/>outcome, remote_addr")]

    RAW -->|accepted| MSG[("messages<br/><br/>MSH + PID fields,<br/>version, superseded_at")]
    MSG --> ORD[("orders<br/><br/>one row per OBR,<br/>report_text, result_status")]
    ORD --> OBS[("observations<br/><br/>one row per OBX")]
    RAW -->|dead-lettered| DL[("dead_letters<br/><br/>reason_code, reason_detail,<br/>likely_truncated, sender")]
    RAW -->|unsupported| NONE(["no further row —<br/>counted in /stats"])

    RAW -.->|every ingest| AUD[("audit_log<br/><br/>identifiers only,<br/>never PHI")]
    MSG -.-> AUD
    DL -.-> AUD

    classDef store fill:#1e3a5f,stroke:#14293f,color:#fff
    class RAW,MSG,ORD,OBS,DL,AUD store
```

`messages` is versioned rather than overwritten. A partial unique index on
`(sending_application, sending_facility, message_control_id) WHERE superseded_at
IS NULL` enforces one current row per sender per control ID while history
accumulates — see [ADR-0004](ADR.md#0004-identity-is-msh-3-msh-4-msh-10) and
[ADR-0005](ADR.md#0005-last-write-wins-non-destructively).

One message can report several orders, so `orders` sits between the message and
its results: one row per OBR, and every OBX attached to whichever OBR most
recently preceded it. That is the standard's `ORDER_OBSERVATION` nesting
expressed positionally rather than structurally — see
[ADR-0014](ADR.md#0013-model-the-order-group-positionally). A second *patient* in
one message is rejected rather than flattened, because attributing their results
to the first patient's demographics would be worse than a dead letter —
[ADR-0015](ADR.md#0014-reject-multi-patient-messages).

---

## Reading it back

```mermaid
flowchart LR
    C["operator / demo"]

    C --> M1["GET /messages<br/>current reports"]
    C --> M2["GET /messages/:id<br/>orders + observations"]
    C --> M3["GET /raw/:id<br/>original bytes"]
    C --> M4["GET /dead-letters<br/>what was rejected, and why"]
    C --> M5["GET /stats<br/>counts by outcome"]

    M1 --> AUD[("audit_log")]
    M2 --> AUD
    M3 --> AUD
    M4 --> AUD
    M5 -.->|"no PHI read,<br/>not audited"| X([" "])

    classDef inv fill:none,stroke:none,color:none
    class X inv
```

Reading a stored report is access to PHI, so `/messages`, `/messages/:id`,
`/raw/:id` and `/dead-letters` each write an audit row. `/stats` returns counts
only and is not audited.

**These endpoints have no authentication.** They exist to make the demo
inspectable and would need protecting before this ran anywhere real — see Known
Gaps in the README.

---

## Startup

```mermaid
flowchart LR
    ENV[".env then real env vars<br/>PORT, DB_PATH, PROFILE_DIR,<br/>MAX_BODY_BYTES, LOG_LEVEL"] --> LOAD

    LOAD{"load every<br/>*.yaml"} -->|"none found"| FAIL
    LOAD --> VAL{"each profile valid?<br/>unknown keys, undeclared segments,<br/>identity mappings, cardinality"}
    VAL -->|no| FAIL
    VAL --> DUP{"MSH-9 pattern<br/>claimed once?"}
    DUP -->|no| FAIL
    DUP --> DB["open SQLite<br/>WAL, busy_timeout, foreign keys"]
    DB --> MIG{"apply embedded<br/>migrations"}
    MIG -->|error| FAIL
    MIG --> OK["listen on :8080"]

    FAIL["refuse to start<br/><i>a receiver with no valid rulebook,<br/>or a schema it cannot reach,<br/>would fail every message</i>"]

    classDef bad fill:#8a2f2f,stroke:#661f1f,color:#fff
    classDef ok fill:#1f6f43,stroke:#16532f,color:#fff
    class FAIL bad
    class OK ok
```

Profiles are validated *before* the database is opened, so a bad rulebook fails
without touching the schema. Failing at startup rather than at first message is
deliberate: a profile that is quietly wrong would let the service come up, accept
traffic, and write rows with empty patient names —
[ADR-0007](ADR.md#0007-conformance-rules-are-loaded-configuration).
