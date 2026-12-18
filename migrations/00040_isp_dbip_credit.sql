-- +goose Up
-- DB-IP credit marker. A credit is valid only while dbip_credited_at = updated_at.
-- An older image rewrites organisation/name with updated_at=now() and knows no credit
-- column, so any such write leaves the marker stale without needing to touch it.
ALTER TABLE isps ADD COLUMN dbip_credited_at timestamptz;

-- +goose Down
ALTER TABLE isps DROP COLUMN dbip_credited_at;
