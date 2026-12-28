package store

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestPilotRecoveryOnlyIssuesSessionAfterFactorReplacement(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	const subject = "existing-recovery-subject"
	const email = "recovery@example.test"
	const passwordProof = "verified-password"
	const recoveryProof = "recovery-proof"
	const oldSession = "old-session"
	const newSession = "new-session"
	oldSecret, replacementSecret := []byte("old-totp"), []byte("replacement-totp")
	workspace, err := s.Bootstrap(ctx, "Recovery workspace", subject, email)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Pool.Exec(ctx, s.authSQL(`
		INSERT INTO auth.pilot_accounts (subject,email,username,password_salt,password_hash,password_version,totp_secret,last_totp_step)
		VALUES ($1,$2,'recover',$3,$4,1,$5,99)`), subject, email, make([]byte, 16), make([]byte, 32), oldSecret); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	login := PilotFlow{Purpose: "login", Subject: subject, StartedAt: now, ExpiresAt: now.Add(time.Minute)}
	session := Session{Subject: subject, CSRF: "session-csrf", Expires: now.Add(8 * time.Hour)}
	if err = s.SavePilotFlow(ctx, "initial-login", login); err != nil {
		t.Fatal(err)
	}
	if err = s.CompletePilotLogin(ctx, "initial-login", oldSession, session, oldSecret, 100); err != nil {
		t.Fatal(err)
	}
	if err = s.RegisterPilotPasskey(ctx, oldSession, subject, PilotPasskey{ID: []byte("old-key"), Data: []byte("{}")}); err != nil {
		t.Fatal(err)
	}
	oldHash, usedHash, remainingHash := Hash("retired"), Hash("selected"), Hash("remaining")
	if err = s.ReplacePilotRecoveryCodes(ctx, oldSession, subject, []string{oldHash}); err != nil {
		t.Fatal(err)
	}
	if err = s.ReplacePilotRecoveryCodes(ctx, oldSession, subject, []string{usedHash, remainingHash}); err != nil {
		t.Fatal(err)
	}
	if err = s.SavePilotFlow(ctx, passwordProof, login); err != nil {
		t.Fatal(err)
	}
	recovery := PilotFlow{Subject: subject, CSRF: "recovery-csrf", TOTPSecret: replacementSecret, StartedAt: now, ExpiresAt: now.Add(time.Minute)}
	if err = s.BeginPilotRecovery(ctx, passwordProof, oldHash, recoveryProof, recovery); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("replaced code still worked: %v", err)
	}
	if err = s.BeginPilotRecovery(ctx, passwordProof, usedHash, recoveryProof, recovery); err != nil {
		t.Fatal(err)
	}
	if count, countErr := s.PilotRecoveryCodeCount(ctx, subject); countErr != nil || count != 1 {
		t.Fatalf("one-time code was not consumed: %d %v", count, countErr)
	}
	for _, invalid := range []string{oldSession, passwordProof, recoveryProof, newSession} {
		if _, err = s.PilotSession(ctx, invalid, subject); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("recovery left access to a normal session: %v", err)
		}
	}
	if err = s.SavePilotFlow(ctx, "other-login", login); err != nil {
		t.Fatal(err)
	}
	if err = s.CompletePilotLogin(ctx, "other-login", "blocked", session, oldSecret, 101); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("old factor opened a session during recovery: %v", err)
	}
	if _, err = s.PilotFlow(ctx, recoveryProof, "login"); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("restricted flow could be used as password proof: %v", err)
	}
	if err = s.CompletePilotRecovery(ctx, "other-login", "blocked", session, 101); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("ordinary password flow could replace a factor: %v", err)
	}

	if _, err = s.Pool.Exec(ctx, s.authSQL("UPDATE auth.pilot_flows SET expires_at=now() WHERE purpose='recovery' AND subject=$1"), subject); err != nil {
		t.Fatal(err)
	}
	if err = s.CompletePilotRecovery(ctx, recoveryProof, "expired", session, 101); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("expired recovery could replace the factor: %v", err)
	}
	if err = s.BeginPilotRecovery(ctx, "other-login", usedHash, "retry", recovery); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("an expired recovery restored its redeemed code: %v", err)
	}
	if err = s.BeginPilotRecovery(ctx, "other-login", remainingHash, recoveryProof, recovery); err != nil {
		t.Fatal(err)
	}
	if err = s.CompletePilotRecovery(ctx, recoveryProof, newSession, session, 101); err != nil {
		t.Fatal(err)
	}
	if _, err = s.PilotSession(ctx, newSession, subject); err != nil {
		t.Fatal(err)
	}
	if err = s.CompletePilotRecovery(ctx, recoveryProof, "replayed", session, 102); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("recovery flow could be replayed: %v", err)
	}
	if count, countErr := s.PilotRecoveryCodeCount(ctx, subject); countErr != nil || count != 0 {
		t.Fatalf("the old code set was retained: %d %v", count, countErr)
	}
	if keys, keyErr := s.PilotPasskeys(ctx, subject); keyErr != nil || len(keys) != 0 {
		t.Fatalf("old passkey was retained: %v", keyErr)
	}
	if err = s.SavePilotFlow(ctx, "fresh-login", login); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []struct {
		secret []byte
		step   int64
	}{{oldSecret, 102}, {replacementSecret, 101}} {
		if err = s.CompletePilotLogin(ctx, "fresh-login", "invalid", session, invalid.secret, invalid.step); !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("old factor or reused confirmation code was accepted: %v", err)
		}
	}
	if err = s.CompletePilotLogin(ctx, "fresh-login", "fresh-session", session, replacementSecret, 102); err != nil {
		t.Fatal(err)
	}
	if role, roleErr := s.Role(ctx, workspace, subject); roleErr != nil || role != "ADMIN" {
		t.Fatalf("recovery changed permissions: %s %v", role, roleErr)
	}
}
