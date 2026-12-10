-- v0.2 item 1: a project can be paused. A paused project creates no new
-- deployments, and queued ones fail when they would leave the queue.

ALTER TABLE projects ADD COLUMN paused        INTEGER NOT NULL DEFAULT 0;
ALTER TABLE projects ADD COLUMN paused_reason TEXT    NOT NULL DEFAULT '';
