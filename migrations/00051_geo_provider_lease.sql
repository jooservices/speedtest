-- +goose Up
-- Token of the one request in flight for a paced provider; next_request_at is its crash expiry.
ALTER TABLE geo_provider_usage ADD COLUMN lease_token text;

-- +goose Down
ALTER TABLE geo_provider_usage DROP COLUMN lease_token;
