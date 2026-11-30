-- +goose Up
-- Every user has a role: an owner has full control, a viewer reads only. Existing users keep full control.
ALTER TABLE users ADD COLUMN role text NOT NULL DEFAULT 'owner' CHECK (role IN ('owner', 'viewer'));

-- +goose Down
-- Viewer accounts do not exist before this migration, and without the column they would become owners, so they are removed
-- (their sessions go with them through the foreign key).
DELETE FROM users WHERE role = 'viewer';
ALTER TABLE users DROP COLUMN role;
