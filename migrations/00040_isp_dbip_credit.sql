-- +goose Up
-- Records whether DB-IP supplied an ISP's ASN or organisation, for attribution.
ALTER TABLE isps ADD COLUMN dbip_credit boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE isps DROP COLUMN dbip_credit;
