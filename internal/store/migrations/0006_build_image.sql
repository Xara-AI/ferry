-- v0.2 item 5: with isolated builds, a project picks the image its build
-- runs in ('' = the default image from ferry.yaml).

ALTER TABLE projects ADD COLUMN build_image TEXT NOT NULL DEFAULT '';
