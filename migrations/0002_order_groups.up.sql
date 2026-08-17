-- Segment groups. Real ORU^R01 nests PATIENT_RESULT / ORDER_OBSERVATION: one
-- message can carry results for more than one order (OBR). Before this
-- migration, order-level fields (placer/filler order number, service
-- code/text, observation datetime, report_text, result_status) lived directly
-- on `messages`, and `observations` linked straight to `message_id` — so a
-- second order's OBX rows had nowhere to go but the first order's report,
-- silently merging two unrelated studies into one. This migration moves
-- those columns to a new `orders` table, one row per OBR, and repoints
-- `observations` at the order it belongs to rather than the message.
--
-- Implementation note: SQLite's ALTER TABLE RENAME TO rewrites REFERENCES
-- clauses in *other* tables' schemas to follow the rename (this is default
-- behaviour since SQLite 3.25, legacy_alter_table off). That is what makes
-- the rename-then-recreate dance below safe to do in dependency order without
-- ever having a live foreign key point at a table mid-drop, which would
-- otherwise cascade-delete data we haven't finished copying out yet.

PRAGMA foreign_keys = ON;

ALTER TABLE messages RENAME TO messages_old;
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
    patient_sex, version, received_at, superseded_at, superseded_by_id
)
SELECT
    id, raw_message_id, message_control_id, sending_application, sending_facility,
    receiving_application, receiving_facility, message_datetime, message_type,
    trigger_event, hl7_version, patient_identifier, patient_id_authority,
    patient_family_name, patient_given_name, patient_middle_name, patient_dob,
    patient_sex, version, received_at, superseded_at, superseded_by_id
FROM messages_old;

CREATE UNIQUE INDEX idx_messages_current
    ON messages(sending_application, sending_facility, message_control_id)
    WHERE superseded_at IS NULL;
CREATE INDEX idx_messages_patient ON messages(patient_identifier);

CREATE TABLE orders (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    message_id            INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
    seq                   INTEGER NOT NULL DEFAULT 1,
    placer_order_number   TEXT    NOT NULL DEFAULT '',
    filler_order_number   TEXT    NOT NULL DEFAULT '',
    service_code          TEXT    NOT NULL DEFAULT '',
    service_text          TEXT    NOT NULL DEFAULT '',
    observation_datetime  TEXT    NOT NULL DEFAULT '',
    report_text           TEXT    NOT NULL DEFAULT '',
    result_status         TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX idx_orders_message ON orders(message_id);

INSERT INTO orders (
    message_id, seq, placer_order_number, filler_order_number, service_code,
    service_text, observation_datetime, report_text, result_status
)
SELECT id, 1, placer_order_number, filler_order_number, service_code,
       service_text, observation_datetime, report_text, result_status
  FROM messages_old;

ALTER TABLE observations RENAME TO observations_old;
DROP INDEX idx_obs_message;

CREATE TABLE observations (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    order_id         INTEGER NOT NULL REFERENCES orders(id) ON DELETE CASCADE,
    set_id           INTEGER NOT NULL DEFAULT 0,
    value_type       TEXT    NOT NULL DEFAULT '',
    observation_code TEXT    NOT NULL DEFAULT '',
    observation_text TEXT    NOT NULL DEFAULT '',
    value            TEXT    NOT NULL DEFAULT '',
    result_status    TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX idx_obs_order ON observations(order_id);

INSERT INTO observations (
    id, order_id, set_id, value_type, observation_code, observation_text,
    value, result_status
)
SELECT o.id, ord.id, o.set_id, o.value_type, o.observation_code,
       o.observation_text, o.value, o.result_status
  FROM observations_old o
  JOIN orders ord ON ord.message_id = o.message_id AND ord.seq = 1;

DROP TABLE observations_old;
DROP TABLE messages_old;
