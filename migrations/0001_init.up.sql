-- Custody log. Every payload that reaches us, verbatim, whatever its fate.
CREATE TABLE raw_messages (
    id           INTEGER PRIMARY KEY AUTOINCREMENT,
    received_at  TEXT    NOT NULL,
    remote_addr  TEXT    NOT NULL DEFAULT '',
    content_type TEXT    NOT NULL DEFAULT '',
    byte_len     INTEGER NOT NULL,
    sha256       TEXT    NOT NULL,
    body         BLOB    NOT NULL,
    outcome      TEXT    NOT NULL
);
CREATE INDEX idx_raw_sha256  ON raw_messages(sha256);
CREATE INDEX idx_raw_outcome ON raw_messages(outcome);

-- Parsed reports. Versioned rather than overwritten: a superseded row keeps its
-- data and gains superseded_at, so last-write-wins never destroys the previous
-- version. The partial unique index is what enforces "one current row per
-- sender per control id" without preventing history from accumulating.
CREATE TABLE messages (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    raw_message_id        INTEGER NOT NULL REFERENCES raw_messages(id),
    message_control_id    TEXT    NOT NULL,
    sending_application   TEXT    NOT NULL DEFAULT '',
    sending_facility      TEXT    NOT NULL DEFAULT '',
    receiving_application TEXT    NOT NULL DEFAULT '',
    receiving_facility    TEXT    NOT NULL DEFAULT '',
    message_datetime      TEXT    NOT NULL DEFAULT '',
    message_type          TEXT    NOT NULL DEFAULT '',
    trigger_event         TEXT    NOT NULL DEFAULT '',
    hl7_version           TEXT    NOT NULL DEFAULT '',
    patient_identifier    TEXT    NOT NULL DEFAULT '',
    patient_id_authority  TEXT    NOT NULL DEFAULT '',
    patient_family_name   TEXT    NOT NULL DEFAULT '',
    patient_given_name    TEXT    NOT NULL DEFAULT '',
    patient_middle_name   TEXT    NOT NULL DEFAULT '',
    patient_dob           TEXT    NOT NULL DEFAULT '',
    patient_sex           TEXT    NOT NULL DEFAULT '',
    placer_order_number   TEXT    NOT NULL DEFAULT '',
    filler_order_number   TEXT    NOT NULL DEFAULT '',
    service_code          TEXT    NOT NULL DEFAULT '',
    service_text          TEXT    NOT NULL DEFAULT '',
    observation_datetime  TEXT    NOT NULL DEFAULT '',
    report_text           TEXT    NOT NULL DEFAULT '',
    result_status         TEXT    NOT NULL DEFAULT '',
    version               INTEGER NOT NULL DEFAULT 1,
    received_at           TEXT    NOT NULL,
    superseded_at         TEXT,
    superseded_by_id      INTEGER REFERENCES messages(id)
);
-- Identity is (MSH-3, MSH-4, MSH-10): sending application, sending facility,
-- message control ID. Facility alone is not enough — a hospital routinely runs
-- more than one sending application (a RIS and a PACS, say) with independent
-- control-ID sequences, so keying on facility would make RIS MSG00001 and PACS
-- MSG00001 collide and silently supersede each other.
CREATE UNIQUE INDEX idx_messages_current
    ON messages(sending_application, sending_facility, message_control_id)
    WHERE superseded_at IS NULL;
CREATE INDEX idx_messages_patient ON messages(patient_identifier);

CREATE TABLE observations (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    message_id       INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    set_id           INTEGER NOT NULL DEFAULT 0,
    value_type       TEXT    NOT NULL DEFAULT '',
    observation_code TEXT    NOT NULL DEFAULT '',
    observation_text TEXT    NOT NULL DEFAULT '',
    value            TEXT    NOT NULL DEFAULT '',
    result_status    TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX idx_obs_message ON observations(message_id);

-- Dead letter queue. Everything we returned 4xx for, with the reason, so a
-- broken feed can be triaged without reading raw bytes.
CREATE TABLE dead_letters (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    raw_message_id     INTEGER NOT NULL REFERENCES raw_messages(id),
    received_at        TEXT    NOT NULL,
    reason_code        TEXT    NOT NULL,
    reason_detail      TEXT    NOT NULL DEFAULT '',
    likely_truncated   INTEGER NOT NULL DEFAULT 0,
    sending_facility   TEXT    NOT NULL DEFAULT '',
    message_control_id TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX idx_dl_reason   ON dead_letters(reason_code);
CREATE INDEX idx_dl_facility ON dead_letters(sending_facility);

-- Audit trail. Maya's one hard PHI requirement is that access is audit-logged.
-- These rows carry identifiers only: never a name, DOB, MRN or report body.
CREATE TABLE audit_log (
    id             INTEGER PRIMARY KEY AUTOINCREMENT,
    at             TEXT    NOT NULL,
    action         TEXT    NOT NULL,
    actor          TEXT    NOT NULL DEFAULT '',
    raw_message_id INTEGER,
    message_id     INTEGER,
    detail         TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX idx_audit_at     ON audit_log(at);
CREATE INDEX idx_audit_action ON audit_log(action);
