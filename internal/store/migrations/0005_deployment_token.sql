-- v0.2 item 4: a caller can name who a deploy is for (triggered_by); the
-- API token that made the request is kept next to it for the audit trail.

ALTER TABLE deployments ADD COLUMN token TEXT NOT NULL DEFAULT '';
