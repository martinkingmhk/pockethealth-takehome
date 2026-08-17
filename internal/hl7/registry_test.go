package hl7

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const profileDir = "../../config/profiles"

func loadShipped(t *testing.T) *Registry {
	t.Helper()
	reg, err := LoadRegistry(profileDir)
	if err != nil {
		t.Fatalf("loading shipped profiles: %v", err)
	}
	return reg
}

// TestShippedProfilesAreValid is the reason a typo in a YAML file fails here
// rather than in production. Every profile in config/profiles is loaded and
// checked by the normal test run.
func TestShippedProfilesAreValid(t *testing.T) {
	reg := loadShipped(t)
	if len(reg.Profiles()) == 0 {
		t.Fatal("no profiles loaded")
	}

	var sawORU bool
	for _, p := range reg.Profiles() {
		if p.Name == "oru-r01" {
			sawORU = true
		}
		if p.Description == "" {
			t.Errorf("profile %q has no description; the next person to read it needs one", p.Name)
		}
		if len(p.Match.MessageType) == 0 {
			t.Errorf("profile %q declares no MSH-9 pattern", p.Name)
		}
	}
	if !sawORU {
		t.Error("expected the oru-r01 profile to be present")
	}
}

// TestTemplateIsNotLoaded: the onboarding template is deliberately incomplete
// and must not become an active profile just by sitting in the directory.
func TestTemplateIsNotLoaded(t *testing.T) {
	if _, err := os.Stat(filepath.Join(profileDir, "TEMPLATE.yaml.example")); err != nil {
		t.Skip("template not present")
	}
	for _, p := range loadShipped(t).Profiles() {
		if strings.HasPrefix(p.Name, "example-") {
			t.Errorf("template profile %q was loaded; only *.yaml and *.yml should be", p.Name)
		}
	}
}

// TestSelectionIgnoresTheSender is the property that matters most about
// matching on MSH-9 alone: a sender cannot influence which rulebook judges them
// by changing what they claim about themselves in MSH-3 or MSH-4.
func TestSelectionIgnoresTheSender(t *testing.T) {
	reg := loadShipped(t)

	base := MessageIdentity{Type: "ORU", TriggerEvent: "R01", Version: "2.5"}
	want := reg.Lookup(base)
	if want == nil {
		t.Fatal("no profile matched a plain ORU^R01")
	}

	for _, sender := range []MessageIdentity{
		{SendingApplication: "RIS", SendingFacility: "WOODBINE", Type: "ORU", TriggerEvent: "R01", Version: "2.5"},
		{SendingApplication: "PACS", SendingFacility: "RIVERSIDE_IMAGING", Type: "ORU", TriggerEvent: "R01", Version: "2.5"},
		{SendingApplication: "ANYTHING", SendingFacility: "UNSEEN_PROVIDER", Type: "ORU", TriggerEvent: "R01", Version: "9.9"},
	} {
		got := reg.Lookup(sender)
		if got == nil || got.Name != want.Name {
			t.Errorf("sender %s/%s v%s selected %v, want %q — MSH-3, MSH-4 and MSH-12 must not affect selection",
				sender.SendingApplication, sender.SendingFacility, sender.Version, got, want.Name)
		}
	}
}

// TestSpecificTriggerBeatsFamily: "ORU^R01" is a stronger claim than "ORU", and
// that is the only axis of specificity left.
func TestSpecificTriggerBeatsFamily(t *testing.T) {
	dir := t.TempDir()
	copyProfile(t, filepath.Join(profileDir, "oru-r01.yaml"), dir)
	writeFile(t, filepath.Join(dir, "oru-family.yaml"), `
profile: oru-any-trigger
description: catch-all for ORU trigger events without a profile of their own
match: { message_type: [ORU] }
segments:
  - id: MSH
    min: 1
    required_fields: [{ field: 10, name: message control ID }]
mapping:
  control_id:          { segment: MSH, field: 10 }
  sending_facility:    { segment: MSH, field: 4 }
  sending_application: { segment: MSH, field: 3 }
`)

	reg, err := LoadRegistry(dir)
	if err != nil {
		t.Fatalf("loading: %v", err)
	}

	if p := reg.Lookup(MessageIdentity{Type: "ORU", TriggerEvent: "R01"}); p == nil || p.Name != "oru-r01" {
		t.Errorf("ORU^R01 selected %v, want the specific profile", p)
	}
	if p := reg.Lookup(MessageIdentity{Type: "ORU", TriggerEvent: "R30"}); p == nil || p.Name != "oru-any-trigger" {
		t.Errorf("ORU^R30 selected %v, want the family profile", p)
	}
}

// TestDuplicateMessageTypeRejected: with MSH-9 as the only criterion, two
// profiles claiming the same pattern would be resolved by an alphabetical
// tie-break — a silent and surprising winner.
func TestDuplicateMessageTypeRejected(t *testing.T) {
	dir := t.TempDir()
	copyProfileAs(t, filepath.Join(profileDir, "oru-r01.yaml"), filepath.Join(dir, "a.yaml"))

	body, err := os.ReadFile(filepath.Join(profileDir, "oru-r01.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	// Same MSH-9 pattern, different profile name — so only the pattern clashes.
	writeFile(t, filepath.Join(dir, "b.yaml"),
		strings.Replace(string(body), "profile: oru-r01", "profile: oru-r01-copy", 1))

	_, err = LoadRegistry(dir)
	if err == nil || !strings.Contains(err.Error(), "already claimed by") {
		t.Fatalf("expected a duplicate message-type error, got %v", err)
	}
}

// TestLookupSelectsByMessageType covers routing across a range of senders.
func TestLookupSelectsByMessageType(t *testing.T) {
	reg := loadShipped(t)

	cases := []struct {
		name string
		id   MessageIdentity
		want string
	}{
		{
			name: "Woodbine's ORU^R01",
			id:   MessageIdentity{SendingFacility: "WOODBINE", SendingApplication: "RIS", Type: "ORU", TriggerEvent: "R01", Version: "2.5"},
			want: "oru-r01",
		},
		{
			name: "case-insensitive trigger match",
			id:   MessageIdentity{SendingFacility: "riverside", SendingApplication: "pacs", Type: "oru", TriggerEvent: "r01"},
			want: "oru-r01",
		},
		{
			name: "an unknown provider gets the same rulebook",
			id:   MessageIdentity{SendingFacility: "RIVERSIDE_IMAGING", SendingApplication: "PACS", Type: "ORU", TriggerEvent: "R01", Version: "2.5"},
			want: "oru-r01",
		},
		{
			// Version is not a selection criterion. A provider upgrading to 2.7
			// keeps the same rulebook rather than silently losing validation.
			name: "version does not affect selection",
			id:   MessageIdentity{SendingFacility: "WOODBINE", SendingApplication: "RIS", Type: "ORU", TriggerEvent: "R01", Version: "2.7"},
			want: "oru-r01",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := reg.Lookup(tc.id)
			if p == nil {
				t.Fatalf("no profile matched %+v", tc.id)
			}
			if p.Name != tc.want {
				t.Errorf("selected %q, want %q", p.Name, tc.want)
			}
		})
	}
}

// TestNoProfileMeansUnsupported: an ADT is valid HL7 with no rulebook here.
func TestNoProfileMeansUnsupported(t *testing.T) {
	_, err := loadShipped(t).Parse(readSample(t, "08_adt_wrong_type.hl7"))

	var ut *UnsupportedTypeError
	if !errors.As(err, &ut) {
		t.Fatalf("want UnsupportedTypeError, got %v", err)
	}
	if ut.MessageType != "ADT" || ut.TriggerEvent != "A01" {
		t.Errorf("got %s^%s, want ADT^A01", ut.MessageType, ut.TriggerEvent)
	}
}

// TestNewMessageTypeNeedsOnlyAFile is the claim the whole design rests on.
//
// The same ADT that the shipped configuration reports as unsupported parses
// cleanly once a profile for it exists — with no change to any Go file. This is
// what "onboarding a provider is a file drop" actually means, and it is the
// thing to demonstrate if asked to extend this live.
func TestNewMessageTypeNeedsOnlyAFile(t *testing.T) {
	adt := readSample(t, "08_adt_wrong_type.hl7")

	// Before: no rulebook.
	var ut *UnsupportedTypeError
	if _, err := loadShipped(t).Parse(adt); !errors.As(err, &ut) {
		t.Fatalf("expected the shipped config to report ADT as unsupported, got %v", err)
	}

	// Drop one file into a profile directory. No recompilation, no code change.
	dir := t.TempDir()
	copyProfile(t, filepath.Join(profileDir, "oru-r01.yaml"), dir)
	writeFile(t, filepath.Join(dir, "adt-a01.yaml"), `
profile: adt-a01
description: Patient admissions, added without touching Go.
match:
  message_type: [ADT^A01]
segments:
  - id: MSH
    min: 1
    max: 1
    required_fields:
      - { field: 9,  name: message type }
      - { field: 10, name: message control ID }
  - id: EVN
    min: 1
    required_fields:
      - { field: 1, name: event type code }
  - id: PID
    min: 1
    required_fields:
      - { field: 3, name: patient identifier list }
  - id: PV1
    min: 1
    required_fields:
      - { field: 2, name: patient class }
mapping:
  control_id:          { segment: MSH, field: 10 }
  sending_facility:    { segment: MSH, field: 4 }
  sending_application: { segment: MSH, field: 3 }
  message_datetime:    { segment: MSH, field: 7 }
  version:             { segment: MSH, field: 12, component: 1 }
  patient_identifier:  { segment: PID, field: 3, component: 1 }
  patient_family_name: { segment: PID, field: 5, component: 1 }
  patient_given_name:  { segment: PID, field: 5, component: 2 }
  patient_dob:         { segment: PID, field: 7 }
  patient_sex:         { segment: PID, field: 8 }
`)

	reg, err := LoadRegistry(dir)
	if err != nil {
		t.Fatalf("loading extended profiles: %v", err)
	}

	msg, err := reg.Parse(adt)
	if err != nil {
		t.Fatalf("ADT should now parse, got: %v", err)
	}
	if msg.ProfileName != "adt-a01" {
		t.Errorf("profile = %q, want adt-a01", msg.ProfileName)
	}
	if msg.ControlID != "MSG00200" {
		t.Errorf("control id = %q, want MSG00200", msg.ControlID)
	}
	if msg.PatientFamilyName != "LEE" || msg.PatientGivenName != "MICHAEL" {
		t.Errorf("patient = %q^%q, want LEE^MICHAEL", msg.PatientFamilyName, msg.PatientGivenName)
	}
	// An ADT carries no observations, and the profile declares no order
	// mapping at all. The message model has to tolerate that rather than
	// assuming every message is a result.
	if len(msg.Orders) != 0 {
		t.Errorf("orders = %d, want 0", len(msg.Orders))
	}
}

// TestBadProfilesAreRejectedAtLoad. A profile that is quietly wrong is worse
// than one that is missing: the service would start, accept messages, and write
// rows with empty patient names. Every case here is a mistake someone typing
// YAML will make eventually.
func TestBadProfilesAreRejectedAtLoad(t *testing.T) {
	cases := []struct {
		name, yaml, wantErr string
	}{
		{
			name:    "unknown key",
			wantErr: "patient_famliy_name",
			yaml: `
profile: typo
description: has a misspelled mapping key
match: { message_type: [ORU^R01] }
segments:
  - id: MSH
    min: 1
    required_fields: [{ field: 10, name: message control ID }]
mapping:
  control_id:          { segment: MSH, field: 10 }
  sending_facility:    { segment: MSH, field: 4 }
  sending_application: { segment: MSH, field: 3 }
  patient_famliy_name: { segment: MSH, field: 5 }
`,
		},
		{
			name:    "mapping points at an undeclared segment",
			wantErr: "does not declare",
			yaml: `
profile: dangling
description: maps a field out of a segment it never declares
match: { message_type: [ORU^R01] }
segments:
  - id: MSH
    min: 1
    required_fields: [{ field: 10, name: message control ID }]
mapping:
  control_id:          { segment: MSH, field: 10 }
  sending_facility:    { segment: MSH, field: 4 }
  sending_application: { segment: MSH, field: 3 }
  patient_family_name: { segment: PID, field: 5, component: 1 }
`,
		},
		{
			name:    "required field with no name",
			wantErr: "has no name",
			yaml: `
profile: nameless
description: a required field nobody can read in the dead letter queue
match: { message_type: [ORU^R01] }
segments:
  - id: MSH
    min: 1
    required_fields: [{ field: 10 }]
mapping:
  control_id:          { segment: MSH, field: 10 }
  sending_facility:    { segment: MSH, field: 4 }
  sending_application: { segment: MSH, field: 3 }
`,
		},
		{
			// MSH-3 is part of the dedup key now, so omitting it silently
			// narrows identity and lets two applications in one facility
			// supersede each other.
			name:    "missing sending_application mapping",
			wantErr: "sending_application is required",
			yaml: `
profile: narrow-key
description: maps facility and control id but not the sending application
match: { message_type: [ORU^R01] }
segments:
  - id: MSH
    min: 1
    required_fields: [{ field: 10, name: message control ID }]
mapping:
  control_id:       { segment: MSH, field: 10 }
  sending_facility: { segment: MSH, field: 4 }
`,
		},
		{
			name:    "no message_type",
			wantErr: "match.message_type",
			yaml: `
profile: matches-everything
description: would apply to every message that reached it
match: {}
segments:
  - id: MSH
    min: 1
    required_fields: [{ field: 10, name: message control ID }]
mapping:
  control_id:          { segment: MSH, field: 10 }
  sending_facility:    { segment: MSH, field: 4 }
  sending_application: { segment: MSH, field: 3 }
`,
		},
		{
			name:    "missing identity mapping",
			wantErr: "sending_application is required",
			yaml: `
profile: unattributable
description: records that could never be deduplicated or traced
match: { message_type: [ORU^R01] }
segments:
  - id: MSH
    min: 1
    required_fields: [{ field: 10, name: message control ID }]
mapping:
  control_id: { segment: MSH, field: 10 }
`,
		},
		{
			name:    "min above max",
			wantErr: "above max",
			yaml: `
profile: impossible
description: a cardinality no message can satisfy
match: { message_type: [ORU^R01] }
segments:
  - id: MSH
    min: 2
    max: 1
    required_fields: [{ field: 10, name: message control ID }]
mapping:
  control_id:          { segment: MSH, field: 10 }
  sending_facility:    { segment: MSH, field: 4 }
  sending_application: { segment: MSH, field: 3 }
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "bad.yaml"), tc.yaml)

			_, err := LoadRegistry(dir)
			if err == nil {
				t.Fatal("expected loading to fail")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error %q does not mention %q", err, tc.wantErr)
			}
		})
	}
}

// TestEmptyProfileDirectoryFailsLoudly: a receiver with no rulebook would
// dead-letter everything. It should refuse to start instead.
func TestEmptyProfileDirectoryFailsLoudly(t *testing.T) {
	if _, err := LoadRegistry(t.TempDir()); err == nil {
		t.Fatal("expected an empty profile directory to be an error")
	}
	if _, err := LoadRegistry(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("expected a missing profile directory to be an error")
	}
}

// TestDuplicateProfileNamesRejected: two files claiming the same name means one
// silently shadows the other depending on directory order.
func TestDuplicateProfileNamesRejected(t *testing.T) {
	dir := t.TempDir()
	copyProfileAs(t, filepath.Join(profileDir, "oru-r01.yaml"), filepath.Join(dir, "a.yaml"))
	copyProfileAs(t, filepath.Join(profileDir, "oru-r01.yaml"), filepath.Join(dir, "b.yaml"))

	_, err := LoadRegistry(dir)
	if err == nil || !strings.Contains(err.Error(), "already defined") {
		t.Fatalf("expected a duplicate-name error, got %v", err)
	}
}

func copyProfile(t *testing.T, src, destDir string) {
	t.Helper()
	copyProfileAs(t, src, filepath.Join(destDir, filepath.Base(src)))
}

func copyProfileAs(t *testing.T, src, dest string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("reading %s: %v", src, err)
	}
	writeFile(t, dest, string(b))
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}
