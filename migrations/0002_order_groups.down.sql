-- Reverses 0002_order_groups.up.sql. Lossy for any message that ended up with
-- more than one order: only the first order (seq = 1) survives the downgrade,
-- since the pre-migration schema had nowhere to put a second one. That is the
-- same limitation the up migration exists to remove, working in reverse.

ALTER TABLE messages RENAME TO messages_new;
DROP INDEX idx_messages_current;
DROP INDEX idx_messages_patient;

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

INSERT INTO messages (
    id, raw_message_id, message_control_id, sending_application, sending_facility,
    receiving_application, receiving_facility, message_datetime, message_type,
    trigger_event, hl7_version, patient_identifier, patient_id_authority,
    patient_family_name, patient_given_name, patient_middle_name, patient_dob,
    patient_sex, placer_order_number, filler_order_number, service_code,
    service_text, observation_datetime, report_text, result_status,
    version, received_at, superseded_at, superseded_by_id
)
SELECT
    m.id, m.raw_message_id, m.message_control_id, m.sending_application, m.sending_facility,
    m.receiving_application, m.receiving_facility, m.message_datetime, m.message_type,
    m.trigger_event, m.hl7_version, m.patient_identifier, m.patient_id_authority,
    m.patient_family_name, m.patient_given_name, m.patient_middle_name, m.patient_dob,
    m.patient_sex, o.placer_order_number, o.filler_order_number, o.service_code,
    o.service_text, o.observation_datetime, o.report_text, o.result_status,
    m.version, m.received_at, m.superseded_at, m.superseded_by_id
FROM messages_new m
LEFT JOIN orders o ON o.message_id = m.id AND o.seq = 1;

CREATE UNIQUE INDEX idx_messages_current
    ON messages(sending_application, sending_facility, message_control_id)
    WHERE superseded_at IS NULL;
CREATE INDEX idx_messages_patient ON messages(patient_identifier);

ALTER TABLE observations RENAME TO observations_new;
DROP INDEX idx_obs_order;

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

-- Only observations belonging to the first order (seq = 1) survive.
INSERT INTO observations (
    id, message_id, set_id, value_type, observation_code, observation_text,
    value, result_status
)
SELECT ob.id, ord.message_id, ob.set_id, ob.value_type, ob.observation_code,
       ob.observation_text, ob.value, ob.result_status
  FROM observations_new ob
  JOIN orders ord ON ord.id = ob.order_id
 WHERE ord.seq = 1;

DROP TABLE observations_new;
DROP TABLE orders;
DROP TABLE messages_new;
