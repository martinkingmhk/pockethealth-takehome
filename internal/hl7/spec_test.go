package hl7

import (
	"errors"
	"strings"
	"testing"
)

// Addressed to Woodbine deliberately: these tests exercise the provider profile
// this service actually ships, not a synthetic rulebook invented for the test.
const validPrefix = "MSH|^~\\&|RIS|WOODBINE|PH|PH|20260101120000||ORU^R01|SPEC1|P|2.5\r" +
	"PID|1||P1^^^HOSP^MR||DOE^JANE\r" +
	"OBR|1|O1^RIS|F1^RIS|71020^CHEST^CPT|||20260101115500\r"

// TestTruncationDistinguishesHoleFromCut is the test that earns the inference
// its keep. Both messages below violate exactly one rule — OBX is missing a
// required field — but only one of them was cut off.
//
// If we reported both as "truncated" the distinction would be decoration. The
// point is that a cut is a transmission defect (usually a run of messages, fix
// on the wire) and a hole is a mapping defect (usually one field, fix in their
// interface engine), and those go to different people.
func TestTruncationDistinguishesHoleFromCut(t *testing.T) {
	cases := []struct {
		name          string
		obx           string
		wantTruncated bool
		wantField     int
	}{
		{
			// Runs out after OBX-5. Nothing beyond the missing field exists.
			name:          "cut short after OBX-5",
			obx:           "OBX|1|TX|71020^CHEST^CPT||Lung fields are",
			wantTruncated: true,
			wantField:     11,
		},
		{
			// Carries OBX-11 but left OBX-2 empty. The sender built the whole
			// segment and simply failed to populate a required field.
			name:          "hole at OBX-2, tail intact",
			obx:           "OBX|1||71020^CHEST^CPT||Report body.||||||F",
			wantTruncated: false,
			wantField:     2,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parse(t, []byte(validPrefix+tc.obx+"\r"))

			var re *RejectError
			if !errors.As(err, &re) {
				t.Fatalf("want RejectError, got %v", err)
			}
			if re.Reason != ReasonMissingField {
				t.Errorf("reason = %q, want %q", re.Reason, ReasonMissingField)
			}
			if re.LikelyTruncated != tc.wantTruncated {
				t.Errorf("likely truncated = %v, want %v (detail: %s)",
					re.LikelyTruncated, tc.wantTruncated, re.Detail())
			}
			if len(re.Violations) != 1 || re.Violations[0].Field != tc.wantField {
				t.Fatalf("violations = %+v, want one on field %d", re.Violations, tc.wantField)
			}
			// The detail must name the field, not just its number — whoever
			// reads the dead letter queue does not have the v2.5 spec open.
			if !strings.Contains(re.Detail(), re.Violations[0].FieldName) {
				t.Errorf("detail %q does not name the field", re.Detail())
			}
		})
	}
}

// TestValidateReportsEveryViolation: a dead letter listing one problem invites a
// fix-and-resend cycle per problem. Listing all of them lets the sender fix the
// message once.
func TestValidateReportsEveryViolation(t *testing.T) {
	// Two separate defects, in two different segments: OBR has no universal
	// service identifier, and OBX has no value type.
	raw := []byte("MSH|^~\\&|RIS|WOODBINE|PH|PH|20260101120000||ORU^R01|SPEC2|P|2.5\r" +
		"PID|1||P1^^^HOSP^MR||DOE^JANE\r" +
		"OBR|1|O1^RIS|F1^RIS|||20260101115500\r" +
		"OBX|1||71020^CHEST^CPT||Report body.||||||F\r")

	_, err := parse(t, raw)
	var re *RejectError
	if !errors.As(err, &re) {
		t.Fatalf("want RejectError, got %v", err)
	}

	want := map[string]bool{"OBR-4": false, "OBX-2": false}
	for _, v := range re.Violations {
		if v.Kind == ViolationMissingField {
			if key := v.Segment + "-" + itoa(v.Field); want[key] == false {
				if _, tracked := want[key]; tracked {
					want[key] = true
				}
			}
		}
	}
	for k, found := range want {
		if !found {
			t.Errorf("violation for %s was not reported (got: %s)", k, re.Detail())
		}
	}
	// The damage is spread across two segments rather than confined to the tail,
	// so this is a sender building messages wrong, not a transmission cut short.
	if re.LikelyTruncated {
		t.Errorf("holes in the middle must not read as truncation: %s", re.Detail())
	}
	// The profile that produced the verdict has to be named — "OBX-3 is
	// missing" is only actionable once you know whose rulebook demanded it.
	if re.Profile == "" {
		t.Error("dead letter does not name the profile that rejected it")
	}
}

// TestSecondPatientIsRejected: real ORU^R01 allows a repeating PATIENT_RESULT
// group — more than one patient per message — but this parser has no notion
// of which OBR belongs to which PID. Silently attributing a second patient's
// results to the first patient's demographics would be a misattribution, not
// a mere data-loss bug, so oru-r01.yaml caps PID at one occurrence and a
// second PID is rejected outright rather than merged.
func TestSecondPatientIsRejected(t *testing.T) {
	raw := []byte(validPrefix +
		"OBX|1|TX|71020^CHEST^CPT||Report for patient one.||||||F\r" +
		"PID|1||P2^^^HOSP^MR||SMITH^JOHN\r" +
		"OBR|1|O2^RIS|F2^RIS|71020^CHEST^CPT|||20260101115500\r" +
		"OBX|1|TX|71020^CHEST^CPT||Report for patient two.||||||F\r")

	_, err := parse(t, raw)
	var re *RejectError
	if !errors.As(err, &re) {
		t.Fatalf("want RejectError for a second patient, got %v", err)
	}
	if re.Reason != ReasonSegmentCount {
		t.Errorf("reason = %q, want %q (detail: %s)", re.Reason, ReasonSegmentCount, re.Detail())
	}
	found := false
	for _, v := range re.Violations {
		if v.Kind == ViolationSegmentCount && v.Segment == "PID" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected a segment_count violation on PID, got: %s", re.Detail())
	}
}

// TestRoutingFailureChecksOnlyRoutingFields: sample 05 has no MSH-9 or MSH-10,
// so no conformance profile can be selected. Reporting OBR-absent against a
// profile we merely guessed at would be inventing rules this sender never
// agreed to, so only the routing fields are checked and the detail says so.
func TestRoutingFailureChecksOnlyRoutingFields(t *testing.T) {
	_, err := parse(t, readSample(t, "05_malformed.hl7"))

	var re *RejectError
	if !errors.As(err, &re) {
		t.Fatalf("want RejectError, got %v", err)
	}
	if re.Reason != ReasonMissingField {
		t.Errorf("reason = %q, want %q", re.Reason, ReasonMissingField)
	}
	if re.Profile != "" {
		t.Errorf("no profile could apply, but the dead letter names %q", re.Profile)
	}
	if !strings.Contains(re.Detail(), "no conformance profile could be selected") {
		t.Errorf("detail does not explain the limited check: %s", re.Detail())
	}

	seen := map[int]bool{}
	for _, v := range re.Violations {
		if v.Segment != "MSH" {
			t.Errorf("checked %s without a profile; only MSH routing fields should be", v.Segment)
		}
		seen[v.Field] = true
	}
	for _, f := range []int{9, 10} {
		if !seen[f] {
			t.Errorf("MSH-%d was not reported (got: %s)", f, re.Detail())
		}
	}
}

// TestUnknownSegmentsRideAlong: segments with no spec entry are not policed.
// Without this, the first NTE or Z-segment a provider sends would dead-letter an
// otherwise perfectly good report.
func TestUnknownSegmentsRideAlong(t *testing.T) {
	raw := []byte(validPrefix +
		"NTE|1||Addendum dictated by Dr. Smith.\r" +
		"OBX|1|TX|71020^CHEST^CPT||Report body.||||||F\r" +
		"ZDS|1.2.840.113619^HOSP^Application^DICOM\r")

	msg, err := parse(t, raw)
	if err != nil {
		t.Fatalf("unknown segments must not cause rejection, got: %v", err)
	}
	if got := totalObservations(msg); got != 1 {
		t.Errorf("observations = %d, want 1", got)
	}
}

// TestShippedProfilesPoliceWhatTheyRequire: a profile that requires a segment
// but declares no rules for its contents enforces "it must be here" while never
// looking inside it.
func TestShippedProfilesPoliceWhatTheyRequire(t *testing.T) {
	for _, p := range testRegistry(t).Profiles() {
		for _, seg := range p.Segments {
			if seg.Min > 0 && len(seg.Required) == 0 {
				t.Errorf("profile %q requires segment %s but declares no required fields for it",
					p.Name, seg.ID)
			}
		}
	}
}

// TestSummaryIsStable: the same defect must produce the same detail string every
// time, or grouping dead letters by reason detail is useless.
func TestSummaryIsStable(t *testing.T) {
	first := parseDetail(t, "05_malformed.hl7")
	for i := 0; i < 5; i++ {
		if got := parseDetail(t, "05_malformed.hl7"); got != first {
			t.Fatalf("detail is not stable:\n%q\nvs\n%q", got, first)
		}
	}
}

func parseDetail(t *testing.T, file string) string {
	t.Helper()
	_, err := parse(t, readSample(t, file))
	var re *RejectError
	if !errors.As(err, &re) {
		t.Fatalf("want RejectError, got %v", err)
	}
	return re.Detail()
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}
