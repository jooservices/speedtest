package isp

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var uuidPattern = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

const maxASN = 1<<32 - 1

// ErrInvalid reports ASN or organisation input that cannot form an ISP.
var ErrInvalid = errors.New("invalid ISP")

// DB is the subset of pgx pool or transaction used to ensure and link ISPs.
type DB interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

// Entity is a persisted ISP row.
type Entity struct {
	ID           string
	ASN          uint
	Organisation string
	Name         string
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:]), nil
}

func hasIdentity(asn uint, _ string) bool {
	return asn > 0 && asn <= maxASN
}

// Ensure upserts an ISP for the ASN and returns it. Missing organisations use an AS-number fallback.
// It keeps a valid stored DB-IP credit only while organisation and name are unchanged.
func Ensure(ctx context.Context, db DB, asn uint, organisation string) (*Entity, error) {
	return ensure(ctx, db, asn, organisation, nil)
}

// EnsureWithCredit is Ensure that also replaces the DB-IP credit, which records whether
// DB-IP supplied the ASN or organisation. Insert and update write it atomically.
func EnsureWithCredit(ctx context.Context, db DB, asn uint, organisation string, dbipCredit bool) (*Entity, error) {
	return ensure(ctx, db, asn, organisation, &dbipCredit)
}

// ensure stores a credit as dbip_credited_at = updated_at = the transaction's now(). Any
// writer that bumps updated_at without knowing the column (an older image) therefore
// invalidates it. A nil credit renews only a still-valid credit whose organisation and
// name are unchanged; it never revives a stale one. False clears it.
func ensure(ctx context.Context, db DB, asn uint, organisation string, credit *bool) (*Entity, error) {
	organisation = strings.TrimSpace(organisation)
	if !hasIdentity(asn, "") {
		return nil, nil
	}
	if organisation == "" {
		organisation = fmt.Sprintf("AS%d", asn)
	}
	name := NormaliseName(organisation)
	if name == "" {
		name = fmt.Sprintf("AS%d", asn)
	}
	id, err := newID()
	if err != nil {
		return nil, err
	}
	var e Entity
	err = db.QueryRow(ctx, `INSERT INTO isps(id,asn,organisation,name,dbip_credited_at)
		VALUES ($1::uuid,$2,$3,$4,CASE WHEN $5::boolean IS TRUE THEN now() END)
		ON CONFLICT (asn) DO UPDATE SET organisation=EXCLUDED.organisation, name=EXCLUDED.name,
			dbip_credited_at=CASE
				WHEN $5::boolean IS TRUE THEN now()
				WHEN $5::boolean IS NULL AND COALESCE(isps.dbip_credited_at=isps.updated_at,false)
					AND isps.organisation=EXCLUDED.organisation AND isps.name=EXCLUDED.name THEN now()
			END,
			updated_at=now()
		RETURNING id::text, asn, organisation, name`, id, asn, organisation, name, credit).
		Scan(&e.ID, &e.ASN, &e.Organisation, &e.Name)
	return &e, err
}

// LockAddress takes the address lock before any ISP upsert in an ingestion transaction.
func LockAddress(ctx context.Context, db DB, ip string) error {
	_, err := db.Exec(ctx, `SELECT ip FROM ip_addresses WHERE ip=$1::inet FOR NO KEY UPDATE`, ip)
	return err
}

// LinkAddress sets ip_addresses.isp_id for the address when an ISP can be derived.
func LinkAddress(ctx context.Context, db DB, ip string, asn uint, organisation string) (*Entity, error) {
	return linkAddress(ctx, db, ip, asn, organisation, nil)
}

// LinkAddressWithCredit is LinkAddress that also replaces the ISP's DB-IP credit.
func LinkAddressWithCredit(ctx context.Context, db DB, ip string, asn uint, organisation string, dbipCredit bool) (*Entity, error) {
	return linkAddress(ctx, db, ip, asn, organisation, &dbipCredit)
}

func linkAddress(ctx context.Context, db DB, ip string, asn uint, organisation string, credit *bool) (*Entity, error) {
	if !hasIdentity(asn, "") {
		return nil, nil
	}
	if err := LockAddress(ctx, db, ip); err != nil {
		return nil, err
	}
	e, err := ensure(ctx, db, asn, organisation, credit)
	if err != nil || e == nil {
		return e, err
	}
	_, err = db.Exec(ctx, `UPDATE ip_addresses SET isp_id=$2::uuid WHERE ip=$1::inet AND isp_id IS DISTINCT FROM $2::uuid`, ip, e.ID)
	return e, err
}

// LinkResult copies the address ISP onto the result row.
func LinkResult(ctx context.Context, db DB, resultID, nodeID, ip string) error {
	if ip == "" {
		return nil
	}
	_, err := db.Exec(ctx, `UPDATE results r SET isp_id=a.isp_id
		FROM ip_addresses a WHERE r.id=$1::uuid AND r.node_id=$2::uuid AND a.ip=$3::inet AND a.isp_id IS NOT NULL
		AND r.isp_id IS DISTINCT FROM a.isp_id`, resultID, nodeID, ip)
	return err
}

// View returns the public ISP object for an entity, or nil.
func View(e *Entity) map[string]any {
	if e == nil {
		return nil
	}
	return map[string]any{"id": e.ID, "asn": e.ASN, "organisation": e.Organisation, "name": e.Name}
}

// ValidID reports whether value is a UUID.
func ValidID(value string) bool { return uuidPattern.MatchString(value) }
