package hl7

import "testing"

// Delimiter handling across all four nesting levels plus the escape character.
//
// These exist because an earlier version read all five delimiters out of MSH
// and then only ever split on two of them. It looked correct — the delimiters
// were parsed, stored, and visible in the struct — and it silently returned
// "MR~PT002" as a patient's identifier type and "DOE&SMITH" as a family name.
// Nothing about that is wrong-looking enough for anyone to notice downstream.

// pidWithNesting exercises every level at once: PID-3 repeats (~), PID-3.4 is a
// hierarchic designator with subcomponents (&), PID-5.1 is a family name whose
// own first subcomponent is the surname.
const pidWithNesting = "MSH|^~\\&|RIS|WOODBINE|PH|PH|20260101120000||ORU^R01|DELIM1|P|2.5\r" +
	"PID|1||PT001^^^HOSP&1.2.3.4&ISO^MR~PT002^^^OTHER^PI||DOE&SMITH^JANE^A||19850315|F\r" +
	"OBR|1|O1^RIS|F1^RIS|71020^CHEST^CPT|||20260101115500\r" +
	"OBX|1|TX|71020^CHEST^CPT||Body.||||||F\r"

func segmentByID(t *testing.T, raw string, id string) Segment {
	t.Helper()
	segs, err := segmentsOf([]byte(raw))
	if err != nil {
		t.Fatalf("segmentsOf: %v", err)
	}
	for _, s := range segs {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("segment %s not found", id)
	return Segment{}
}

func TestRepetitionSeparatorIsHonoured(t *testing.T) {
	pid := segmentByID(t, pidWithNesting, "PID")

	cases := []struct {
		name string
		got  string
		want string
	}{
		// The bug this catches: splitting the whole field on ^ without first
		// taking a repetition puts the next repetition's leading component onto
		// the end of this one's last component.
		{"first repetition, identifier", pid.Component(3, 1), "PT001"},
		{"first repetition, id type", pid.Component(3, 5), "MR"},
		{"second repetition, identifier", pid.Value(3, 2, 1, 0), "PT002"},
		{"second repetition, id type", pid.Value(3, 2, 5, 0), "PI"},
		{"repetition past the end", pid.Value(3, 9, 1, 0), ""},
		{"whole field on request", pid.Raw(3), "PT001^^^HOSP&1.2.3.4&ISO^MR~PT002^^^OTHER^PI"},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

func TestSubcomponentSeparatorIsHonoured(t *testing.T) {
	pid := segmentByID(t, pidWithNesting, "PID")

	cases := []struct {
		name string
		got  string
		want string
	}{
		// A family name is stored as the surname, not as the composite. This is
		// the one that reaches a clinician if it is wrong.
		{"family name defaults to first subcomponent", pid.Component(5, 1), "DOE"},
		{"explicit second subcomponent", pid.Value(5, 0, 1, 2), "SMITH"},
		{"given name unaffected", pid.Component(5, 2), "JANE"},
		{"assigning authority namespace", pid.Component(3, 4), "HOSP"},
		{"assigning authority composite on request", pid.Value(3, 0, 4, -1), "HOSP&1.2.3.4&ISO"},
		{"subcomponent past the end", pid.Value(5, 0, 1, 9), ""},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, tc.got, tc.want)
		}
	}
}

// TestEscapeSequencesAreDecoded covers all five delimiter escapes. Without
// these a narrative containing a literal pipe reaches a clinician as "\F\".
func TestEscapeSequencesAreDecoded(t *testing.T) {
	raw := "MSH|^~\\&|RIS|WOODBINE|PH|PH|20260101120000||ORU^R01|DELIM2|P|2.5\r" +
		"PID|1||P1^^^HOSP^MR||DOE^JANE\r" +
		"OBR|1|O1^RIS|F1^RIS|71020^CHEST^CPT|||20260101115500\r" +
		"OBX|1|TX|71020^CHEST^CPT||" +
		"pipe\\F\\caret\\S\\amp\\T\\tilde\\R\\slash\\E\\break\\.br\\done" +
		"||||||F\r"

	obx := segmentByID(t, raw, "OBX")
	want := "pipe|caret^amp&tilde~slash\\break\ndone"
	if got := obx.Text(5); got != want {
		t.Errorf("escapes decoded to %q, want %q", got, want)
	}
}

// TestEscapedEscapeDoesNotCascade: \E\ yields a literal backslash, and that
// backslash must not then be read as the start of another escape sequence.
// "\E\F\E\" is backslash, F, backslash — not an escaped field separator.
func TestEscapedEscapeDoesNotCascade(t *testing.T) {
	raw := "MSH|^~\\&|RIS|WOODBINE|PH|PH|20260101120000||ORU^R01|DELIM3|P|2.5\r" +
		"PID|1||P1^^^HOSP^MR||DOE^JANE\r" +
		"OBR|1|O1^RIS|F1^RIS|71020^CHEST^CPT|||20260101115500\r" +
		"OBX|1|TX|71020^CHEST^CPT||\\E\\F\\E\\||||||F\r"

	if got, want := segmentByID(t, raw, "OBX").Text(5), "\\F\\"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestUnknownEscapesArePreserved: formatting (\H\, \N\), hex (\Xdd\) and
// locally-defined (\Zdd\) sequences are left as written rather than dropped.
// Passing them through is visible and reversible; discarding them is neither.
func TestUnknownEscapesArePreserved(t *testing.T) {
	raw := "MSH|^~\\&|RIS|WOODBINE|PH|PH|20260101120000||ORU^R01|DELIM4|P|2.5\r" +
		"PID|1||P1^^^HOSP^MR||DOE^JANE\r" +
		"OBR|1|O1^RIS|F1^RIS|71020^CHEST^CPT|||20260101115500\r" +
		"OBX|1|TX|71020^CHEST^CPT||a\\H\\bold\\N\\b\\X0D\\c||||||F\r"

	if got, want := segmentByID(t, raw, "OBX").Text(5), "a\\H\\bold\\N\\b\\X0D\\c"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

// TestNonStandardDelimitersFlowThrough: the delimiters are read from MSH-1 and
// MSH-2 rather than assumed, so a sender that picks its own is handled at every
// nesting level, not just at the field split.
func TestNonStandardDelimitersFlowThrough(t *testing.T) {
	// field #, component @, repetition %, escape !, subcomponent $
	raw := "MSH#@%!$#RIS#WOODBINE#PH#PH#20260101120000##ORU@R01#DELIM5#P#2.5\r" +
		"PID#1##PT001@@@HOSP$1.2.3.4$ISO@MR%PT002@@@OTHER@PI##DOE$SMITH@JANE\r" +
		"OBR#1#O1@RIS#F1@RIS#71020@CHEST@CPT###20260101115500\r" +
		"OBX#1#TX#71020@CHEST@CPT##pipe!F!caret!S!##F\r"

	pid := segmentByID(t, raw, "PID")
	checks := []struct {
		name, got, want string
	}{
		{"repetition", pid.Value(3, 2, 1, 0), "PT002"},
		{"component after repetition", pid.Component(3, 5), "MR"},
		{"subcomponent", pid.Component(5, 1), "DOE"},
		{"explicit subcomponent", pid.Value(5, 0, 1, 2), "SMITH"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}

	// The escape character is whatever MSH-2 declared, not a hardcoded backslash.
	if got, want := segmentByID(t, raw, "OBX").Text(5), "pipe#caret@"; got != want {
		t.Errorf("escapes with custom delimiters = %q, want %q", got, want)
	}
}

// TestMSHFieldOneIsTheSeparator: MSH-1 is the field separator itself, which is
// the off-by-one every HL7 parser has to get right.
func TestMSHDelimiterFieldsReadBack(t *testing.T) {
	msh := segmentByID(t, pidWithNesting, "MSH")
	if got := msh.Field(1); got != "|" {
		t.Errorf("MSH-1 = %q, want the field separator", got)
	}
	// MSH-2 holds the other four literally, and must not be mangled by escape
	// decoding on the way out — it contains the escape character itself.
	if got := msh.Field(2); got != "^~\\&" {
		t.Errorf("MSH-2 = %q, want ^~\\&", got)
	}
}
