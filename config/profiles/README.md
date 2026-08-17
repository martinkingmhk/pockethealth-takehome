# Conformance profiles

Every rule this receiver enforces lives in this directory. There are no
hardcoded field requirements or field positions in the Go code.

Onboarding a provider, or supporting a new message type from a provider we
already have, is a file in here plus a restart. No code change, no rebuild, no
new binary.

## Files

| File | Purpose |
|---|---|
| `oru-r01.yaml` | Radiology and lab results, all senders |
| `TEMPLATE.yaml.example` | Starting point for a new message type (not loaded) |

Only `*.yaml` and `*.yml` are loaded, so `.example` files sit here harmlessly.

## Adding a message type

```bash
cp TEMPLATE.yaml.example adt-a01.yaml
$EDITOR adt-a01.yaml
go test ./internal/hl7/          # every profile here is loaded and validated
docker compose restart hl7-server
```

## Onboarding a provider

Usually nothing to do. A profile is per **message type**, not per provider, so a
new provider sending ORU^R01 is already covered by `oru-r01.yaml`. You only add
a file when they send a message type nothing here handles yet.

That is a deliberate constraint, not a missing feature — see below.

## How a profile is chosen

**MSH-9, and nothing else.**

`match.message_type` accepts either form. `ORU^R01` matches that trigger event
only; a bare `ORU` matches any ORU trigger. When both are loaded the specific one
wins, which lets a family profile cover the long tail while a specific one
handles the trigger that needs different rules. That is the only axis of
specificity there is. Exactly one profile may claim a given pattern; the loader
rejects a second rather than settling it by alphabetical tie-break.

`message_type` is mandatory. A profile without it would apply to every message
that reached it — a rulebook nobody chose, applied to traffic nobody checked.

If no profile matches, the message is stored and reported as
`unsupported_message_type`. It is not a dead letter: nothing is broken, we just
have no rulebook for it yet. Adding one is a file.

## Pinning a required field to a value

`required_fields` entries normally just check presence. Adding `value` also
rejects a message where the field is present but doesn't match exactly:

```yaml
required_fields:
  - { field: 12, name: version ID, value: "2.5" }
```

Compared against the field's first repetition, whole-component text — the same
granularity `field` already addresses in this list, so no component/subcomponent
selector is available here.

## Order groups

A message can carry results for more than one order (ORDER_OBSERVATION in the
standard's terms) — a patient with both a chest X-ray and a CT reported in the
same transmission is two orders, not one. `mapping.order` names the repeating
OBR and nests the OBX mapping underneath it, rather than both living flat at
the top level:

```yaml
mapping:
  order:
    segment: OBR
    service_code: { field: 4, component: 1 }
    observations:
      segment: OBX
      value: { field: 5, repetition: -1 }
      result_status: { field: 11 }
```

Every OBX belongs to whichever OBR most recently preceded it. An OBX before
any OBR starts an implicit order rather than being silently dropped, since
segment cardinality alone (`OBR: min: 1`) doesn't catch an OBR that's present
but out of position.

`order` is optional, the way `observations` used to be: a profile with no
orders (an ADT, say) simply omits it. But `order.observations` without
`order.segment` is rejected at load — nesting OBX under an order with nothing
to resolve it against would mean every OBX goes unclaimed.

## Addressing values

A mapping addresses a value through all four HL7 delimiter levels, each read
from MSH-1 and MSH-2 rather than assumed:

```yaml
patient_family_name: { segment: PID, field: 5, component: 1 }
#                                              ^ first subcomponent by default
second_patient_id:   { segment: PID, field: 3, repetition: 2, component: 1 }
assigning_authority: { segment: PID, field: 3, component: 4, subcomponent: -1 }
```

| Selector | Omitted | `-1` |
|---|---|---|
| `repetition` | first repetition | the whole field, repeat separators intact |
| `component` | the whole repetition | — |
| `subcomponent` | first subcomponent | the whole component, `&` intact |

Defaulting to the first subcomponent follows the standard's own equivalence — a
component with no subcomponents *is* its first subcomponent — and picks the safe
side of the only choice that matters: a family name stored as `DOE&SMITH`
because nobody remembered to ask for subcomponent 1 is a silent data defect,
while `-1` is an explicit request for the composite.

## What a profile cannot do yet

- **Transform values.** Mappings point at a field; they don't reformat dates,
  normalise sex codes, or map local codes to standard ones. A provider sending
  `M`/`F`/`U` and one sending `1`/`2`/`0` both land in `patient_sex` verbatim.
- **Express repeating patients.** `order` groups ORDER_OBSERVATION (multiple
  orders per patient), but the standard also allows repeating PATIENT_RESULT
  (multiple patients in one message). That's rarer for a single-facility
  radiology feed, and the parser has no notion of which OBR belongs to which
  PID — rather than risk silently attributing a second patient's results to
  the first patient's demographics, `oru-r01.yaml` caps PID at one occurrence
  (`max: 1`) and rejects a second one outright, dead-lettered as
  `too_many_segments`.
- **Set per-provider policy.** Rate limits, duplicate handling, and response
  codes are still global. Per-provider rate limiting is the obvious next thing
  to move in here.

## Validation

Profiles are checked at startup and the service refuses to start on a bad one.
A profile that is quietly wrong is worse than one that is missing: the service
would come up, accept messages, and write rows with empty patient names.

Checked: unknown keys (so `patient_famliy_name` is an error, not a silent
no-op), a missing or empty `match.message_type`, duplicate profile names,
duplicate segment declarations, `min` above `max`, required fields with no
number or no name, mappings pointing at segments the profile never declares, and
the presence of all three identity mappings — `sending_application`,
`sending_facility` and `control_id`. Those three are MSH-3, MSH-4 and MSH-10:
the deduplication key. Omitting one doesn't just lose traceability, it silently
*narrows* the key, so two senders' messages begin superseding each other.
