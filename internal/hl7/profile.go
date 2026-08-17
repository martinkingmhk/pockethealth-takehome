package hl7

// Conformance profiles: what a given sender's messages must contain, and where
// the fields we care about live.
//
// A profile is data, loaded from YAML at startup. Onboarding a provider, or
// supporting a new message type from an existing one, is a file — not a code
// change, a rebuild, or a deploy of new binaries. That matters because three
// more providers are queued behind Woodbine and every HL7 v2 feed is a dialect.
//
// The Go in this file only knows how to *apply* a profile. It contains no
// knowledge of which fields ORU^R01 requires or where a patient's name sits;
// all of that lives in config/profiles/.

import (
	"fmt"
	"strings"
)

// Ref addresses a value inside a message, through all four HL7 delimiter
// levels. Numbers are HL7's own 1-based numbering, so a profile reads the same
// way the provider's interface specification does.
//
// Only segment and field are usually needed. The other two exist because HL7
// fields nest, and a mapping that ignores that nesting silently stores
// "MR~PT002" or "DOE&SMITH":
//
//	repetition:   omit for the first repetition; -1 for the whole field
//	component:    omit for the whole repetition
//	subcomponent: omit for the first subcomponent; -1 for the whole component
type Ref struct {
	Segment      string `yaml:"segment"`
	Field        int    `yaml:"field"`
	Repetition   int    `yaml:"repetition"`
	Component    int    `yaml:"component"`
	Subcomponent int    `yaml:"subcomponent"`
}

func (r Ref) zero() bool { return r.Segment == "" || r.Field < 1 }

// FieldRef addresses a value within a segment whose identity is already
// fixed by its enclosing mapping — an order or observation field, which is
// always read from the OBR/OBX instance build() is currently positioned on.
// It has no Segment of its own: that field existed on Ref, was read out of
// the YAML, and then silently ignored at read time, because readRef has no
// way to go fetch a different segment than the one it was handed. Leaving it
// off the schema means there is nothing to silently ignore.
type FieldRef struct {
	Field        int `yaml:"field"`
	Repetition   int `yaml:"repetition"`
	Component    int `yaml:"component"`
	Subcomponent int `yaml:"subcomponent"`
}

func (r FieldRef) zero() bool { return r.Field < 1 }

func (r Ref) String() string {
	out := fmt.Sprintf("%s-%d", r.Segment, r.Field)
	if r.Repetition > 1 {
		out += fmt.Sprintf("[%d]", r.Repetition)
	}
	if r.Component > 0 {
		out += fmt.Sprintf(".%d", r.Component)
		if r.Subcomponent > 1 {
			out += fmt.Sprintf(".%d", r.Subcomponent)
		}
	}
	return out
}

// resolve reads this Ref out of a parsed message. Returns "" when the segment
// is absent or the field is empty; conformance is validated separately, so a
// missing value here is not an error.
func (r Ref) resolve(segs []Segment) string {
	if r.zero() {
		return ""
	}
	for _, s := range segs {
		if s.ID != r.Segment {
			continue
		}
		return s.Value(r.Field, r.Repetition, r.Component, r.Subcomponent)
	}
	return ""
}

// FieldSpec is one field a segment must carry. Name is what a human triaging
// the dead letter queue reads, so it should be the provider's own wording where
// that differs from the standard's.
//
// Value is optional and checked only when non-empty: most required fields just
// need to be present, and pinning a value is a stronger claim that should stay
// rare — a rulebook shared by every sender should not casually assert what a
// field equals for a sender nobody has looked at yet. Compared against the
// field's first repetition, whole-component text, matching the granularity
// `field` already addresses here.
type FieldSpec struct {
	Field int    `yaml:"field"`
	Name  string `yaml:"name"`
	Value string `yaml:"value"`
}

// SegmentRule is the cardinality and required-field set for one segment type.
// Max of 0 means unbounded.
type SegmentRule struct {
	ID       string      `yaml:"id"`
	Min      int         `yaml:"min"`
	Max      int         `yaml:"max"`
	Required []FieldSpec `yaml:"required_fields"`
}

// Match decides which messages a profile applies to. MSH-9 and nothing else.
//
// Selecting on the sending facility or application was the obvious alternative
// and it is deliberately not done, because MSH-3 and MSH-4 are fields the
// *sender* populates. Choosing which rulebook to judge a message by, based on
// what that message claims about itself, lets a sender pick their own
// validation — the same reason MSH-4 is not trustworthy as an identity.
//
// message_type accepts either form: "ORU" matches any trigger event, "ORU^R01"
// matches only that one. The more specific form wins when both are loaded, which
// lets a general profile cover a family while a specific one handles the trigger
// that needs different rules.
type Match struct {
	MessageType []string `yaml:"message_type"` // MSH-9
}

// MessageIdentity is what we read out of MSH about a message.
//
// Only Type and TriggerEvent (MSH-9) select a profile. SendingApplication and
// SendingFacility are carried because they are two thirds of the deduplication
// key — (MSH-3, MSH-4, MSH-10) — and because a dead letter has to name the
// sender it came from. Identifying a sender and trusting a sender are different
// things: these are good enough to file a message under, and not good enough to
// choose the rules it is judged by.
type MessageIdentity struct {
	SendingApplication string // MSH-3 — identity only, never profile selection
	SendingFacility    string // MSH-4 — identity only, never profile selection
	Type               string // MSH-9.1
	TriggerEvent       string // MSH-9.2
	Version            string // MSH-12.1
}

// ObservationMapping locates the repeating observation segment and its fields.
type ObservationMapping struct {
	Segment      string   `yaml:"segment"`
	SetID        FieldRef `yaml:"set_id"`
	ValueType    FieldRef `yaml:"value_type"`
	Code         FieldRef `yaml:"code"`
	CodeText     FieldRef `yaml:"code_text"`
	Value        FieldRef `yaml:"value"`
	ResultStatus FieldRef `yaml:"result_status"`
	AbnormalFlag FieldRef `yaml:"abnormal_flag"`
}

// OrderMapping locates the repeating order segment (ORDER_OBSERVATION in the
// standard's terms — an OBR and the OBX results reported against it) and its
// fields. Nested rather than a set of message-level Refs because a single
// ORU^R01 can carry more than one order, each with its own results; a
// mapping that could only name "the" OBR would have nowhere to put a second
// one but the first order's fields.
type OrderMapping struct {
	Segment             string             `yaml:"segment"`
	PlacerOrderNumber   FieldRef           `yaml:"placer_order_number"`
	FillerOrderNumber   FieldRef           `yaml:"filler_order_number"`
	ServiceCode         FieldRef           `yaml:"service_code"`
	ServiceText         FieldRef           `yaml:"service_text"`
	ObservationDateTime FieldRef           `yaml:"observation_datetime"`
	Observations        ObservationMapping `yaml:"observations"`
}

// Mapping says where each stored field comes from.
//
// Deliberately a fixed set of named targets rather than an open key/value map:
// these correspond to database columns, so an unknown key is a typo rather than
// an extension, and the loader should say so at startup instead of silently
// dropping a patient name.
type Mapping struct {
	ControlID            Ref `yaml:"control_id"`
	SendingApplication   Ref `yaml:"sending_application"`
	SendingFacility      Ref `yaml:"sending_facility"`
	ReceivingApplication Ref `yaml:"receiving_application"`
	ReceivingFacility    Ref `yaml:"receiving_facility"`
	MessageDateTime      Ref `yaml:"message_datetime"`
	ProcessingID         Ref `yaml:"processing_id"`
	Version              Ref `yaml:"version"`

	PatientIdentifier  Ref `yaml:"patient_identifier"`
	PatientIDAuthority Ref `yaml:"patient_id_authority"`
	PatientFamilyName  Ref `yaml:"patient_family_name"`
	PatientGivenName   Ref `yaml:"patient_given_name"`
	PatientMiddleName  Ref `yaml:"patient_middle_name"`
	PatientDOB         Ref `yaml:"patient_dob"`
	PatientSex         Ref `yaml:"patient_sex"`

	Order OrderMapping `yaml:"order"`
}

// Profile is one provider's conformance rules for one message type.
type Profile struct {
	Name        string        `yaml:"profile"`
	Description string        `yaml:"description"`
	Match       Match         `yaml:"match"`
	Segments    []SegmentRule `yaml:"segments"`
	Mapping     Mapping       `yaml:"mapping"`

	source string // file it was loaded from, for error messages
}

// Source reports the file this profile came from.
func (p *Profile) Source() string { return p.source }

// Validate checks the profile itself, at load time.
//
// A conformance profile that is quietly wrong is worse than one that is
// missing: the service starts, accepts messages, and writes rows with empty
// patient names. Every one of these failures is something a human typing YAML
// will do eventually.
func (p *Profile) Validate() error {
	if p.Name == "" {
		return fmt.Errorf("profile has no name")
	}
	// A profile with no message_type would match every message that reached it,
	// which is a rulebook nobody chose being applied to traffic nobody checked.
	if len(p.Match.MessageType) == 0 {
		return fmt.Errorf("profile %q declares no match.message_type (MSH-9); it would apply to every message", p.Name)
	}
	for _, mt := range p.Match.MessageType {
		if strings.TrimSpace(mt) == "" {
			return fmt.Errorf("profile %q has an empty entry in match.message_type", p.Name)
		}
	}
	if len(p.Segments) == 0 {
		return fmt.Errorf("profile %q declares no segments", p.Name)
	}

	declared := map[string]bool{}
	for _, s := range p.Segments {
		if s.ID == "" {
			return fmt.Errorf("profile %q has a segment with no id", p.Name)
		}
		if declared[s.ID] {
			return fmt.Errorf("profile %q declares segment %s twice", p.Name, s.ID)
		}
		declared[s.ID] = true
		if s.Max > 0 && s.Min > s.Max {
			return fmt.Errorf("profile %q: segment %s has min %d above max %d",
				p.Name, s.ID, s.Min, s.Max)
		}
		for _, f := range s.Required {
			if f.Field < 1 {
				return fmt.Errorf("profile %q: segment %s has a required field with no number",
					p.Name, s.ID)
			}
			if f.Name == "" {
				return fmt.Errorf("profile %q: %s-%d has no name; dead letters would be unreadable",
					p.Name, s.ID, f.Field)
			}
		}
	}

	// Every mapping must point at a segment the profile actually declares,
	// otherwise it silently resolves to "" for every message forever.
	for label, ref := range p.Mapping.refs() {
		if ref.zero() {
			continue
		}
		if !declared[ref.Segment] {
			return fmt.Errorf("profile %q: mapping %s points at segment %s, which the profile does not declare",
				p.Name, label, ref.Segment)
		}
	}

	// (MSH-3, MSH-4, MSH-10) is the deduplication key. A profile that fails to
	// map any part of it produces records that cannot be traced, and — worse —
	// silently narrows the key, so two senders' messages start superseding each
	// other. Mandatory, checked at load.
	// A slice, not a map: which of several missing mappings gets reported should
	// not depend on Go's map iteration order, or the same broken profile
	// produces a different error on every run.
	for _, req := range []struct {
		label string
		ref   Ref
	}{
		{"sending_application", p.Mapping.SendingApplication},
		{"sending_facility", p.Mapping.SendingFacility},
		{"control_id", p.Mapping.ControlID},
	} {
		if req.ref.zero() {
			return fmt.Errorf("profile %q: mapping %s is required; it is part of the (MSH-3, MSH-4, MSH-10) identity key",
				p.Name, req.label)
		}
	}

	if order := p.Mapping.Order; order.Segment != "" {
		if !declared[order.Segment] {
			return fmt.Errorf("profile %q: order fields use segment %s, which the profile does not declare",
				p.Name, order.Segment)
		}
		if obs := order.Observations; obs.Segment != "" {
			if !declared[obs.Segment] {
				return fmt.Errorf("profile %q: observations use segment %s, which the profile does not declare",
					p.Name, obs.Segment)
			}
			if obs.Value.zero() {
				return fmt.Errorf("profile %q: observations declare no value field", p.Name)
			}
		}
	} else if p.Mapping.Order.Observations.Segment != "" {
		// Observations nested under an order with no segment of its own would
		// resolve against nothing — every OBX would go unclaimed.
		return fmt.Errorf("profile %q: observations are mapped but mapping.order has no segment", p.Name)
	}
	return nil
}

// refs enumerates the scalar mappings for validation and diagnostics.
func (m Mapping) refs() map[string]Ref {
	return map[string]Ref{
		"control_id":            m.ControlID,
		"sending_application":   m.SendingApplication,
		"sending_facility":      m.SendingFacility,
		"receiving_application": m.ReceivingApplication,
		"receiving_facility":    m.ReceivingFacility,
		"message_datetime":      m.MessageDateTime,
		"processing_id":         m.ProcessingID,
		"version":               m.Version,
		"patient_identifier":    m.PatientIdentifier,
		"patient_id_authority":  m.PatientIDAuthority,
		"patient_family_name":   m.PatientFamilyName,
		"patient_given_name":    m.PatientGivenName,
		"patient_middle_name":   m.PatientMiddleName,
		"patient_dob":           m.PatientDOB,
		"patient_sex":           m.PatientSex,
	}
}

// identityViolations reports which parts of the (MSH-3, MSH-4, MSH-10)
// deduplication key resolved empty on this message. Profile.Validate already
// guarantees these three mappings are declared; this is the runtime half of
// that guarantee, checked per message because a declared mapping can still
// point at a field a given sender left blank.
//
// A slice, not a map, for the same reason as the required-mapping check in
// Validate: which of several empty fields gets reported first should not
// depend on Go's map iteration order.
func identityViolations(p *Profile, msg *Message) []Violation {
	var violations []Violation
	for _, f := range []struct {
		label string
		ref   Ref
		value string
	}{
		{"sending_application", p.Mapping.SendingApplication, msg.SendingApplication},
		{"sending_facility", p.Mapping.SendingFacility, msg.SendingFacility},
		{"control_id", p.Mapping.ControlID, msg.ControlID},
	} {
		if f.value != "" {
			continue
		}
		violations = append(violations, Violation{
			Kind:      ViolationEmptyIdentity,
			Segment:   f.ref.Segment,
			Field:     f.ref.Field,
			FieldName: f.label,
		})
	}
	return violations
}

// matches reports whether this profile applies to a message, and how specific
// the match is. An empty constraint means "any" and contributes no specificity,
// so a provider-specific profile always beats the shared fallback.
// matches reports whether this profile applies, and how specific the match is.
// Specificity has exactly one axis now: "ORU^R01" is a stronger claim than "ORU".
func (p *Profile) matches(id MessageIdentity) (bool, int) {
	score := matchMessageType(p.Match.MessageType, id)
	return score > 0, score
}

// matchMessageType scores MSH-9. "ORU^R01" is a stronger claim than "ORU", so
// a profile written for one trigger event beats one covering the family.
// Returns 0 when nothing matches.
func matchMessageType(patterns []string, id MessageIdentity) int {
	best := 0
	for _, raw := range patterns {
		want := strings.TrimSpace(raw)
		if i := strings.IndexByte(want, '^'); i >= 0 {
			if strings.EqualFold(want[:i], id.Type) &&
				strings.EqualFold(want[i+1:], id.TriggerEvent) && best < 2 {
				best = 2
			}
			continue
		}
		if strings.EqualFold(want, id.Type) && best < 1 {
			best = 1
		}
	}
	return best
}

// MessageTypes reports the MSH-9 patterns this profile covers, for startup
// logging and diagnostics.
func (p *Profile) MessageTypes() []string { return p.Match.MessageType }

// validate applies the profile's segment rules to a parsed message and returns
// every rule broken, not just the first. A dead letter naming one problem
// invites a fix-and-resend cycle per problem; naming all of them lets the sender
// fix the message once.
func (p *Profile) validate(segs []Segment) []Violation {
	var violations []Violation

	counts := map[string]int{}
	for _, s := range segs {
		counts[s.ID]++
	}

	for _, rule := range p.Segments {
		n := counts[rule.ID]
		if n < rule.Min {
			violations = append(violations, Violation{
				Kind: ViolationMissingSegment, Segment: rule.ID,
			})
		}
		if rule.Max > 0 && n > rule.Max {
			violations = append(violations, Violation{
				Kind: ViolationSegmentCount, Segment: rule.ID, Occurrence: n,
			})
		}
	}

	rules := map[string]SegmentRule{}
	for _, r := range p.Segments {
		rules[r.ID] = r
	}

	seen := map[string]int{}
	for _, s := range segs {
		seen[s.ID]++
		rule, ok := rules[s.ID]
		if !ok {
			// A segment the profile does not model. Carried along, not policed —
			// without this the first NTE or Z-segment a provider sends would
			// dead-letter an otherwise good report.
			continue
		}
		for _, f := range rule.Required {
			if !s.Present(f.Field) {
				violations = append(violations, Violation{
					Kind:       ViolationMissingField,
					Segment:    s.ID,
					Occurrence: seen[s.ID],
					Field:      f.Field,
					FieldName:  f.Name,
				})
				continue
			}
			if f.Value == "" {
				continue
			}
			if actual := s.Text(f.Field); actual != f.Value {
				violations = append(violations, Violation{
					Kind:       ViolationWrongValue,
					Segment:    s.ID,
					Occurrence: seen[s.ID],
					Field:      f.Field,
					FieldName:  f.Name,
					Expected:   f.Value,
					Actual:     actual,
				})
			}
		}
	}
	return violations
}

// lastSegmentID reports the segment the structure expects last, so a wholly
// absent trailing segment can be read as truncation.
func (p *Profile) lastSegmentID() string {
	if len(p.Segments) == 0 {
		return ""
	}
	return p.Segments[len(p.Segments)-1].ID
}

// build extracts the mapped fields. Only called on a message that has already
// satisfied the profile, so it does no checking of its own.
func (p *Profile) build(segs []Segment) *Message {
	m := &Message{
		ControlID:            p.Mapping.ControlID.resolve(segs),
		SendingApplication:   p.Mapping.SendingApplication.resolve(segs),
		SendingFacility:      p.Mapping.SendingFacility.resolve(segs),
		ReceivingApplication: p.Mapping.ReceivingApplication.resolve(segs),
		ReceivingFacility:    p.Mapping.ReceivingFacility.resolve(segs),
		MessageDateTime:      p.Mapping.MessageDateTime.resolve(segs),
		ProcessingID:         p.Mapping.ProcessingID.resolve(segs),
		Version:              p.Mapping.Version.resolve(segs),

		PatientIdentifier:  p.Mapping.PatientIdentifier.resolve(segs),
		PatientIDAuthority: p.Mapping.PatientIDAuthority.resolve(segs),
		PatientFamilyName:  p.Mapping.PatientFamilyName.resolve(segs),
		PatientGivenName:   p.Mapping.PatientGivenName.resolve(segs),
		PatientMiddleName:  p.Mapping.PatientMiddleName.resolve(segs),
		PatientDOB:         p.Mapping.PatientDOB.resolve(segs),
		PatientSex:         p.Mapping.PatientSex.resolve(segs),

		ProfileName: p.Name,
	}

	// Type and trigger come from MSH-9 of the message itself, never from the
	// profile that matched it. A profile listing "ORU" accepts any trigger, and
	// recording an ORU^R30 as an R01 because that is what the pattern said
	// would be storing the rulebook's opinion instead of the sender's fact.
	for _, s := range segs {
		if s.ID == "MSH" {
			m.MessageType = s.Component(9, 1)
			m.TriggerEvent = s.Component(9, 2)
			break
		}
	}

	order := p.Mapping.Order
	if order.Segment == "" {
		return m
	}

	// Every OBX belongs to whichever OBR most recently preceded it — the
	// nesting real ORU^R01 expresses structurally (ORDER_OBSERVATION) and this
	// hand-rolled parser expresses positionally, since it tracks segments as a
	// flat list rather than groups.
	obs := order.Observations
	for _, s := range segs {
		switch {
		case s.ID == order.Segment:
			m.Orders = append(m.Orders, Order{
				PlacerOrderNumber:   readRef(s, order.PlacerOrderNumber),
				FillerOrderNumber:   readRef(s, order.FillerOrderNumber),
				ServiceCode:         readRef(s, order.ServiceCode),
				ServiceText:         readRef(s, order.ServiceText),
				ObservationDateTime: readRef(s, order.ObservationDateTime),
			})

		case obs.Segment != "" && s.ID == obs.Segment:
			if len(m.Orders) == 0 {
				// An OBX with no OBR yet: malformed positionally, but a
				// wholly-missing OBR would already have been dead-lettered by
				// the profile's segment cardinality check before build() ever
				// runs, so this only happens when OBR is present but placed
				// after its OBX. Starts an implicit order rather than
				// silently dropping the result.
				m.Orders = append(m.Orders, Order{})
			}
			cur := &m.Orders[len(m.Orders)-1]
			cur.Observations = append(cur.Observations, Observation{
				SetID:         atoi(readRef(s, obs.SetID)),
				ValueType:     readRef(s, obs.ValueType),
				Code:          readRef(s, obs.Code),
				CodeText:      readRef(s, obs.CodeText),
				Value:         readRef(s, obs.Value),
				ResultStatus:  readRef(s, obs.ResultStatus),
				AbnormalFlags: readRef(s, obs.AbnormalFlag),
			})
		}
	}
	return m
}

// readRef reads a FieldRef from a specific segment instance, which is what
// repeating segments need — Ref.resolve finds the first match, and there are
// many OBX segments.
func readRef(s Segment, r FieldRef) string {
	if r.Field < 1 {
		return ""
	}
	return s.Value(r.Field, r.Repetition, r.Component, r.Subcomponent)
}

func atoi(s string) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return n
		}
		n = n*10 + int(c-'0')
	}
	return n
}
