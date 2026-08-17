// Package hl7 parses the subset of HL7 v2 ER7 needed for radiology ORU^R01
// messages.
//
// Why hand-rolled rather than a library: the entire subject of this exercise is
// how malformed input degrades, and that behaviour needs to be a decision I made
// rather than one inherited from a dependency. The Go HL7 ecosystem is also thin
// and unevenly maintained, and this code handles PHI.
//
// Conformance rules are not in this package at all. They are loaded at startup
// from config/profiles as YAML, one profile per message type. This
// file knows how to turn bytes into segments and fields; profile.go knows how to
// apply a rulebook to them. Supporting a new provider, or a new message type
// from an existing provider, is a file — not a code change.
package hl7

import (
	"bytes"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Reason is the bucket a rejection falls into. Persisted on dead letters, so
// these are part of the operational contract — someone triaging a feed reads
// them, and someone else may alert on them.
type Reason string

const (
	ReasonEmptyPayload   Reason = "empty_payload"
	ReasonInvalidUTF8    Reason = "invalid_utf8"
	ReasonNoMSHSegment   Reason = "no_msh_segment"
	ReasonMultipleMSH    Reason = "multiple_msh_segments"
	ReasonMissingField   Reason = "missing_required_field"
	ReasonMissingSegment Reason = "missing_required_segment"
	ReasonSegmentCount   Reason = "too_many_segments"
	ReasonEmptyIdentity  Reason = "empty_identity_field"
)

// RejectError means the payload cannot become a message, and re-sending the
// same bytes will not change that.
//
// One type covers both structural failures (not HL7 at all, two messages in one
// payload) and conformance failures (required field or segment absent). The
// difference is whether Violations is populated.
type RejectError struct {
	Reason     Reason
	Summary    string // set for structural failures, which have no per-field detail
	Violations []Violation

	// LikelyTruncated is an *inference* about cause, never a Reason. See
	// inferTruncated: truncation is a transmission defect and a malformed
	// message is a mapping defect, and those are triaged by different people.
	LikelyTruncated bool

	// Profile is the conformance profile whose rules were applied, when one
	// could be selected. Whoever reads the dead letter needs to know which
	// rulebook produced the verdict — "MSH-12 is missing" is only actionable
	// once you know which provider profile demanded MSH-12.
	Profile string

	// Note carries context about the check itself rather than the message.
	Note string
}

func (e *RejectError) Error() string { return string(e.Reason) + ": " + e.Detail() }

// Detail is the human-readable account stored on the dead letter.
func (e *RejectError) Detail() string {
	base := e.Summary
	if len(e.Violations) > 0 {
		base = summarise(e.Violations, e.LikelyTruncated)
	}
	if e.Profile != "" {
		base += " [profile: " + e.Profile + "]"
	}
	if e.Note != "" {
		base += " (" + e.Note + ")"
	}
	return base
}

// UnsupportedTypeError means the payload is valid HL7 that we chose not to
// handle. Distinct from RejectError on purpose: "we could not understand this"
// and "we understood it fine and it isn't ours" lead to different conversations
// with the sending facility. The second usually means their outbound filter is
// misconfigured.
type UnsupportedTypeError struct {
	MessageType  string
	TriggerEvent string
	ControlID    string
	Facility     string
}

func (e *UnsupportedTypeError) Error() string {
	return "unsupported message type: " + e.MessageType + "^" + e.TriggerEvent
}

// Encoding holds the delimiters declared in MSH-1 and MSH-2. We read them from
// the message rather than assuming |^~\& — senders are permitted to choose, and
// a sender that does is exactly the sender who breaks a hardcoded parser.
type Encoding struct {
	Field        byte
	Component    byte
	Repetition   byte
	Escape       byte
	Subcomponent byte
}

// Message is the PATIENT_RESULT-level view of an ORU^R01 that we persist: the
// header and patient identity, shared by every order the message carries.
type Message struct {
	ControlID            string
	SendingApplication   string
	SendingFacility      string
	ReceivingApplication string
	ReceivingFacility    string
	MessageDateTime      string
	MessageType          string
	TriggerEvent         string
	ProcessingID         string
	Version              string

	PatientIdentifier  string
	PatientIDAuthority string
	PatientFamilyName  string
	PatientGivenName   string
	PatientMiddleName  string
	PatientDOB         string
	PatientSex         string

	// Orders is one entry per ORDER_OBSERVATION group — one OBR and the OBX
	// results reported against it. Real ORU^R01 allows more than one per
	// message; a profile with no order mapping produces none.
	Orders []Order

	// ProfileName records which conformance profile produced this message, so a
	// stored report can be traced back to the rules that accepted it.
	ProfileName string
}

// Order is one ORDER_OBSERVATION group: an OBR and the OBX results reported
// against it. Kept distinct from Message because a single ORU^R01 can carry
// more than one — a patient with both a chest X-ray and a CT reported in the
// same transmission is two Orders, not one report with mismatched fields.
type Order struct {
	PlacerOrderNumber   string
	FillerOrderNumber   string
	ServiceCode         string
	ServiceText         string
	ObservationDateTime string

	Observations []Observation
}

// Observation is one OBX segment.
type Observation struct {
	SetID           int
	ValueType       string
	Code            string
	CodeText        string
	Value           string
	ResultStatus    string
	AbnormalFlags   string
	ObservationTime string
}

// ReportText joins this order's OBX values into its narrative, in the order sent.
func (o *Order) ReportText() string {
	parts := make([]string, 0, len(o.Observations))
	for _, obs := range o.Observations {
		if obs.Value != "" {
			parts = append(parts, obs.Value)
		}
	}
	return strings.Join(parts, "\n")
}

// ResultStatus reports the status of this order's final observation, which is
// what a downstream reader treats as the status of the order's report as a
// whole.
func (o *Order) ResultStatus() string {
	if len(o.Observations) == 0 {
		return ""
	}
	return o.Observations[len(o.Observations)-1].ResultStatus
}

// Segment is one parsed line.
type Segment struct {
	ID     string
	fields []string
	isMSH  bool
	enc    Encoding
}

// Field returns the HL7-numbered field, 1-based.
//
// MSH is off by one for the reason every HL7 parser is off by one: MSH-1 *is*
// the field separator, so the character that would delimit it is the value
// itself. Splitting "MSH|^~\&|A" yields ["MSH", "^~\&", "A"], where index 1
// holds MSH-2. Everywhere else field n sits at index n.
func (s Segment) Field(n int) string {
	if n < 1 {
		return ""
	}
	if s.isMSH {
		if n == 1 {
			return string(s.enc.Field)
		}
		n--
	}
	if n >= len(s.fields) {
		return ""
	}
	return s.fields[n]
}

// Present reports whether a field exists and is non-empty.
func (s Segment) Present(n int) bool { return s.Field(n) != "" }

// maxFieldNum is the highest HL7 field number this segment carries a slot for.
// Used to tell "cut short" from "left a hole in the middle".
func (s Segment) maxFieldNum() int {
	if s.isMSH {
		return len(s.fields)
	}
	return len(s.fields) - 1
}

// Value resolves one addressable piece of a field, applying all four
// delimiters, and returns it with escape sequences decoded.
//
// HL7 nests four levels deep — field, repetition, component, subcomponent — and
// each has its own delimiter declared in MSH-1 and MSH-2. Splitting on only two
// of them is the quiet way to corrupt data: a component split that ignores the
// repetition separator returns "MR~PT002" for a patient's identifier type, which
// is not wrong-looking enough for anyone to notice.
//
// Selectors are HL7's own 1-based numbering:
//
//	repetition   0 or unset → the first repetition; -1 → the whole field
//	component    0 or unset → the whole repetition
//	subcomponent 0 or unset → the first subcomponent; -1 → the whole component
//
// Defaulting to the first subcomponent rather than the raw component follows the
// standard's own equivalence: a component with no subcomponents is the same as
// its first subcomponent. It also picks the safe side of the only choice that
// matters here — a family name of "DOE&SMITH" stored because nobody remembered
// to ask for subcomponent 1 is a silent data defect, while -1 is an explicit
// request for the composite.
func (s Segment) Value(n, repetition, component, subcomponent int) string {
	v := s.Field(n)
	if v == "" {
		return ""
	}

	if repetition >= 0 {
		v = nth(v, s.enc.Repetition, max1(repetition))
	}
	if component > 0 {
		v = nth(v, s.enc.Component, component)
		if subcomponent >= 0 {
			v = nth(v, s.enc.Subcomponent, max1(subcomponent))
		}
	}
	return unescape(v, s.enc)
}

// Component returns component c of the first repetition of field n, resolved to
// its first subcomponent. See Value for why that default.
func (s Segment) Component(n, c int) string { return s.Value(n, 0, c, 0) }

// Text returns the first repetition of field n with escape sequences resolved.
func (s Segment) Text(n int) string { return s.Value(n, 0, 0, 0) }

// Raw returns field n exactly as it appears, delimiters and all, with only
// escape sequences decoded. Used where the composite itself is the value.
func (s Segment) Raw(n int) string { return unescape(s.Field(n), s.enc) }

// nth splits on a delimiter and returns the i-th part, 1-based. An index past
// the end yields "" rather than an error: absence is validated by conformance
// rules, not here.
func nth(v string, delim byte, i int) string {
	parts := strings.Split(v, string(delim))
	if i > len(parts) {
		return ""
	}
	return parts[i-1]
}

func max1(n int) int {
	if n < 1 {
		return 1
	}
	return n
}

// segmentsOf performs the structural parse: everything that must succeed before
// any conformance rule can even be evaluated. Nothing here is provider-specific
// — these are the properties without which the bytes are not HL7 at all.
func segmentsOf(raw []byte) ([]Segment, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, &RejectError{Reason: ReasonEmptyPayload, Summary: "payload is empty"}
	}

	// Maya's guidance is to assume UTF-8. We verify rather than assume, because
	// the failure mode of guessing wrong is a silently mangled patient name
	// discovered months later rather than a loud error.
	if !utf8.Valid(raw) {
		return nil, &RejectError{Reason: ReasonInvalidUTF8,
			Summary: "payload is not valid UTF-8, and MSH-18 declares no character set to fall back on"}
	}

	lines := splitSegments(raw)
	if len(lines) == 0 {
		return nil, &RejectError{Reason: ReasonNoMSHSegment, Summary: "payload contains no segments"}
	}

	head := lines[0]
	if !bytes.HasPrefix(head, []byte("MSH")) {
		id := head
		if len(id) > 3 {
			id = id[:3]
		}
		return nil, &RejectError{Reason: ReasonNoMSHSegment,
			Summary: fmt.Sprintf("first segment is %q, expected MSH", string(id))}
	}

	// MSH|^~\&| — the five delimiter characters occupy bytes 3..7. Without them
	// there is nothing to split on, so this is the one field rule enforced in Go
	// rather than in a profile: you cannot read a profile's rules out of a
	// message you cannot tokenise. Still reported as ordinary MSH-1/MSH-2
	// violations rather than as a special case.
	if len(head) < 8 {
		return nil, &RejectError{
			Reason: ReasonMissingField,
			Violations: []Violation{
				{Kind: ViolationMissingField, Segment: "MSH", Occurrence: 1, Field: 1, FieldName: "field separator"},
				{Kind: ViolationMissingField, Segment: "MSH", Occurrence: 1, Field: 2, FieldName: "encoding characters"},
			},
			LikelyTruncated: true,
		}
	}

	enc := Encoding{
		Field:        head[3],
		Component:    head[4],
		Repetition:   head[5],
		Escape:       head[6],
		Subcomponent: head[7],
	}

	segments := make([]Segment, 0, len(lines))
	for _, line := range lines {
		segments = append(segments, parseSegment(line, enc))
	}
	return segments, nil
}

func count(segs []Segment, id string) int {
	n := 0
	for _, s := range segs {
		if s.ID == id {
			n++
		}
	}
	return n
}

// PeekIdentity best-effort extracts the sending facility and control ID from a
// payload we could not fully parse, so a dead-lettered message is still
// traceable to a sender. Returns empty strings when even that is impossible.
func PeekIdentity(raw []byte) (facility, controlID string) {
	lines := splitSegments(raw)
	if len(lines) == 0 || !bytes.HasPrefix(lines[0], []byte("MSH")) || len(lines[0]) < 8 {
		return "", ""
	}
	head := lines[0]
	enc := Encoding{head[3], head[4], head[5], head[6], head[7]}
	msh := parseSegment(head, enc)
	return msh.Text(4), msh.Text(10)
}

// splitSegments breaks a payload into segments.
//
// HL7 v2 terminates segments with \r. Real senders emit \r\n or bare \n often
// enough that treating those as terminators too is the pragmatic choice — the
// standard escapes a genuine line break inside a field as \.br\, so a literal
// \n in the data is already non-conforming. A deliberate leniency, not an
// oversight.
func splitSegments(raw []byte) [][]byte {
	norm := bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\r"))
	norm = bytes.ReplaceAll(norm, []byte("\n"), []byte("\r"))

	parts := bytes.Split(norm, []byte("\r"))
	out := make([][]byte, 0, len(parts))
	for _, p := range parts {
		if len(bytes.TrimSpace(p)) == 0 {
			continue
		}
		out = append(out, p)
	}
	return out
}

// newReader adapts a byte slice for the YAML decoder without pulling bytes into
// the registry file's imports.
func newReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }

func parseSegment(line []byte, enc Encoding) Segment {
	fields := strings.Split(string(line), string(enc.Field))
	id := fields[0]
	if len(id) > 3 {
		id = id[:3]
	}
	return Segment{ID: id, fields: fields, isMSH: id == "MSH", enc: enc}
}

// unescape resolves the standard HL7 escape sequences. Without this, a
// radiology narrative containing a literal | or ^ round-trips as \F\ or \S\ and
// reaches a clinician as garbage.
//
// The five delimiter escapes and \.br\ are handled. Formatting escapes (\H\,
// \N\), hex (\Xdd\) and locally-defined (\Zdd\) sequences are deliberately
// left as written: decoding them means deciding what a highlight or a raw byte
// becomes in a plain-text report, and passing them through unchanged is both
// visible and reversible. Silently dropping them would not be.
func unescape(s string, enc Encoding) string {
	e := string(enc.Escape)
	if !strings.Contains(s, e) {
		return s
	}
	return strings.NewReplacer(
		e+"F"+e, string(enc.Field),
		e+"S"+e, string(enc.Component),
		e+"T"+e, string(enc.Subcomponent),
		e+"R"+e, string(enc.Repetition),
		e+"E"+e, e,
		e+".br"+e, "\n",
	).Replace(s)
}
