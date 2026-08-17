package hl7

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Registry is the set of loaded conformance profiles, and the thing that turns
// bytes into a Message.
//
// Deliberately NOT embedded in the binary. Profiles are operational
// configuration — the point is that a new provider or a new message type is a
// file drop and a restart, not a rebuild. A binary with the rules compiled in
// would quietly defeat that.
type Registry struct {
	profiles []*Profile
}

// LoadRegistry reads every *.yaml file in dir.
//
// Fails loudly on an empty or missing directory. A receiver with no conformance
// profiles would accept nothing and dead-letter everything, and it should say so
// at startup rather than at 3am when the first message arrives.
func LoadRegistry(dir string) (*Registry, error) {
	paths, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil {
		return nil, fmt.Errorf("scanning profile directory %s: %w", dir, err)
	}
	more, err := filepath.Glob(filepath.Join(dir, "*.yml"))
	if err != nil {
		return nil, fmt.Errorf("scanning profile directory %s: %w", dir, err)
	}
	paths = append(paths, more...)
	sort.Strings(paths)

	if len(paths) == 0 {
		return nil, fmt.Errorf("no conformance profiles found in %s; the receiver cannot process any message type without at least one", dir)
	}

	reg := &Registry{}
	names := map[string]string{}
	patterns := map[string]string{}

	for _, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", path, err)
		}

		var p Profile
		dec := yaml.NewDecoder(newReader(body))
		// Unknown keys are typos, not extensions. Silently ignoring
		// "patient_famliy_name" would produce rows with empty names and no
		// error anywhere.
		dec.KnownFields(true)
		if err := dec.Decode(&p); err != nil {
			return nil, fmt.Errorf("parsing %s: %w", path, err)
		}

		p.source = filepath.Base(path)
		if err := p.Validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", p.source, err)
		}
		if prev, dup := names[p.Name]; dup {
			return nil, fmt.Errorf("%s: profile name %q is already defined in %s", p.source, p.Name, prev)
		}
		names[p.Name] = p.source

		// MSH-9 is the only selection criterion, so two profiles claiming the
		// same pattern is an ambiguity that would otherwise be settled by
		// alphabetical tie-break — a silent, surprising winner. "ORU" and
		// "ORU^R01" are allowed to coexist: that is a general rulebook plus a
		// specific one, and the specific one wins by design.
		for _, mt := range p.Match.MessageType {
			key := strings.ToUpper(strings.TrimSpace(mt))
			if prev, dup := patterns[key]; dup {
				return nil, fmt.Errorf("%s: message type %q is already claimed by %s; MSH-9 is the only selection criterion, so exactly one profile may claim a pattern",
					p.source, mt, prev)
			}
			patterns[key] = p.source
		}

		reg.profiles = append(reg.profiles, &p)
	}
	return reg, nil
}

// Profiles returns the loaded profiles, for startup logging and diagnostics.
func (r *Registry) Profiles() []*Profile { return r.profiles }

// Lookup returns the most specific profile applicable to a message, or nil.
//
// Selection is on MSH-9 alone, so specificity means one thing: a profile
// claiming "ORU^R01" beats one claiming "ORU". Ties break on name so the choice
// is deterministic across restarts, though the loader rejects the duplicate
// patterns that would make a tie possible in the first place.
func (r *Registry) Lookup(id MessageIdentity) *Profile {
	var best *Profile
	bestScore := 0
	for _, p := range r.profiles {
		ok, score := p.matches(id)
		if !ok {
			continue
		}
		if score > bestScore || (score == bestScore && best != nil && p.Name < best.Name) {
			best, bestScore = p, score
		}
	}
	return best
}

// routingFields are the fields required to select a profile at all. They are
// enforced in Go rather than in a profile for the obvious reason: without them
// there is no profile to enforce anything with.
var routingFields = []FieldSpec{
	{Field: 1, Name: "field separator"},
	{Field: 2, Name: "encoding characters"},
	{Field: 9, Name: "message type"},
	{Field: 10, Name: "message control ID"},
}

// Parse turns raw ER7 bytes into a Message using the applicable profile.
//
// Returns *RejectError when the payload cannot become a message, and
// *UnsupportedTypeError when no profile covers it. What each outcome means over
// the wire is policy and lives in internal/ingest.
func (r *Registry) Parse(raw []byte) (*Message, error) {
	segments, err := segmentsOf(raw)
	if err != nil {
		return nil, err
	}
	msh := segments[0]

	// Two messages concatenated into one payload. Checked before anything else,
	// because "there are two messages here" explains every downstream oddity,
	// and reporting the second message's fields as violations of the first
	// would be actively misleading.
	if n := count(segments, "MSH"); n > 1 {
		return nil, &RejectError{
			Reason:  ReasonMultipleMSH,
			Summary: fmt.Sprintf("payload contains %d MSH segments; expected exactly 1", n),
		}
	}

	// Routing check. If we cannot read the type and control ID we cannot choose
	// a profile, and validating against a profile we guessed at would report
	// violations of rules this sender never agreed to.
	var routing []Violation
	for _, f := range routingFields {
		if !msh.Present(f.Field) {
			routing = append(routing, Violation{
				Kind: ViolationMissingField, Segment: "MSH", Occurrence: 1,
				Field: f.Field, FieldName: f.Name,
			})
		}
	}
	if len(routing) > 0 {
		return nil, &RejectError{
			Reason:          ReasonMissingField,
			Violations:      routing,
			LikelyTruncated: inferTruncated(segments, routing, "MSH"),
			Note: "no conformance profile could be selected, so only the fields " +
				"needed for routing were checked",
		}
	}

	// MSH-9 alone selects the profile. MSH-3 and MSH-4 are read here for the
	// identity key — (MSH-3, MSH-4, MSH-10) — and for attributing dead letters,
	// never to decide which rules apply: they are populated by the sender, and a
	// sender should not get to choose the rulebook they are judged by.
	id := MessageIdentity{
		SendingApplication: msh.Text(3),
		SendingFacility:    msh.Text(4),
		Type:               msh.Component(9, 1),
		TriggerEvent:       msh.Component(9, 2),
		Version:            msh.Component(12, 1),
	}

	profile := r.Lookup(id)
	if profile == nil {
		// Valid HL7 that no loaded profile covers. Not a failure — supporting it
		// is a new file in config/profiles, not a code change.
		return nil, &UnsupportedTypeError{
			MessageType:  id.Type,
			TriggerEvent: id.TriggerEvent,
			ControlID:    msh.Text(10),
			Facility:     id.SendingFacility,
		}
	}

	if violations := profile.validate(segments); len(violations) > 0 {
		return nil, &RejectError{
			Reason:          reasonFor(violations),
			Violations:      violations,
			LikelyTruncated: inferTruncated(segments, violations, profile.lastSegmentID()),
			Profile:         profile.Name,
		}
	}

	msg := profile.build(segments)

	// The profile's segment rules only ever require a field be *present*
	// (profile.validate, above); nothing stops it from being present and
	// empty. (MSH-3, MSH-4, MSH-10) is the deduplication key, so a message
	// that resolves any part of it to "" is not a message with a blank
	// field — it is a message that collapses onto the identity of every
	// other message with the same hole, and starts superseding them.
	if violations := identityViolations(profile, msg); len(violations) > 0 {
		return nil, &RejectError{
			Reason:     ReasonEmptyIdentity,
			Violations: violations,
			Profile:    profile.Name,
		}
	}

	return msg, nil
}
