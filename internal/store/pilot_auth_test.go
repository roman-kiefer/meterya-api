package store

import (
	"errors"
	"io/fs"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
)

func TestPasskeyMigrationPreservesExistingPilotAccount(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	db := stdlib.OpenDB(*s.Pool.Config().ConnConfig)
	defer db.Close()
	schema, err := fs.Sub(migrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	provider, err := goose.NewProvider(goose.DialectPostgres, db, schema)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = provider.DownTo(ctx, 3); err != nil {
		t.Fatal(err)
	}
	const subject = "previous-pilot-subject"
	const email = "previous@example.test"
	if _, err = s.Bootstrap(ctx, "Previous workspace", subject, email); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Pool.Exec(ctx, s.authSQL(`
		INSERT INTO auth.pilot_accounts (subject,email,username,password_salt,password_hash,password_version,totp_secret,last_totp_step)
		VALUES ($1,$2,'previous',$3,$4,1,$5,101)`), subject, email, make([]byte, 16), make([]byte, 32), []byte("existing-totp")); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if _, err = s.Pool.Exec(ctx, s.authSQL(`
		INSERT INTO auth.pilot_sessions (token_hash,subject,csrf,expires_at) VALUES ($1,$2,'previous-csrf',$3)`),
		Hash("prior-session"), subject, now.Add(7*time.Hour)); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(ctx, s.Pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Pool.Close()
	session, err := reopened.PilotSession(ctx, "prior-session", subject)
	if err != nil || session.Subject != subject || !session.AuthenticatedAt.Equal(now.Add(-time.Hour)) {
		t.Fatalf("previous session was lost or gained fresh authentication: %+v %v", session, err)
	}
	account, err := reopened.PilotAccount(ctx, subject)
	if err != nil || account.Email != email || string(account.TOTPSecret) != "existing-totp" {
		t.Fatalf("previous pilot account did not survive the upgrade: %v", err)
	}
}

func TestPilotActivationAndRestorePreserveIdentity(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	const subject = "existing-keycloak-subject"
	const email = "pilot@example.test"
	if _, err := s.Bootstrap(ctx, "Pilot workspace", subject, email); err != nil {
		t.Fatal(err)
	}
	before, err := s.Workspaces(ctx, subject)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	legacy := Session{Subject: subject, Email: email, ACR: "2", CSRF: "legacy-csrf", Expires: now.Add(time.Hour)}
	if err = s.SaveLegacySession(ctx, "first-legacy", legacy); err != nil {
		t.Fatal(err)
	}
	if err = s.SaveLegacySession(ctx, "second-legacy", legacy); err != nil {
		t.Fatal(err)
	}
	proof := PilotFlow{Purpose: "migration", Subject: subject, LegacySessionHash: Hash("first-legacy"),
		StartedAt: now, ExpiresAt: now.Add(time.Minute)}
	if err = s.SavePilotFlow(ctx, "proof", proof); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ConsumePilotMigration(ctx, "proof", Hash("second-legacy"), subject); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("migration proof accepted the wrong browser session: %v", err)
	}
	if _, err = s.ConsumePilotMigration(ctx, "proof", Hash("first-legacy"), subject); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ConsumePilotMigration(ctx, "proof", Hash("first-legacy"), subject); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("migration proof could be reused: %v", err)
	}
	enrollment := proof
	enrollment.Purpose = "enrollment"
	enrollment.Email = email
	enrollment.Username = "pilot"
	enrollment.TOTPSecret = []byte("encrypted-fixture")
	if err = s.SavePilotFlow(ctx, "enrollment", enrollment); err != nil {
		t.Fatal(err)
	}
	credentials := PilotAccount{Salt: make([]byte, 16), PasswordHash: make([]byte, 32), PasswordVersion: 1}
	if err = s.ActivatePilotAccount(ctx, "enrollment", enrollment, credentials, 100); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"first-legacy", "second-legacy"} {
		if _, err = s.Session(ctx, invalid); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("legacy session was not revoked: %v", err)
		}
	}
	if err = s.SaveLegacySession(ctx, "new-legacy", legacy); !errors.Is(err, ErrAlreadyMigrated) {
		t.Fatalf("legacy login remains possible: %v", err)
	}
	login := PilotFlow{Purpose: "login", Subject: subject, StartedAt: now, ExpiresAt: now.Add(time.Minute)}
	if err = s.SavePilotFlow(ctx, "login", login); err != nil {
		t.Fatal(err)
	}
	if err = s.CompletePilotLogin(ctx, "login", "local", legacy, enrollment.TOTPSecret, 100); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("enrollment OTP was reusable: %v", err)
	}
	if err = s.CompletePilotLogin(ctx, "login", "local", legacy, enrollment.TOTPSecret, 101); err != nil {
		t.Fatal(err)
	}
	if local, sessionErr := s.PilotSession(ctx, "local", subject); sessionErr != nil || local.Subject != subject || !local.Local || local.ACR != "2" {
		t.Fatalf("local login did not preserve the subject or MFA: %+v %v", local, sessionErr)
	}
	key := PilotPasskey{ID: []byte("pilot-passkey"), Data: []byte(`{"fixture":true}`)}
	if err = s.RegisterPilotPasskey(ctx, "first-legacy", subject, key); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("legacy session could register a passkey: %v", err)
	}
	if err = s.RegisterPilotPasskey(ctx, "local", subject, key); err != nil {
		t.Fatal(err)
	}
	if err = s.RegisterPilotPasskey(ctx, "local", subject, key); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("duplicate credential was accepted: %v", err)
	}
	if err = s.SavePilotFlow(ctx, "passkey-login", login); err != nil {
		t.Fatal(err)
	}
	if err = s.SavePilotCeremony(ctx, "passkey-login", "assertion", subject, []byte(`{"challenge":"test"}`), login.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ConsumePilotCeremony(ctx, "other-browser", "assertion", subject); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("wrong browser consumed a challenge: %v", err)
	}
	if _, err = s.ConsumePilotCeremony(ctx, "passkey-login", "assertion", subject); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ConsumePilotCeremony(ctx, "passkey-login", "assertion", subject); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("challenge could be reused: %v", err)
	}
	if err = s.CompletePilotPasskeyLogin(ctx, "passkey-login", "local-passkey", legacy, key); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("stale credential update was accepted: %v", err)
	}
	key.Revision = 1
	if err = s.CompletePilotPasskeyLogin(ctx, "passkey-login", "local-passkey", legacy, key); err != nil {
		t.Fatal(err)
	}
	if err = s.CompletePilotLogin(ctx, "passkey-login", "later-totp", legacy, enrollment.TOTPSecret, 102); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("password flow was reusable after passkey login: %v", err)
	}
	after, err := s.Workspaces(ctx, subject)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("workspace association changed: %+v %v", after, err)
	}

	backup, err := s.Backup(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SavePilotFlow(ctx, "pending", login); err != nil {
		t.Fatal(err)
	}
	if err = s.SavePilotCeremony(ctx, "pending", "assertion", subject, []byte(`{"challenge":"pending"}`), login.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	if _, err = s.RestoreBackup(ctx, backup, true); err != nil {
		t.Fatal(err)
	}
	if _, err = s.PilotSession(ctx, "local", subject); err != nil {
		t.Fatalf("preview revoked the session: %v", err)
	}
	if _, err = s.PilotFlow(ctx, "pending", "login"); err != nil {
		t.Fatalf("preview removed the pending login: %v", err)
	}
	if _, err = s.RestoreBackup(ctx, backup, false); err != nil {
		t.Fatal(err)
	}
	if _, err = s.PilotSession(ctx, "local", subject); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("restore did not revoke the local session: %v", err)
	}
	if _, err = s.PilotFlow(ctx, "pending", "login"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("restore did not revoke the pending login: %v", err)
	}
	if _, err = s.ConsumePilotCeremony(ctx, "pending", "assertion", subject); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("restore did not revoke the pending passkey challenge: %v", err)
	}
	if keys, keyErr := s.PilotPasskeys(ctx, subject); keyErr != nil || len(keys) != 1 || keys[0].Revision != 2 {
		t.Fatalf("restore changed registered passkeys: %v", keyErr)
	}
	if account, accountErr := s.PilotAccount(ctx, subject); accountErr != nil || account.Subject != subject {
		t.Fatalf("restore replaced the credentials: %v", accountErr)
	}
}
