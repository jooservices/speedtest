-- +goose Up
-- Token of the one request in flight for a paced provider; next_request_at is its crash expiry.
ALTER TABLE geo_provider_usage ADD COLUMN lease_token text;
-- Lowest per-minute allowance any source sharing this ledger has used for a paced window.
ALTER TABLE geo_provider_usage ADD COLUMN minute_allowance integer CHECK (minute_allowance > 0);

-- +goose Down
ALTER TABLE geo_provider_usage DROP COLUMN minute_allowance;
ALTER TABLE geo_provider_usage DROP COLUMN lease_token;
