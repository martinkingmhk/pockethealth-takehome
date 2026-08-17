package hl7

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const samplesDir = "../../samples"

// testRegistry loads the profiles this service actually ships with, so the
// parser tests exercise the same rulebook production does.
func testRegistry(t *testing.T) *Registry {
	t.Helper()
	reg, err := LoadRegistry("../../config/profiles")
	if err != nil {
		t.Fatalf("loading profiles: %v", err)
	}
	return reg
}

// parse is a shorthand for the shipped-profile path.
func parse(t *testing.T, raw []byte) (*Message, error) {
	t.Helper()
	return testRegistry(t).Parse(raw)
}

func readSample(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(samplesDir, name))
	if err != nil {
		t.Fatalf("reading sample %s: %v", name, err)
	}
	return b
}

// totalObservations counts observations across every order in the message.
// Most fixtures here carry a single order, where this is equivalent to that
// order's observation count, but it stays correct for the multi-order tests
// too rather than silently only checking the first.
func totalObservations(msg *Message) int {
	n := 0
	for _, o := range msg.Orders {
		n += len(o.Observations)
	}
	return n
}

// TestParseSamples pins the parser's verdict on every supplied sample. These
// are the decisions documented in the README; if one changes, this fails, which
// is the point.
func TestParseSamples(t *testing.T) {
	cases := []struct {
		file          string
		wantErr       bool
		wantReason    Reason
		wantTruncated bool
		unsupported   bool
		controlID     string
		facility      string
		obsCount      int
	}{
		{file: "01_oru_valid_minimal.hl7", controlID: "MSG00100", facility: "HOSP", obsCount: 1},
		{file: "02_oru_valid_01.hl7", controlID: "MSG00001", facility: "WOODBINE", obsCount: 3},
		{file: "03_oru_valid_02.hl7", controlID: "MSG00042", facility: "RIVERSIDE_IMAGING", obsCount: 1},
		{file: "04_oru_duplicate_retry.hl7", controlID: "MSG00001", facility: "WOODBINE", obsCount: 1},

		// Broken throughout: MSH stops after MSH-5, OBR is absent entirely, and
		// the OBX has no result status. Because the damage is not confined to
		// the tail, this must NOT be inferred as truncation — it is a sender
		// that built the message wrong, which is a different fix by a different
		// person.
		{file: "05_malformed.hl7", wantErr: true, wantReason: ReasonMissingField, wantTruncated: false},

		// Two complete messages in one payload. A sender framing defect we
		// refuse to normalise: one POST is one message.
		{file: "06_malformed_double_msh.hl7", wantErr: true, wantReason: ReasonMultipleMSH},

		// Everything conforms until the final OBX, which stops after OBX-5 and
		// so lacks OBX-11. Damage confined to the tail, beyond the last field
		// present: inferred as truncation.
		{file: "07_malformed_truncated.hl7", wantErr: true, wantReason: ReasonMissingField, wantTruncated: true},

		// Well-formed HL7, just not ours.
		{file: "08_adt_wrong_type.hl7", unsupported: true, controlID: "MSG00200"},
	}

	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			msg, err := parse(t, readSample(t, tc.file))

			switch {
			case tc.unsupported:
				var ut *UnsupportedTypeError
				if !errors.As(err, &ut) {
					t.Fatalf("want UnsupportedTypeError, got %v (msg=%v)", err, msg)
				}
				if ut.MessageType != "ADT" {
					t.Errorf("message type = %q, want ADT", ut.MessageType)
				}
				if ut.ControlID != tc.controlID {
					t.Errorf("control id = %q, want %q", ut.ControlID, tc.controlID)
				}

			case tc.wantErr:
				var re *RejectError
				if !errors.As(err, &re) {
					t.Fatalf("want RejectError, got %v", err)
				}
				if re.Reason != tc.wantReason {
					t.Errorf("reason = %q, want %q (detail: %s)", re.Reason, tc.wantReason, re.Detail())
				}
				if re.LikelyTruncated != tc.wantTruncated {
					t.Errorf("likely truncated = %v, want %v (detail: %s)",
						re.LikelyTruncated, tc.wantTruncated, re.Detail())
				}
				if re.Detail() == "" {
					t.Error("reason detail is empty; a dead letter needs something a human can act on")
				}

			default:
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if msg.ControlID != tc.controlID {
					t.Errorf("control id = %q, want %q", msg.ControlID, tc.controlID)
				}
				if msg.SendingFacility != tc.facility {
					t.Errorf("sending facility = %q, want %q", msg.SendingFacility, tc.facility)
				}
				if got := totalObservations(msg); got != tc.obsCount {
					t.Errorf("observations = %d, want %d", got, tc.obsCount)
				}
				if msg.MessageType != "ORU" || msg.TriggerEvent != "R01" {
					t.Errorf("type = %s^%s, want ORU^R01", msg.MessageType, msg.TriggerEvent)
				}
			}
		})
	}
}

// TestParseFullMessage checks field extraction in detail on the richest sample.
func TestParseFullMessage(t *testing.T) {
	msg, err := parse(t, readSample(t, "02_oru_valid_01.hl7"))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(msg.Orders) != 1 {
		t.Fatalf("orders = %d, want 1", len(msg.Orders))
	}
	order := msg.Orders[0]

	checks := []struct{ name, got, want string }{
		{"sending application", msg.SendingApplication, "RIS"},
		{"sending facility", msg.SendingFacility, "WOODBINE"},
		{"receiving application", msg.ReceivingApplication, "POCKETHEALTH"},
		{"message datetime", msg.MessageDateTime, "20260101120000"},
		{"version", msg.Version, "2.5"},
		{"processing id", msg.ProcessingID, "P"},
		{"patient identifier", msg.PatientIdentifier, "PT00012345"},
		{"patient id authority", msg.PatientIDAuthority, "WOODBINE"},
		{"family name", msg.PatientFamilyName, "DOE"},
		{"given name", msg.PatientGivenName, "JANE"},
		{"middle name", msg.PatientMiddleName, "A"},
		{"dob", msg.PatientDOB, "19850315"},
		{"sex", msg.PatientSex, "F"},
		{"placer order", order.PlacerOrderNumber, "ORD0001"},
		{"filler order", order.FillerOrderNumber, "FIL0001"},
		{"service code", order.ServiceCode, "71020"},
		{"service text", order.ServiceText, "CHEST 2 VIEWS"},
		{"observation datetime", order.ObservationDateTime, "20260101115500"},
		{"result status", order.ResultStatus(), "F"},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}

	// The narrative must survive in order — a radiology report read out of
	// sequence is a clinical problem, not a formatting one.
	want := "CLINICAL HISTORY: Cough, two weeks.\n" +
		"FINDINGS: Lungs are clear. No pleural effusion.\n" +
		"IMPRESSION: Normal chest radiograph."
	if got := order.ReportText(); got != want {
		t.Errorf("report text =\n%q\nwant\n%q", got, want)
	}
}

// TestMultipleOrdersDoNotMerge is the segment-groups fix: real ORU^R01 allows
// more than one order (OBR) per message, each with its own results. Before
// order groups existed, a second order's OBX rows had nowhere to go but the
// first order's report — a patient's chest X-ray and CT, reported in the same
// transmission, would silently merge into one narrative filed under one
// order's number and CPT code. Every OBX must land under whichever OBR most
// recently preceded it.
func TestMultipleOrdersDoNotMerge(t *testing.T) {
	raw := []byte("MSH|^~\\&|RIS|WOODBINE|PH|PH|20260101120000||ORU^R01|MULTI1|P|2.5\r" +
		"PID|1||P1^^^HOSP^MR||DOE^JANE\r" +
		"OBR|1|ORD0001^RIS|FIL0001^RIS|71020^CHEST 2 VIEWS^CPT|||20260101115500\r" +
		"OBX|1|TX|71020^CHEST 2 VIEWS^CPT||Chest findings normal.||||||F\r" +
		"OBR|2|ORD0002^RIS|FIL0002^RIS|74176^CT ABDOMEN^CPT|||20260101120000\r" +
		"OBX|1|TX|74176^CT ABDOMEN^CPT||CT findings normal.||||||F\r")

	msg, err := parse(t, raw)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(msg.Orders) != 2 {
		t.Fatalf("orders = %d, want 2", len(msg.Orders))
	}

	chest, ct := msg.Orders[0], msg.Orders[1]
	if chest.ServiceCode != "71020" || chest.PlacerOrderNumber != "ORD0001" {
		t.Errorf("first order = %+v, want service_code=71020 placer=ORD0001", chest)
	}
	if ct.ServiceCode != "74176" || ct.PlacerOrderNumber != "ORD0002" {
		t.Errorf("second order = %+v, want service_code=74176 placer=ORD0002", ct)
	}

	// The whole point: each order's narrative carries only its own findings —
	// not the other order's, and not both concatenated into one report.
	if got := chest.ReportText(); got != "Chest findings normal." {
		t.Errorf("chest report = %q", got)
	}
	if got := ct.ReportText(); got != "CT findings normal." {
		t.Errorf("CT report = %q", got)
	}
	if len(chest.Observations) != 1 || len(ct.Observations) != 1 {
		t.Errorf("chest obs = %d, ct obs = %d, want 1 and 1",
			len(chest.Observations), len(ct.Observations))
	}
}

// TestMinimalMessage guards the strict-vs-lenient line: sample 01 carries only
// the required fields and must still parse. A parser that demands more than the
// standard does would reject a conformant sender.
func TestMinimalMessage(t *testing.T) {
	msg, err := parse(t, readSample(t, "01_oru_valid_minimal.hl7"))
	if err != nil {
		t.Fatalf("minimal valid message must parse, got: %v", err)
	}
	if msg.PatientDOB != "" || msg.PatientSex != "" {
		t.Errorf("absent optional fields should be empty, got dob=%q sex=%q",
			msg.PatientDOB, msg.PatientSex)
	}
	if msg.PatientFamilyName != "PATIENT" {
		t.Errorf("family name = %q, want PATIENT", msg.PatientFamilyName)
	}
}

// TestPeekIdentity: a dead-lettered payload must still be traceable to a
// sender, otherwise the dead letter queue is a pile of anonymous bytes.
func TestPeekIdentity(t *testing.T) {
	cases := []struct {
		file, facility, controlID string
	}{
		{"05_malformed.hl7", "HOSP", ""}, // MSH-10 genuinely absent
		{"06_malformed_double_msh.hl7", "HOSP_A", "MSG00500"},
		{"07_malformed_truncated.hl7", "HOSP", "MSG00400"},
	}
	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			f, c := PeekIdentity(readSample(t, tc.file))
			if f != tc.facility {
				t.Errorf("facility = %q, want %q", f, tc.facility)
			}
			if c != tc.controlID {
				t.Errorf("control id = %q, want %q", c, tc.controlID)
			}
		})
	}
}

func TestParseRejectsEmptyAndBinary(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		_, err := parse(t, nil)
		var re *RejectError
		if !errors.As(err, &re) || re.Reason != ReasonEmptyPayload {
			t.Fatalf("want empty_payload, got %v", err)
		}
	})

	t.Run("invalid utf8", func(t *testing.T) {
		// A latin-1 encoded name in a message that is otherwise well formed.
		// We assume UTF-8 per Maya's guidance, and verify rather than trust:
		// the failure mode of guessing is a mangled name nobody notices.
		raw := []byte("MSH|^~\\&|RIS|HOSP|PH|PH|20260101120000||ORU^R01|X1|P|2.5\rPID|1||P1||C\xe9LINE^A\r")
		_, err := parse(t, raw)
		var re *RejectError
		if !errors.As(err, &re) || re.Reason != ReasonInvalidUTF8 {
			t.Fatalf("want invalid_utf8, got %v", err)
		}
	})

	t.Run("not hl7 at all", func(t *testing.T) {
		_, err := parse(t, []byte("{\"hello\":\"world\"}"))
		var re *RejectError
		if !errors.As(err, &re) || re.Reason != ReasonNoMSHSegment {
			t.Fatalf("want no_msh_segment, got %v", err)
		}
	})
}

// TestORUWithoutObservations: an ORU with no OBX carries no result. Storing it
// would create a row that looks like a report and contains none.
//
// This used to have its own reason code, which was redundant — it is the same
// rule as a missing required field, one level up. Now it falls out of the
// segment cardinality in the spec, and because OBX is the last segment the
// structure expects, it is inferred as truncation too.
func TestORUWithoutObservations(t *testing.T) {
	raw := []byte("MSH|^~\\&|RIS|HOSP|PH|PH|20260101120000||ORU^R01|X1|P|2.5\r" +
		"PID|1||P1^^^HOSP^MR||DOE^JANE\r" +
		"OBR|1|O1^RIS|F1^RIS|71020^CHEST^CPT|||20260101115500\r")
	_, err := parse(t, raw)
	var re *RejectError
	if !errors.As(err, &re) || re.Reason != ReasonMissingSegment {
		t.Fatalf("want missing_required_segment, got %v", err)
	}
	if !re.LikelyTruncated {
		t.Error("a message missing only its trailing segment should read as truncated")
	}
	if len(re.Violations) != 1 || re.Violations[0].Segment != "OBX" {
		t.Errorf("violations = %+v, want one missing OBX", re.Violations)
	}
}

// TestCustomDelimiters: the delimiters are read from MSH-1/MSH-2 rather than
// hardcoded. A sender that picks its own is precisely the sender that breaks a
// parser which assumed |^~\&.
func TestCustomDelimiters(t *testing.T) {
	raw := []byte("MSH#@!$%#RIS#HOSP#PH#PH#20260101120000##ORU@R01#X9#P#2.5\r" +
		"PID#1##P9@@@HOSP@MR##DOE@JANE\r" +
		"OBR#1#O1@RIS#F1@RIS#71020@CHEST@CPT###20260101115500\r" +
		"OBX#1#TX#71020@CHEST@CPT##Report body.######F\r")
	msg, err := parse(t, raw)
	if err != nil {
		t.Fatalf("Parse with custom delimiters: %v", err)
	}
	if msg.ControlID != "X9" {
		t.Errorf("control id = %q, want X9", msg.ControlID)
	}
	if msg.PatientFamilyName != "DOE" || msg.PatientGivenName != "JANE" {
		t.Errorf("patient name = %q^%q, want DOE^JANE", msg.PatientFamilyName, msg.PatientGivenName)
	}
	if len(msg.Orders) != 1 {
		t.Fatalf("orders = %d, want 1", len(msg.Orders))
	}
	if got := msg.Orders[0].ReportText(); got != "Report body." {
		t.Errorf("report = %q", got)
	}
}

// TestEscapeSequences: a narrative containing a literal | or ^ is escaped by
// the sender. Without unescaping it reaches a clinician as \F\ and \S\.
func TestEscapeSequences(t *testing.T) {
	raw := []byte("MSH|^~\\&|RIS|HOSP|PH|PH|20260101120000||ORU^R01|X2|P|2.5\r" +
		"PID|1||P1^^^HOSP^MR||DOE^JANE\r" +
		"OBR|1|O1^RIS|F1^RIS|71020^CHEST^CPT|||20260101115500\r" +
		"OBX|1|TX|71020^CHEST^CPT||Ratio 2\\F\\1 at 45\\S\\ angle\\.br\\Second line||||||F\r")
	msg, err := parse(t, raw)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(msg.Orders) != 1 {
		t.Fatalf("orders = %d, want 1", len(msg.Orders))
	}
	want := "Ratio 2|1 at 45^ angle\nSecond line"
	if got := msg.Orders[0].ReportText(); got != want {
		t.Errorf("report = %q, want %q", got, want)
	}
}

// TestSegmentTerminatorTolerance: HL7 says \r, but senders emit \r\n and bare
// \n often enough that refusing them would fail real integrations for a
// cosmetic reason.
func TestSegmentTerminatorTolerance(t *testing.T) {
	base := "MSH|^~\\&|RIS|HOSP|PH|PH|20260101120000||ORU^R01|X3|P|2.5%s" +
		"PID|1||P1^^^HOSP^MR||DOE^JANE%s" +
		"OBR|1|O1^RIS|F1^RIS|71020^CHEST^CPT|||20260101115500%s" +
		"OBX|1|TX|71020^CHEST^CPT||Body.||||||F%s"

	for _, term := range []string{"\r", "\r\n", "\n"} {
		t.Run(quote(term), func(t *testing.T) {
			raw := []byte(sprintf4(base, term))
			msg, err := parse(t, raw)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if got := totalObservations(msg); msg.ControlID != "X3" || got != 1 {
				t.Errorf("control=%q obs=%d", msg.ControlID, got)
			}
		})
	}
}

func sprintf4(format, v string) string {
	out := format
	for i := 0; i < 4; i++ {
		out = replaceFirst(out, "%s", v)
	}
	return out
}

func replaceFirst(s, old, new string) string {
	for i := 0; i+len(old) <= len(s); i++ {
		if s[i:i+len(old)] == old {
			return s[:i] + new + s[i+len(old):]
		}
	}
	return s
}

func quote(s string) string {
	out := ""
	for _, r := range s {
		switch r {
		case '\r':
			out += "CR"
		case '\n':
			out += "LF"
		default:
			out += string(r)
		}
	}
	return out
}
