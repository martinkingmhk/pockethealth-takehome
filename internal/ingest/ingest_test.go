package ingest

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/martinkinghello/hl7-server/internal/hl7"
	"github.com/martinkinghello/hl7-server/internal/store"
)

const samplesDir = "../../samples"

func newService(t *testing.T) (*Service, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("opening store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// The profiles the service actually ships with, not a fixture. If a YAML
	// edit breaks ingestion, these tests are where it shows up.
	profiles, err := hl7.LoadRegistry("../../config/profiles")
	if err != nil {
		t.Fatalf("loading conformance profiles: %v", err)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return New(st, profiles, log), st
}

func readSample(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(samplesDir, name))
	if err != nil {
		t.Fatalf("reading sample: %v", err)
	}
	return b
}

func ingest(t *testing.T, s *Service, name string) Receipt {
	t.Helper()
	r, err := s.Ingest(context.Background(), readSample(t, name), Meta{
		ReceivedAt:  time.Now().UTC(),
		RemoteAddr:  "10.0.0.1",
		ContentType: "text/plain",
	})
	if err != nil {
		t.Fatalf("Ingest(%s) returned a transient error: %v", name, err)
	}
	return r
}

// TestIngestPolicy is the documented behaviour of this service, one row per
// supplied sample. If a decision in the README changes, this test changes with
// it — and if it changes by accident, this fails.
func TestIngestPolicy(t *testing.T) {
	cases := []struct {
		file          string
		wantResult    Result
		wantReason    string
		wantTruncated bool
	}{
		{"01_oru_valid_minimal.hl7", ResultAccepted, "", false},
		{"02_oru_valid_01.hl7", ResultAccepted, "", false},
		{"03_oru_valid_02.hl7", ResultAccepted, "", false},
		{"05_malformed.hl7", ResultDeadLettered, "missing_required_field", false},
		{"06_malformed_double_msh.hl7", ResultDeadLettered, "multiple_msh_segments", false},
		{"07_malformed_truncated.hl7", ResultDeadLettered, "missing_required_field", true},
		{"08_adt_wrong_type.hl7", ResultUnsupported, "unsupported_message_type", false},
	}

	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			svc, _ := newService(t)
			got := ingest(t, svc, tc.file)

			if got.Result != tc.wantResult {
				t.Errorf("result = %q, want %q", got.Result, tc.wantResult)
			}
			if got.ReasonCode != tc.wantReason {
				t.Errorf("reason = %q, want %q", got.ReasonCode, tc.wantReason)
			}
			// Truncation is reported as an inference alongside the reason, not
			// as a reason of its own — 05 and 07 break the same rule and differ
			// only in whether the damage is confined to the tail.
			if got.LikelyTruncated != tc.wantTruncated {
				t.Errorf("likely truncated = %v, want %v (detail: %s)",
					got.LikelyTruncated, tc.wantTruncated, got.ReasonDetail)
			}
			// Whatever the verdict, we must have taken custody of the bytes.
			if got.RawID == 0 {
				t.Error("raw message was not persisted; we must never discard a payload we received")
			}
		})
	}
}

// TestEveryPayloadIsRetained: the dead letter path must still store the raw
// bytes byte-for-byte, or reprocessing after a parser fix is impossible.
func TestEveryPayloadIsRetained(t *testing.T) {
	svc, st := newService(t)
	ctx := context.Background()

	for _, name := range []string{
		"01_oru_valid_minimal.hl7", "05_malformed.hl7",
		"06_malformed_double_msh.hl7", "07_malformed_truncated.hl7",
		"08_adt_wrong_type.hl7",
	} {
		original := readSample(t, name)
		r := ingest(t, svc, name)

		raw, err := st.GetRaw(ctx, r.RawID)
		if err != nil {
			t.Fatalf("%s: GetRaw: %v", name, err)
		}
		if !bytes.Equal(raw.Body, original) {
			t.Errorf("%s: stored bytes differ from what was sent", name)
		}
		if raw.ByteLen != int64(len(original)) {
			t.Errorf("%s: byte_len = %d, want %d", name, raw.ByteLen, len(original))
		}
	}
}

// TestDuplicateSupersedes covers the decision that a repeated MSH-10 is
// last-write-wins, non-destructively. Sample 04 repeats sample 02's control ID
// with different content.
func TestDuplicateSupersedes(t *testing.T) {
	svc, st := newService(t)
	ctx := context.Background()

	first := ingest(t, svc, "02_oru_valid_01.hl7")
	if first.Result != ResultAccepted || first.Version != 1 {
		t.Fatalf("first ingest: result=%q version=%d", first.Result, first.Version)
	}

	second := ingest(t, svc, "04_oru_duplicate_retry.hl7")
	if second.Result != ResultSuperseded {
		t.Errorf("second ingest result = %q, want %q", second.Result, ResultSuperseded)
	}
	if second.Version != 2 {
		t.Errorf("version = %d, want 2", second.Version)
	}
	if second.SupersededID != first.MessageID {
		t.Errorf("superseded id = %d, want %d", second.SupersededID, first.MessageID)
	}

	// Exactly one current row for that control ID: last write wins.
	current, err := st.ListMessages(ctx, 100, false)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(current) != 1 {
		t.Fatalf("current messages = %d, want 1", len(current))
	}
	if current[0].ID != second.MessageID {
		t.Errorf("current message is %d, want the newer %d", current[0].ID, second.MessageID)
	}
	if current[0].Version != 2 {
		t.Errorf("current version = %d, want 2", current[0].Version)
	}

	// ...but the earlier version is still there. This is the whole reason for
	// versioning rather than overwriting: a benign retry and an amended report
	// are indistinguishable at MSH-10, so the previous report must survive.
	all, err := st.ListMessages(ctx, 100, true)
	if err != nil {
		t.Fatalf("ListMessages(include superseded): %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("all versions = %d, want 2", len(all))
	}

	prev, prevOrders, err := st.GetMessage(ctx, first.MessageID)
	if err != nil {
		t.Fatalf("GetMessage(previous): %v", err)
	}
	if prev.SupersededAt == nil {
		t.Error("previous version is not marked superseded")
	}
	if len(prevOrders) == 0 || prevOrders[0].ReportText == "" {
		t.Error("previous version lost its report text; superseding must not destroy data")
	}
}

// TestProfileIsRecordedOnAcceptedMessages: a stored report must be traceable to
// the rulebook that accepted it, so a later rule change can be reasoned about
// against what was already ingested.
//
// Selection is on MSH-9 alone, so two different providers get the same profile —
// that is the design, not an accident. This test would have caught it if a
// sender's own MSH-4 had started influencing which rules judged them.
func TestProfileIsRecordedOnAcceptedMessages(t *testing.T) {
	svc, _ := newService(t)

	woodbine := ingest(t, svc, "02_oru_valid_01.hl7")  // RIS / WOODBINE
	riverside := ingest(t, svc, "03_oru_valid_02.hl7") // PACS / RIVERSIDE_IMAGING

	if woodbine.Profile != "oru-r01" {
		t.Errorf("profile = %q, want oru-r01", woodbine.Profile)
	}
	if riverside.Profile != woodbine.Profile {
		t.Errorf("two senders of the same message type got different profiles (%q vs %q); "+
			"selection must not depend on who is sending",
			woodbine.Profile, riverside.Profile)
	}
}

// TestIdentityKeyIsAppFacilityAndControlID pins the deduplication key:
// (MSH-3, MSH-4, MSH-10).
//
// Two senders reusing a control ID must not overwrite each other. Facility alone
// is not enough — a hospital routinely runs more than one sending application (a
// RIS and a PACS) whose control-ID sequences are independent, so MSH-3 has to be
// in the key or WOODBINE's RIS MSG00001 would silently supersede WOODBINE's PACS
// MSG00001. The third case is the one that would pass on the narrower key.
func TestIdentityKeyIsAppFacilityAndControlID(t *testing.T) {
	svc, st := newService(t)
	ctx := context.Background()

	send := func(app, facility string) Receipt {
		t.Helper()
		raw := "MSH|^~\\&|" + app + "|" + facility + "|PH|PH|20260101120000||ORU^R01|SHARED-ID|P|2.5\r" +
			"PID|1||P1^^^X^MR||DOE^JANE\r" +
			"OBR|1|O1^RIS|F1^RIS|71020^CHEST^CPT|||20260101115500\r" +
			"OBX|1|TX|71020^CHEST^CPT||Body from " + app + "/" + facility + ".||||||F\r"

		r, err := svc.Ingest(ctx, []byte(raw), Meta{ReceivedAt: time.Now().UTC()})
		if err != nil {
			t.Fatalf("%s/%s: %v", app, facility, err)
		}
		return r
	}

	// Same control ID, three distinct senders. None may supersede another.
	for _, sender := range []struct{ app, facility string }{
		{"RIS", "WOODBINE"},
		{"RIS", "RIVERSIDE"}, // different facility, same application
		{"PACS", "WOODBINE"}, // same facility, different application
	} {
		if r := send(sender.app, sender.facility); r.Result != ResultAccepted {
			t.Errorf("%s/%s: result = %q, want accepted — this is a distinct sender, not a duplicate",
				sender.app, sender.facility, r.Result)
		}
	}

	current, err := st.ListMessages(ctx, 100, false)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(current) != 3 {
		t.Fatalf("current messages = %d, want 3 — one control ID across three senders must coexist", len(current))
	}

	// ...and the same sender repeating the control ID still supersedes.
	again := send("RIS", "WOODBINE")
	if again.Result != ResultSuperseded {
		t.Errorf("repeat from the same sender: result = %q, want %q", again.Result, ResultSuperseded)
	}
	current, err = st.ListMessages(ctx, 100, false)
	if err != nil {
		t.Fatalf("ListMessages: %v", err)
	}
	if len(current) != 3 {
		t.Errorf("current messages = %d, want 3 after a supersede", len(current))
	}
}

// TestObservationsPersisted: the multi-OBX report must survive into the
// database in order.
func TestObservationsPersisted(t *testing.T) {
	svc, st := newService(t)
	r := ingest(t, svc, "02_oru_valid_01.hl7")

	msg, orders, err := st.GetMessage(context.Background(), r.MessageID)
	if err != nil {
		t.Fatalf("GetMessage: %v", err)
	}
	if len(orders) != 1 {
		t.Fatalf("orders = %d, want 1", len(orders))
	}
	obs := orders[0].Observations
	if len(obs) != 3 {
		t.Fatalf("observations = %d, want 3", len(obs))
	}
	for i, o := range obs {
		if o.SetID != i+1 {
			t.Errorf("observation %d has set id %d", i, o.SetID)
		}
	}
	if msg.PatientFamilyName != "DOE" || msg.PatientIdentifier != "PT00012345" {
		t.Errorf("patient not persisted correctly: %+v", msg)
	}
	// patient_id_authority and patient_middle_name are mapped by the profile
	// and inserted by SaveAccepted; this pins them all the way through to a
	// read, not just to the insert.
	if msg.PatientIDAuthority != "WOODBINE" || msg.PatientMiddleName != "A" {
		t.Errorf("patient id authority / middle name not persisted correctly: %+v", msg)
	}
	if orders[0].ResultStatus != "F" {
		t.Errorf("result status = %q, want F", orders[0].ResultStatus)
	}
}

// TestDeadLettersAreTraceable: a dead letter with no sender attached is a pile
// of anonymous bytes. Whoever triages the queue needs to know who sent it.
func TestDeadLettersAreTraceable(t *testing.T) {
	svc, st := newService(t)

	ingest(t, svc, "06_malformed_double_msh.hl7")
	ingest(t, svc, "07_malformed_truncated.hl7")

	dls, err := st.ListDeadLetters(context.Background(), 100)
	if err != nil {
		t.Fatalf("ListDeadLetters: %v", err)
	}
	if len(dls) != 2 {
		t.Fatalf("dead letters = %d, want 2", len(dls))
	}

	// 07 was cut off; 06 is two whole messages in one payload. Same queue,
	// different cause, and the flag must survive the round trip to the database.
	byReason := map[string]store.DeadLetter{}
	for _, d := range dls {
		byReason[d.ReasonCode] = d
	}
	if d, ok := byReason["missing_required_field"]; !ok || !d.LikelyTruncated {
		t.Errorf("truncation inference did not persist: %+v", d)
	}
	if d, ok := byReason["multiple_msh_segments"]; !ok || d.LikelyTruncated {
		t.Errorf("a double-MSH payload must not be flagged truncated: %+v", d)
	}
	for _, d := range dls {
		if d.ReasonCode == "" || d.ReasonDetail == "" {
			t.Errorf("dead letter %d has no actionable reason: %+v", d.ID, d)
		}
		if d.SendingFacility == "" {
			t.Errorf("dead letter %d has no sending facility; it cannot be traced", d.ID)
		}
		if d.RawMessageID == 0 {
			t.Errorf("dead letter %d is not linked to its raw payload", d.ID)
		}
	}
}

// TestUnsupportedIsNotADeadLetter: valid HL7 of the wrong type is not a
// failure. Putting it in a queue that means "something needs fixing" would
// train whoever reads that queue to ignore it.
func TestUnsupportedIsNotADeadLetter(t *testing.T) {
	svc, st := newService(t)
	ctx := context.Background()

	r := ingest(t, svc, "08_adt_wrong_type.hl7")
	if r.Result != ResultUnsupported {
		t.Fatalf("result = %q", r.Result)
	}

	dls, err := st.ListDeadLetters(ctx, 100)
	if err != nil {
		t.Fatalf("ListDeadLetters: %v", err)
	}
	if len(dls) != 0 {
		t.Errorf("dead letters = %d, want 0 — an ADT is not broken, just unhandled", len(dls))
	}

	counts, err := st.CountByOutcome(ctx)
	if err != nil {
		t.Fatalf("CountByOutcome: %v", err)
	}
	if counts[store.OutcomeUnsupported] != 1 {
		t.Errorf("unsupported count = %d, want 1", counts[store.OutcomeUnsupported])
	}
}

// TestAllSamplesEndToEnd runs the full supplied set through in order and pins
// the resulting tallies — the demo, asserted.
func TestAllSamplesEndToEnd(t *testing.T) {
	svc, st := newService(t)
	ctx := context.Background()

	files, err := filepath.Glob(filepath.Join(samplesDir, "*.hl7"))
	if err != nil || len(files) != 8 {
		t.Fatalf("expected 8 samples, found %d (%v)", len(files), err)
	}
	for _, f := range files {
		payload, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Ingest(ctx, payload, Meta{ReceivedAt: time.Now().UTC()}); err != nil {
			t.Fatalf("%s: transient failure: %v", filepath.Base(f), err)
		}
	}

	counts, err := st.CountByOutcome(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// 01, 02, 03, 04 accepted (04 supersedes 02); 05, 06, 07 dead-lettered; 08 unsupported.
	want := map[string]int{
		store.OutcomeAccepted:    4,
		store.OutcomeDeadLetter:  3,
		store.OutcomeUnsupported: 1,
	}
	for k, v := range want {
		if counts[k] != v {
			t.Errorf("%s = %d, want %d", k, counts[k], v)
		}
	}

	current, err := st.ListMessages(ctx, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	// Four accepted, but 04 superseded 02, so three distinct reports remain.
	if len(current) != 3 {
		t.Errorf("current messages = %d, want 3", len(current))
	}
}

func fill(format, v string) string {
	out := format
	for {
		next := replaceFirst(out, "%s", v)
		if next == out {
			return out
		}
		out = next
	}
}

func replaceFirst(s, old, new string) string {
	for i := 0; i+len(old) <= len(s); i++ {
		if s[i:i+len(old)] == old {
			return s[:i] + new + s[i+len(old):]
		}
	}
	return s
}
