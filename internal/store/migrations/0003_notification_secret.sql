-- v0.2 item 2: a notification can carry a signing secret. When set, every
-- delivery has X-Ferry-Signature-256: HMAC-SHA256 of the body.

ALTER TABLE notifications ADD COLUMN secret TEXT NOT NULL DEFAULT '';
