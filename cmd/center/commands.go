package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jooservices/speedtest/internal/center/auth"
	"github.com/jooservices/speedtest/internal/shared/config"
)

// runSeedAdmin creates the documented default administrator. It exists for local and test environments only.
func runSeedAdmin(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) != 0 && (len(args) != 2 || args[0] != "--password-env" || args[1] != "STAGING_OWNER_PASSWORD") {
		return errors.New("usage: center seed-admin [--password-env STAGING_OWNER_PASSWORD]")
	}
	if len(args) == 2 {
		return seedStagingAdmin(ctx, stdout)
	}
	pool, cfg, err := openCenterDatabase(ctx, func(config.CenterConfig) error {
		appEnv, configured := os.LookupEnv("APP_ENV")
		return validateExplicitDefaultSeedEnvironment(appEnv, configured)
	})
	if err != nil {
		return err
	}
	defer pool.Close()
	store, err := auth.NewPostgresStore(pool)
	if err != nil {
		return err
	}
	service, err := newAuthService(store, cfg)
	if err != nil {
		return err
	}
	if err := service.EnsureDefaultAdmin(ctx); err != nil {
		return errors.New("could not seed the default administrator")
	}
	_, _ = fmt.Fprintln(stdout, "default administrator ensured")
	return nil
}

// seedStagingAdmin never starts the listener with the documented credential.
func seedStagingAdmin(ctx context.Context, stdout io.Writer) error {
	if err := checkStagingOwnerEmail(); err != nil {
		return err
	}
	password, ok := os.LookupEnv("STAGING_OWNER_PASSWORD")
	if !ok {
		return errors.New("STAGING_OWNER_PASSWORD must be set")
	}
	hash, err := stagingPasswordHash(password)
	if err != nil {
		return err
	}
	pool, _, err := openCenterDatabase(ctx, func(config.CenterConfig) error {
		appEnv, configured := os.LookupEnv("APP_ENV")
		return validateExplicitDefaultSeedEnvironment(appEnv, configured)
	})
	if err != nil {
		return err
	}
	defer pool.Close()
	store, err := auth.NewPostgresStore(pool)
	if err != nil {
		return err
	}
	if err = store.SeedAdmin(ctx, auth.DefaultAdminEmail, hash); err != nil {
		return errors.New("could not seed administrator")
	}
	user, err := store.FindUserByEmail(ctx, auth.DefaultAdminEmail)
	if err != nil {
		return errors.New("could not inspect administrator")
	}
	if auth.VerifyPassword(auth.DefaultAdminPassword, user.PasswordHash) {
		if err := secureLegacyAdmin(ctx, pool, user.ID, user.PasswordHash, hash); err != nil {
			return errors.New("could not secure existing administrator")
		}
	}
	_, _ = fmt.Fprintln(stdout, "administrator ensured")
	return nil
}

// secureLegacyAdmin atomically replaces the initial hash and revokes only that user's sessions and API tokens.
// The compare-and-swap on the legacy hash makes it a no-op failure if the row changed concurrently.
func secureLegacyAdmin(ctx context.Context, pool *pgxpool.Pool, userID, legacyHash, hash string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	result, err := tx.Exec(ctx, `UPDATE users SET password_hash=$1,updated_at=now() WHERE id=$2 AND password_hash=$3`, hash, userID, legacyHash)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return errors.New("administrator changed concurrently")
	}
	if err := auth.ResetCredentialsTx(ctx, tx, userID, "", "staging-seed", ""); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// checkStagingOwnerEmail runs before any database access. The staging seed only ever creates or secures
// auth.DefaultAdminEmail, so any other STAGING_OWNER_EMAIL is refused before an account can be created or the
// listener started. Neither value is echoed.
func checkStagingOwnerEmail() error {
	email, ok := os.LookupEnv("STAGING_OWNER_EMAIL")
	email = strings.ToLower(strings.TrimSpace(email))
	if !ok || email == "" {
		return errors.New("STAGING_OWNER_EMAIL must be set")
	}
	if email != strings.ToLower(strings.TrimSpace(auth.DefaultAdminEmail)) {
		return errors.New("STAGING_OWNER_EMAIL must be the documented default administrator email")
	}
	return nil
}

func stagingPasswordHash(password string) (string, error) {
	if password == auth.DefaultAdminPassword {
		return "", errors.New("the default password is not allowed")
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return "", errors.New("STAGING_OWNER_PASSWORD does not meet the password policy")
	}
	return hash, nil
}

// readNewPassword reads the new password from the first line of input, so it never appears in the process list,
// shell history or logs, and returns its hash. The default password and anything the policy refuses are rejected.
func readNewPassword(input io.Reader) (string, error) {
	line, _ := bufio.NewReader(io.LimitReader(input, 4096)).ReadString('\n')
	password := strings.TrimRight(line, "\r\n")
	if password == auth.DefaultAdminPassword {
		return "", errors.New("the default password is not allowed")
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return "", errors.New("the password does not meet the password policy (read it from the first line of standard input)")
	}
	return hash, nil
}

// ownerEmail returns SPEEDTEST_OWNER_EMAIL lower-cased and trimmed.
func ownerEmail() string {
	return strings.ToLower(strings.TrimSpace(os.Getenv("SPEEDTEST_OWNER_EMAIL")))
}

// runCreateOwner creates the single owner account of a production install. The email comes from
// SPEEDTEST_OWNER_EMAIL and the password from standard input. It refuses to run when a user already exists.
func runCreateOwner(ctx context.Context, args []string, input io.Reader, stdout io.Writer) error {
	if len(args) != 0 {
		return errors.New("usage: SPEEDTEST_OWNER_EMAIL=you@example.com center create-owner < password-file")
	}
	email := ownerEmail()
	if email == "" || !strings.Contains(email, "@") || strings.ContainsAny(email, " \t\r\n") {
		return errors.New("SPEEDTEST_OWNER_EMAIL must be a valid email address")
	}
	hash, err := readNewPassword(input)
	if err != nil {
		return err
	}
	pool, _, err := openCenterDatabase(ctx, nil)
	if err != nil {
		return err
	}
	defer pool.Close()
	var users int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM users`).Scan(&users); err != nil {
		return errors.New("could not check for existing users (are migrations applied?)")
	}
	if users > 0 {
		return errors.New("an owner account already exists; nothing was changed")
	}
	store, err := auth.NewPostgresStore(pool)
	if err != nil {
		return err
	}
	if err := store.SeedAdmin(ctx, email, hash); err != nil {
		return errors.New("could not create the owner account")
	}
	_, _ = fmt.Fprintln(stdout, "owner account created")
	return nil
}

func validateDefaultSeedEnvironment(appEnv string) error {
	if appEnv != "local" && appEnv != "test" {
		return errors.New("default administrator seed is allowed only when APP_ENV is local or test")
	}
	return nil
}

func validateExplicitDefaultSeedEnvironment(appEnv string, configured bool) error {
	if !configured || strings.TrimSpace(appEnv) == "" {
		return errors.New("APP_ENV must be explicitly set to local or test to seed the default administrator")
	}
	return validateDefaultSeedEnvironment(strings.ToLower(strings.TrimSpace(appEnv)))
}
