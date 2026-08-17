package hl7

// Violations and the truncation inference.
//
// The rules themselves live in config/profiles as data; this file is the
// machinery that reports what a message failed and takes a guess at why.

import (
	"fmt"
	"sort"
	"strings"
)

// ViolationKind is what sort of rule was broken.
type ViolationKind string

const (
	ViolationMissingField   ViolationKind = "missing_field"
	ViolationMissingSegment ViolationKind = "missing_segment"
	ViolationSegmentCount   ViolationKind = "segment_count"
	ViolationWrongValue     ViolationKind = "wrong_value"
	ViolationEmptyIdentity  ViolationKind = "empty_identity"
)

// Violation is one broken rule, described precisely enough to act on.
type Violation struct {
	Kind       ViolationKind
	Segment    string
	Occurrence int // 1-based index among segments of this type; 0 when not applicable
	Field      int
	FieldName  string
	Expected   string // ViolationWrongValue only
	Actual     string // ViolationWrongValue only
}

func (v Violation) String() string {
	switch v.Kind {
	case ViolationMissingField:
		return fmt.Sprintf("%s(%d)-%d %s is missing", v.Segment, v.Occurrence, v.Field, v.FieldName)
	case ViolationMissingSegment:
		return fmt.Sprintf("required segment %s is absent", v.Segment)
	case ViolationSegmentCount:
		return fmt.Sprintf("segment %s appears %d times, more than the profile allows", v.Segment, v.Occurrence)
	case ViolationWrongValue:
		return fmt.Sprintf("%s(%d)-%d %s is %q, expected %q", v.Segment, v.Occurrence, v.Field, v.FieldName, v.Actual, v.Expected)
	case ViolationEmptyIdentity:
		return fmt.Sprintf("mapping %s (%s-%d) resolved empty; it is part of the (MSH-3, MSH-4, MSH-10) deduplication key and cannot be blank",
			v.FieldName, v.Segment, v.Field)
	default:
		return string(v.Kind) + " on " + v.Segment
	}
}

// reasonFor picks the headline bucket for a set of violations.
//
// MSH takes precedence over everything: a broken header makes every downstream
// judgement unreliable, so "the header is incomplete" is more useful to alert on
// than "and also OBR is absent".
func reasonFor(violations []Violation) Reason {
	for _, v := range violations {
		if v.Segment == "MSH" {
			return ReasonMissingField
		}
	}
	for _, v := range violations {
		if v.Kind == ViolationMissingSegment {
			return ReasonMissingSegment
		}
	}
	for _, v := range violations {
		if v.Kind == ViolationSegmentCount {
			return ReasonSegmentCount
		}
	}
	return ReasonMissingField
}

// inferTruncated decides whether a set of violations looks like a message that
// was cut off rather than one that was built wrong.
//
// The distinction is not cosmetic. Truncation is a *transmission* defect and
// usually affects a run of messages; a malformed message is a *mapping* defect
// and usually affects one field across every message. Different people fix them.
// This is reported as an inference and never as a reason code, because we are
// guessing at a cause rather than reporting a rule.
//
// A message looks truncated when the damage is all at the tail:
//   - every missing field is in the final segment and sits beyond the last field
//     that segment actually carries — a gap in the middle means the sender built
//     it wrong, not that it was cut; and
//   - every missing segment is the one the profile expects last.
//
// lastExpected is the profile's final segment; pass "" when no profile applied.
func inferTruncated(segs []Segment, violations []Violation, lastExpected string) bool {
	if len(violations) == 0 || len(segs) == 0 {
		return false
	}

	last := segs[len(segs)-1]
	lastOccurrence := 0
	for _, s := range segs {
		if s.ID == last.ID {
			lastOccurrence++
		}
	}
	tailField := last.maxFieldNum()

	for _, v := range violations {
		switch v.Kind {
		case ViolationMissingField:
			if v.Segment != last.ID || v.Occurrence != lastOccurrence {
				return false
			}
			if v.Field <= tailField {
				// The segment carries a field beyond the missing one, so it was
				// not simply cut short — the sender left a hole.
				return false
			}
		case ViolationMissingSegment:
			if lastExpected == "" || v.Segment != lastExpected {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// summarise renders violations for a human, stable-ordered so the same defect
// produces the same string every time and dead letters can be grouped by it.
func summarise(violations []Violation, truncated bool) string {
	if len(violations) == 0 {
		return ""
	}

	ordered := make([]Violation, len(violations))
	copy(ordered, violations)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].Kind != ordered[j].Kind {
			return ordered[i].Kind < ordered[j].Kind
		}
		if ordered[i].Segment != ordered[j].Segment {
			return ordered[i].Segment < ordered[j].Segment
		}
		if ordered[i].Occurrence != ordered[j].Occurrence {
			return ordered[i].Occurrence < ordered[j].Occurrence
		}
		return ordered[i].Field < ordered[j].Field
	})

	parts := make([]string, 0, len(ordered))
	for _, v := range ordered {
		parts = append(parts, v.String())
	}
	out := strings.Join(parts, "; ")
	if truncated {
		out += " — damage is confined to the end of the payload, so this looks cut off in transmission rather than built wrong"
	}
	return out
}
