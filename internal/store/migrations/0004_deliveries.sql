-- v0.2 item 3: durable notification deliveries. Emitting an event inserts
-- one row per matching notification; a background worker sends due rows
-- and retries failures on a schedule. payload holds the exact body, so a
-- retry sends identical bytes. Rows go with their deployment (retention)
-- and with their notification.

CREATE TABLE deliveries (
    id               INTEGER PRIMARY KEY,
    uid              TEXT    NOT NULL UNIQUE,   -- X-Ferry-Delivery, stable across retries
    notification_id  INTEGER NOT NULL REFERENCES notifications(id) ON DELETE CASCADE,
    deployment_id    INTEGER NOT NULL REFERENCES deployments(id) ON DELETE CASCADE,
    event            TEXT    NOT NULL,
    payload          BLOB    NOT NULL,
    status           TEXT    NOT NULL CHECK (status IN ('pending', 'delivered', 'failed')),
    attempts         INTEGER NOT NULL DEFAULT 0,
    next_attempt_at  TEXT,                      -- set while pending
    last_status      INTEGER NOT NULL DEFAULT 0, -- last HTTP status, 0 = none
    last_error       TEXT    NOT NULL DEFAULT '',
    delivered_at     TEXT,
    created_at       TEXT    NOT NULL
);
CREATE INDEX deliveries_due ON deliveries(status, next_attempt_at);
CREATE INDEX deliveries_notification ON deliveries(notification_id, id);
CREATE INDEX deliveries_deployment ON deliveries(deployment_id);
