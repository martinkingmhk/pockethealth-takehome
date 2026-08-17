// Package ingest holds the ingestion policy: what happens to a payload, and
// what we tell the sender about it.
//
// This is deliberately separate from both the parser and the HTTP layer. The
// parser decides what a payload *is*; this package decides what we *do* about
// it; the transport decides how that is expressed over the wire. Keeping the
// policy here means it can be tested against the real sample files with no
// HTTP server involved, and means an MLLP listener would reuse it unchanged.
package ingest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"

	"github.com/martinkinghello/hl7-server/internal/hl7"
	"github.com/martinkinghello/hl7-server/internal/store"
)

// Result is what we did with a payload.
type Result string

const (
	ResultAccepted     Result = "accepted"                 // parsed and stored
	ResultSuperseded   Result = "superseded"               // accepted, replaced an earlier version
	ResultUnsupported  Result = "unsupported_message_type" // valid HL7, not ours
	ResultDeadLettered Result = "dead_lettered"            // could not parse; retry cannot help
)

// Receipt describes the outcome of one ingest.
type Receipt struct {
	Result       Result `json:"result"`
	RawID        int64  `json:"raw_message_id"`
	MessageID    int64  `json:"message_id,omitempty"`
	ControlID    string `json:"message_control_id,omitempty"`
	Version      int    `json:"version,omitempty"`
	SupersededID int64  `json:"superseded_message_id,omitempty"`
	ReasonCode   string `json:"reason_code,omitempty"`
	ReasonDetail string `json:"reason_detail,omitempty"`
	// LikelyTruncated is an inference about cause, surfaced separately from the
	// reason code so nobody mistakes a guess for a rule.
	LikelyTruncated bool `json:"likely_truncated,omitempty"`
	// Profile names the conformance profile that produced this verdict, so the
	// sender can be told which rulebook they were measured against.
	Profile string `json:"profile,omitempty"`
}

// Meta is the transport-supplied context for one payload.
type Meta struct {
	ReceivedAt  time.Time
	RemoteAddr  string
	ContentType string
}

// Service applies the ingestion policy.
type Service struct {
	store    *store.Store
	profiles *hl7.Registry
	log      *slog.Logger
}

// New builds a Service. The registry supplies the conformance profiles, loaded
// from config at startup — this package has no opinion about which fields a
// given provider must send.
func New(st *store.Store, profiles *hl7.Registry, log *slog.Logger) *Service {
	return &Service{store: st, profiles: profiles, log: log}
}

// Ingest takes custody of a payload and decides its fate.
//
// The contract with the caller, and through it with the sending facility:
//
//   - nil error, Result != ResultDeadLettered → we hold the message and
//     processed it. Do not retry.
//   - nil error, Result == ResultDeadLettered → we hold the message, it is
//     permanently unprocessable, and it is in the dead letter queue with a
//     reason. Retrying identical bytes cannot change the answer.
//   - non-nil error → we hold the message. Retrying is the
//     correct remedy.
//
// That three-way split is the whole design: the response tells the sender
// whether a retry can help, not whether we liked the message.
func (s *Service) Ingest(ctx context.Context, payload []byte, meta Meta) (Receipt, error) {
	sum := sha256.Sum256(payload)
	raw := store.RawMessage{
		ReceivedAt:  meta.ReceivedAt,
		RemoteAddr:  meta.RemoteAddr,
		ContentType: meta.ContentType,
		ByteLen:     int64(len(payload)),
		SHA256:      hex.EncodeToString(sum[:]),
		Body:        payload,
	}

	msg, err := s.profiles.Parse(payload)

	switch {
	case err == nil:
		res, serr := s.store.SaveAccepted(ctx, raw, msg, meta.RemoteAddr)
		if serr != nil {
			return Receipt{}, serr
		}
		result := ResultAccepted
		if res.SupersededID != 0 {
			result = ResultSuperseded
			// Worth a warning rather than an info: a repeated control ID is
			// either a retry (harmless) or an amended report (clinically
			// significant), and at MSH-10 alone we cannot tell which. Someone
			// should be able to grep for these.
			s.log.Warn("message superseded an earlier version",
				"control_id", msg.ControlID,
				"profile", msg.ProfileName,
				"sending_facility", msg.SendingFacility,
				"superseded_message_id", res.SupersededID,
				"version", res.Version)
		}
		return Receipt{
			Result:       result,
			RawID:        res.RawID,
			MessageID:    res.MessageID,
			ControlID:    msg.ControlID,
			Version:      res.Version,
			SupersededID: res.SupersededID,
			Profile:      msg.ProfileName,
		}, nil

	default:
		var unsupported *hl7.UnsupportedTypeError
		if errors.As(err, &unsupported) {
			// Valid HL7 we do not handle. Not a failure: their outbound filter
			// may be broad by design. Accepted, stored, and visible in the
			// stats so a genuinely misconfigured filter still surfaces.
			res, serr := s.store.SaveUnsupported(ctx, raw,
				unsupported.MessageType+"^"+unsupported.TriggerEvent,
				unsupported.ControlID, meta.RemoteAddr)
			if serr != nil {
				return Receipt{}, serr
			}
			s.log.Info("unsupported message type accepted",
				"type", unsupported.MessageType,
				"trigger", unsupported.TriggerEvent,
				"control_id", unsupported.ControlID,
				"sending_facility", unsupported.Facility,
				"raw_message_id", res.RawID)
			return Receipt{
				Result:     ResultUnsupported,
				RawID:      res.RawID,
				ControlID:  unsupported.ControlID,
				ReasonCode: "unsupported_message_type",
				ReasonDetail: "message type " + unsupported.MessageType + "^" +
					unsupported.TriggerEvent + " is stored but not processed; no conformance profile covers it. " +
					"Supporting it is a new file in config/profiles, not a code change.",
			}, nil
		}

		var rej *hl7.RejectError
		if !errors.As(err, &rej) {
			// Unclassified rejection. Treat as permanent rather than transient —
			// a parser that fails on a payload will fail on it again — but log
			// loudly, because an unclassified reason is a gap in the parser's own
			// vocabulary rather than a fact about the message.
			s.log.Error("unclassified parse failure", "err", err)
			rej = &hl7.RejectError{Reason: "unclassified", Summary: err.Error()}
		}

		// Best-effort: recover the sender and control ID even from a payload we
		// could not parse, so a dead letter is traceable to a facility without
		// anyone reading raw bytes.
		facility, controlID := hl7.PeekIdentity(payload)

		res, serr := s.store.SaveDeadLetter(ctx, raw, store.DeadLetterInput{
			ReasonCode:      string(rej.Reason),
			ReasonDetail:    rej.Detail(),
			LikelyTruncated: rej.LikelyTruncated,
			SendingFacility: facility,
			ControlID:       controlID,
			Actor:           meta.RemoteAddr,
		})
		if serr != nil {
			return Receipt{}, serr
		}

		// No PHI: a reason code, a facility, a control ID, an id.
		s.log.Warn("message dead-lettered",
			"reason", rej.Reason,
			"detail", rej.Detail(),
			"likely_truncated", rej.LikelyTruncated,
			"sending_facility", facility,
			"control_id", controlID,
			"raw_message_id", res.RawID,
			"bytes", len(payload))

		return Receipt{
			Result:          ResultDeadLettered,
			RawID:           res.RawID,
			ControlID:       controlID,
			ReasonCode:      string(rej.Reason),
			ReasonDetail:    rej.Detail(),
			LikelyTruncated: rej.LikelyTruncated,
			Profile:         rej.Profile,
		}, nil
	}
}
