// Package store owns persistence.
//
// Design note: payloads are stored as raw BLOBs, never as Go strings. HL7 v2
// segment terminators are \r and MSH-18 (character set) is empty in every
// sample we have, so we keep the exact bytes and let the parser decide how to
// read them. Every payload is stored — accepted, dead-lettered or unsupported —
// because the raw bytes are the only thing that lets us reprocess after a
// parser fix or answer "what exactly did they send us" three months later.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/golang-migrate/migrate/v4"
	migratesqlite3 "github.com/golang-migrate/migrate/v4/database/sqlite3"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	_ "github.com/mattn/go-sqlite3"

	"github.com/martinkinghello/hl7-server/internal/hl7"
	"github.com/martinkinghello/hl7-server/migrations"
)

// Outcome records what happened to a payload. Persisted on raw_messages.
const (
	OutcomeAccepted    = "accepted"      // parsed and stored as a report
	OutcomeDeadLetter  = "dead_lettered" // could not be parsed; retry cannot help
	OutcomeUnsupported = "unsupported"   // valid HL7, not a type we handle
)

// Audit actions. PHI never appears in audit rows — only identifiers.
const (
	ActionIngestAccepted    = "ingest.accepted"
	ActionIngestSuperseded  = "ingest.superseded"
	ActionIngestDeadLetter  = "ingest.dead_lettered"
	ActionIngestUnsupported = "ingest.unsupported"
	ActionReadMessage       = "read.message"
	ActionReadRaw           = "read.raw"
	ActionListMessages      = "list.messages"
	ActionListDeadLetters   = "list.dead_letters"
)

// Store is a thin wrapper over the SQLite handle.
type Store struct{ db *sql.DB }

// RawMessage is one payload exactly as it arrived.
type RawMessage struct {
	ID          int64     `json:"id"`
	ReceivedAt  time.Time `json:"received_at"`
	RemoteAddr  string    `json:"remote_addr"`
	ContentType string    `json:"content_type"`
	ByteLen     int64     `json:"byte_len"`
	SHA256      string    `json:"sha256"`
	Body        []byte    `json:"-"`
	Outcome     string    `json:"outcome"`
}

// StoredMessage is the PATIENT_RESULT-level header of a parsed report as
// persisted — the MSH and PID fields shared by every order the message
// carries. Order-level and report fields (service code, report text, result
// status) live on StoredOrder, not here: a message can carry more than one
// order, so there is no single "the" report text to put on this struct.
type StoredMessage struct {
	ID                 int64      `json:"id"`
	RawMessageID       int64      `json:"raw_message_id"`
	ControlID          string     `json:"message_control_id"`
	SendingFacility    string     `json:"sending_facility"`
	SendingApplication string     `json:"sending_application"`
	MessageDateTime    string     `json:"message_datetime"`
	MessageType        string     `json:"message_type"`
	TriggerEvent       string     `json:"trigger_event"`
	HL7Version         string     `json:"hl7_version"`
	PatientIdentifier  string     `json:"patient_identifier"`
	PatientIDAuthority string     `json:"patient_id_authority"`
	PatientFamilyName  string     `json:"patient_family_name"`
	PatientGivenName   string     `json:"patient_given_name"`
	PatientMiddleName  string     `json:"patient_middle_name"`
	PatientDOB         string     `json:"patient_dob"`
	PatientSex         string     `json:"patient_sex"`
	Version            int        `json:"version"`
	ReceivedAt         time.Time  `json:"received_at"`
	SupersededAt       *time.Time `json:"superseded_at,omitempty"`
}

// StoredOrder is one ORDER_OBSERVATION group as persisted: an order and the
// results reported against it.
type StoredOrder struct {
	ID                  int64             `json:"id"`
	Seq                 int               `json:"seq"`
	PlacerOrderNumber   string            `json:"placer_order_number"`
	FillerOrderNumber   string            `json:"filler_order_number"`
	ServiceCode         string            `json:"service_code"`
	ServiceText         string            `json:"service_text"`
	ObservationDateTime string            `json:"observation_datetime"`
	ReportText          string            `json:"report_text"`
	ResultStatus        string            `json:"result_status"`
	Observations        []hl7.Observation `json:"observations"`
}

// DeadLetter is one rejected payload with its reason.
type DeadLetter struct {
	ID           int64     `json:"id"`
	RawMessageID int64     `json:"raw_message_id"`
	ReceivedAt   time.Time `json:"received_at"`
	ReasonCode   string    `json:"reason_code"`
	ReasonDetail string    `json:"reason_detail"`
	// LikelyTruncated is an inference about cause, not a rule that was broken.
	// Kept in its own column so it can be counted and alerted on separately: a
	// spike in truncation is a transmission problem on the sender's side, while
	// a spike in field violations is a mapping problem. Different people fix them.
	LikelyTruncated bool   `json:"likely_truncated"`
	SendingFacility string `json:"sending_facility,omitempty"`
	ControlID       string `json:"message_control_id,omitempty"`
}

// DeadLetterInput is what the ingest policy hands the store when it rejects a
// payload. A struct rather than seven positional strings, because six of them
// were the same type and the next person to add one would not notice.
type DeadLetterInput struct {
	ReasonCode      string
	ReasonDetail    string
	LikelyTruncated bool
	SendingFacility string
	ControlID       string
	Actor           string
}

// Open connects to SQLite at path and applies the schema.
func Open(path string) (*Store, error) {
	// WAL so a reader never blocks the writer; busy_timeout so a concurrent
	// writer waits instead of failing instantly.
	dsn := fmt.Sprintf(
		"file:%s?_busy_timeout=5000&_journal_mode=WAL&_foreign_keys=on&_synchronous=NORMAL",
		path,
	)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening sqlite: %w", err)
	}

	// SQLite takes a single write lock; letting the pool open several
	// connections converts that into spurious SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("pinging sqlite: %w", err)
	}
	if err := migrateUp(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("running migrations: %w", err)
	}
	return &Store{db: db}, nil
}

// migrateUp applies any pending schema migrations, embedded at build time
// from migrations/*.sql. Using the caller's *sql.DB (rather than a second
// connection built from a DSN string) keeps the migration run under the same
// SQLite pragmas — busy_timeout, WAL, foreign keys — set when db was opened.
func migrateUp(db *sql.DB) error {
	src, err := iofs.New(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("loading embedded migrations: %w", err)
	}
	driver, err := migratesqlite3.WithInstance(db, &migratesqlite3.Config{})
	if err != nil {
		return fmt.Errorf("creating migration driver: %w", err)
	}
	m, err := migrate.NewWithInstance("iofs", src, "sqlite3", driver)
	if err != nil {
		return fmt.Errorf("initializing migrator: %w", err)
	}
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return err
	}
	return nil
}

// Close releases the database handle.
func (s *Store) Close() error { return s.db.Close() }

// SaveResult reports what a successful ingest did.
type SaveResult struct {
	RawID        int64
	MessageID    int64
	Version      int
	SupersededID int64 // non-zero when this replaced an earlier version
}

// SaveAccepted persists a parsed message, superseding any current version with
// the same identity — (MSH-3, MSH-4, MSH-10).
//
// Last-write-wins, but non-destructively: the previous row is marked superseded
// and keeps all its data. A benign network retry and a genuine amended report
// are indistinguishable at MSH-10 alone, so overwriting in place would let a
// truncated resend silently clobber a good report with no way back. Keeping the
// old version costs a row and removes that whole class of incident.
func (s *Store) SaveAccepted(ctx context.Context, raw RawMessage, m *hl7.Message, actor string) (SaveResult, error) {
	var res SaveResult

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rawID, err := insertRaw(ctx, tx, raw, OutcomeAccepted)
	if err != nil {
		return res, err
	}
	res.RawID = rawID

	// Find the current version, if any.
	var prevID int64
	var prevVersion int
	err = tx.QueryRowContext(ctx,
		`SELECT id, version FROM messages
		  WHERE sending_application = ? AND sending_facility = ?
		    AND message_control_id = ? AND superseded_at IS NULL`,
		m.SendingApplication, m.SendingFacility, m.ControlID).Scan(&prevID, &prevVersion)
	if err != nil && err != sql.ErrNoRows {
		return res, fmt.Errorf("looking up current version: %w", err)
	}

	res.Version = prevVersion + 1
	now := raw.ReceivedAt.UTC().Format(time.RFC3339Nano)

	// Clear the old row out of the partial unique index *before* inserting the
	// new one, or the insert violates it.
	if prevID != 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE messages SET superseded_at = ? WHERE id = ?`, now, prevID); err != nil {
			return res, fmt.Errorf("superseding previous version: %w", err)
		}
		res.SupersededID = prevID
	}

	msgRes, err := tx.ExecContext(ctx,
		`INSERT INTO messages (
			raw_message_id, message_control_id, sending_application, sending_facility,
			receiving_application, receiving_facility, message_datetime, message_type,
			trigger_event, hl7_version, patient_identifier, patient_id_authority,
			patient_family_name, patient_given_name, patient_middle_name, patient_dob,
			patient_sex, version, received_at
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		rawID, m.ControlID, m.SendingApplication, m.SendingFacility,
		m.ReceivingApplication, m.ReceivingFacility, m.MessageDateTime, m.MessageType,
		m.TriggerEvent, m.Version, m.PatientIdentifier, m.PatientIDAuthority,
		m.PatientFamilyName, m.PatientGivenName, m.PatientMiddleName, m.PatientDOB,
		m.PatientSex, res.Version, now)
	if err != nil {
		return res, fmt.Errorf("inserting message: %w", err)
	}
	msgID, err := msgRes.LastInsertId()
	if err != nil {
		return res, err
	}
	res.MessageID = msgID

	if prevID != 0 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE messages SET superseded_by_id = ? WHERE id = ?`, msgID, prevID); err != nil {
			return res, fmt.Errorf("linking superseded version: %w", err)
		}
	}

	// One row per ORDER_OBSERVATION group. A message can carry more than one
	// order — a chest X-ray and a CT reported in the same transmission — and
	// each gets its own report_text and result_status rather than sharing the
	// first order's.
	for i, o := range m.Orders {
		ordRes, err := tx.ExecContext(ctx,
			`INSERT INTO orders (
				message_id, seq, placer_order_number, filler_order_number,
				service_code, service_text, observation_datetime, report_text, result_status
			) VALUES (?,?,?,?,?,?,?,?,?)`,
			msgID, i+1, o.PlacerOrderNumber, o.FillerOrderNumber,
			o.ServiceCode, o.ServiceText, o.ObservationDateTime, o.ReportText(), o.ResultStatus())
		if err != nil {
			return res, fmt.Errorf("inserting order: %w", err)
		}
		orderID, err := ordRes.LastInsertId()
		if err != nil {
			return res, err
		}

		for _, obs := range o.Observations {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO observations
				   (order_id, set_id, value_type, observation_code, observation_text, value, result_status)
				 VALUES (?,?,?,?,?,?,?)`,
				orderID, obs.SetID, obs.ValueType, obs.Code, obs.CodeText, obs.Value, obs.ResultStatus); err != nil {
				return res, fmt.Errorf("inserting observation: %w", err)
			}
		}
	}

	action, detail := ActionIngestAccepted, "control_id="+m.ControlID
	if prevID != 0 {
		action = ActionIngestSuperseded
		detail = fmt.Sprintf("control_id=%s superseded_message_id=%d version=%d",
			m.ControlID, prevID, res.Version)
	}
	if err := writeAudit(ctx, tx, now, action, actor, &rawID, &msgID, detail); err != nil {
		return res, err
	}

	return res, tx.Commit()
}

// SaveDeadLetter persists a payload we refused, with the reason why.
func (s *Store) SaveDeadLetter(ctx context.Context, raw RawMessage, in DeadLetterInput) (SaveResult, error) {
	var res SaveResult

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rawID, err := insertRaw(ctx, tx, raw, OutcomeDeadLetter)
	if err != nil {
		return res, err
	}
	res.RawID = rawID

	now := raw.ReceivedAt.UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO dead_letters
		   (raw_message_id, received_at, reason_code, reason_detail, likely_truncated,
		    sending_facility, message_control_id)
		 VALUES (?,?,?,?,?,?,?)`,
		rawID, now, in.ReasonCode, in.ReasonDetail, in.LikelyTruncated,
		in.SendingFacility, in.ControlID); err != nil {
		return res, fmt.Errorf("inserting dead letter: %w", err)
	}

	if err := writeAudit(ctx, tx, now, ActionIngestDeadLetter, in.Actor, &rawID, nil,
		"reason="+in.ReasonCode); err != nil {
		return res, err
	}
	return res, tx.Commit()
}

// SaveUnsupported persists valid HL7 of a type we do not handle. Not a dead
// letter: nothing is broken, so it does not belong in a queue that means
// "something needs fixing".
func (s *Store) SaveUnsupported(ctx context.Context, raw RawMessage, msgType, controlID, actor string) (SaveResult, error) {
	var res SaveResult

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rawID, err := insertRaw(ctx, tx, raw, OutcomeUnsupported)
	if err != nil {
		return res, err
	}
	res.RawID = rawID

	now := raw.ReceivedAt.UTC().Format(time.RFC3339Nano)
	if err := writeAudit(ctx, tx, now, ActionIngestUnsupported, actor, &rawID, nil,
		"type="+msgType+" control_id="+controlID); err != nil {
		return res, err
	}
	return res, tx.Commit()
}

func insertRaw(ctx context.Context, tx *sql.Tx, m RawMessage, outcome string) (int64, error) {
	res, err := tx.ExecContext(ctx,
		`INSERT INTO raw_messages
		   (received_at, remote_addr, content_type, byte_len, sha256, body, outcome)
		 VALUES (?,?,?,?,?,?,?)`,
		m.ReceivedAt.UTC().Format(time.RFC3339Nano),
		m.RemoteAddr, m.ContentType, m.ByteLen, m.SHA256, m.Body, outcome)
	if err != nil {
		return 0, fmt.Errorf("inserting raw message: %w", err)
	}
	return res.LastInsertId()
}

func writeAudit(ctx context.Context, tx *sql.Tx, at, action, actor string, rawID, msgID *int64, detail string) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO audit_log (at, action, actor, raw_message_id, message_id, detail)
		 VALUES (?,?,?,?,?,?)`,
		at, action, actor, rawID, msgID, detail); err != nil {
		return fmt.Errorf("writing audit row: %w", err)
	}
	return nil
}

// Audit records a read. Called outside the ingest path, so it gets its own
// connection rather than a transaction.
func (s *Store) Audit(ctx context.Context, action, actor, detail string, msgID *int64) {
	_, _ = s.db.ExecContext(ctx,
		`INSERT INTO audit_log (at, action, actor, message_id, detail) VALUES (?,?,?,?,?)`,
		time.Now().UTC().Format(time.RFC3339Nano), action, actor, msgID, detail)
}

const messageColumns = `id, raw_message_id, message_control_id, sending_application,
	sending_facility, message_datetime, message_type, trigger_event, hl7_version,
	patient_identifier, patient_id_authority, patient_family_name, patient_given_name,
	patient_middle_name, patient_dob, patient_sex, version, received_at, superseded_at`

func scanMessage(sc interface{ Scan(...any) error }) (*StoredMessage, error) {
	var m StoredMessage
	var receivedAt string
	var supersededAt sql.NullString
	if err := sc.Scan(&m.ID, &m.RawMessageID, &m.ControlID, &m.SendingApplication,
		&m.SendingFacility, &m.MessageDateTime, &m.MessageType, &m.TriggerEvent, &m.HL7Version,
		&m.PatientIdentifier, &m.PatientIDAuthority, &m.PatientFamilyName, &m.PatientGivenName,
		&m.PatientMiddleName, &m.PatientDOB, &m.PatientSex, &m.Version, &receivedAt, &supersededAt); err != nil {
		return nil, err
	}
	m.ReceivedAt, _ = time.Parse(time.RFC3339Nano, receivedAt)
	if supersededAt.Valid {
		t, _ := time.Parse(time.RFC3339Nano, supersededAt.String)
		m.SupersededAt = &t
	}
	return &m, nil
}

// ListMessages returns current (non-superseded) messages, newest first.
// includeSuperseded returns the full version history as well.
func (s *Store) ListMessages(ctx context.Context, limit int, includeSuperseded bool) ([]StoredMessage, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT ` + messageColumns + ` FROM messages`
	if !includeSuperseded {
		q += ` WHERE superseded_at IS NULL`
	}
	q += ` ORDER BY id DESC LIMIT ?`

	rows, err := s.db.QueryContext(ctx, q, limit)
	if err != nil {
		return nil, fmt.Errorf("listing messages: %w", err)
	}
	defer rows.Close()

	out := make([]StoredMessage, 0, limit)
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning message: %w", err)
		}
		out = append(out, *m)
	}
	return out, rows.Err()
}

// GetMessage returns one parsed message with its orders, each carrying its
// own observations. A message with two orders (a chest X-ray and a CT
// reported together, say) comes back as two StoredOrder entries, not one
// report with the second order's results silently absent.
func (s *Store) GetMessage(ctx context.Context, id int64) (*StoredMessage, []StoredOrder, error) {
	m, err := scanMessage(s.db.QueryRowContext(ctx,
		`SELECT `+messageColumns+` FROM messages WHERE id = ?`, id))
	if err != nil {
		return nil, nil, err
	}

	orderRows, err := s.db.QueryContext(ctx,
		`SELECT id, seq, placer_order_number, filler_order_number, service_code,
		        service_text, observation_datetime, report_text, result_status
		   FROM orders WHERE message_id = ? ORDER BY seq`, id)
	if err != nil {
		return nil, nil, fmt.Errorf("loading orders: %w", err)
	}
	var orders []StoredOrder
	for orderRows.Next() {
		var o StoredOrder
		if err := orderRows.Scan(&o.ID, &o.Seq, &o.PlacerOrderNumber, &o.FillerOrderNumber,
			&o.ServiceCode, &o.ServiceText, &o.ObservationDateTime, &o.ReportText, &o.ResultStatus); err != nil {
			orderRows.Close()
			return nil, nil, fmt.Errorf("scanning order: %w", err)
		}
		orders = append(orders, o)
	}
	if err := orderRows.Close(); err != nil {
		return nil, nil, err
	}
	if err := orderRows.Err(); err != nil {
		return nil, nil, err
	}

	// Loaded per order rather than one message-wide query with an IN clause:
	// the number of orders per message is small, and this keeps each order's
	// observation ordering (set_id, id) scoped to that order alone.
	for i := range orders {
		obsRows, err := s.db.QueryContext(ctx,
			`SELECT set_id, value_type, observation_code, observation_text, value, result_status
			   FROM observations WHERE order_id = ? ORDER BY set_id, id`, orders[i].ID)
		if err != nil {
			return nil, nil, fmt.Errorf("loading observations: %w", err)
		}
		for obsRows.Next() {
			var o hl7.Observation
			if err := obsRows.Scan(&o.SetID, &o.ValueType, &o.Code, &o.CodeText, &o.Value, &o.ResultStatus); err != nil {
				obsRows.Close()
				return nil, nil, fmt.Errorf("scanning observation: %w", err)
			}
			orders[i].Observations = append(orders[i].Observations, o)
		}
		if err := obsRows.Close(); err != nil {
			return nil, nil, err
		}
		if err := obsRows.Err(); err != nil {
			return nil, nil, err
		}
	}

	return m, orders, nil
}

// ListDeadLetters returns rejected payloads, newest first.
func (s *Store) ListDeadLetters(ctx context.Context, limit int) ([]DeadLetter, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, raw_message_id, received_at, reason_code, reason_detail,
		        likely_truncated, sending_facility, message_control_id
		   FROM dead_letters ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("listing dead letters: %w", err)
	}
	defer rows.Close()

	out := make([]DeadLetter, 0, limit)
	for rows.Next() {
		var d DeadLetter
		var ts string
		if err := rows.Scan(&d.ID, &d.RawMessageID, &ts, &d.ReasonCode,
			&d.ReasonDetail, &d.LikelyTruncated, &d.SendingFacility, &d.ControlID); err != nil {
			return nil, fmt.Errorf("scanning dead letter: %w", err)
		}
		d.ReceivedAt, _ = time.Parse(time.RFC3339Nano, ts)
		out = append(out, d)
	}
	return out, rows.Err()
}

// GetRaw returns one stored payload including its bytes.
func (s *Store) GetRaw(ctx context.Context, id int64) (*RawMessage, error) {
	var m RawMessage
	var ts string
	err := s.db.QueryRowContext(ctx,
		`SELECT id, received_at, remote_addr, content_type, byte_len, sha256, body, outcome
		   FROM raw_messages WHERE id = ?`, id).
		Scan(&m.ID, &ts, &m.RemoteAddr, &m.ContentType, &m.ByteLen, &m.SHA256, &m.Body, &m.Outcome)
	if err != nil {
		return nil, err
	}
	m.ReceivedAt, _ = time.Parse(time.RFC3339Nano, ts)
	return &m, nil
}

// CountByOutcome summarises what has been received. Cheap operational view.
func (s *Store) CountByOutcome(ctx context.Context) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT outcome, COUNT(*) FROM raw_messages GROUP BY outcome`)
	if err != nil {
		return nil, fmt.Errorf("counting outcomes: %w", err)
	}
	defer rows.Close()

	out := map[string]int{}
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}
