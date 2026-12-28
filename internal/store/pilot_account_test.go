package store

import (
	"bytes"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestPilotAccountChangesAreScopedAndRequireFreshSession(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	reject := func(err error) {
		t.Helper()
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("expected rejection, got %v", err)
		}
	}
	old := []byte("original")
	login := func(subject, token string, step int64) {
		f := PilotFlow{Subject: subject, Purpose: "login", StartedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)}
		check(s.SavePilotFlow(ctx, token, f))
		check(s.CompletePilotLogin(ctx, token, token, Session{Subject: subject, Expires: time.Now().Add(time.Hour)}, old, step))
	}
	for _, sub := range []string{"a", "b"} {
		_, err := s.Pool.Exec(ctx, s.authSQL(`INSERT INTO auth.pilot_accounts(subject,email,username,password_salt,password_hash,password_version,totp_secret,last_totp_step)
 VALUES($1,$2,$1,$3,$4,1,$5,0)`), sub, sub+"@example.test", make([]byte, 16), make([]byte, 32), old)
		check(err)
		login(sub, sub, 1)
		check(s.RegisterPilotPasskey(ctx, sub, sub, PilotPasskey{ID: []byte(sub), Data: []byte("{}")}))
	}
	sessions, keys, err := s.PilotDevices(ctx, "a", "a")
	check(err)
	if len(sessions) != 1 || !sessions[0].Current || len(keys) != 1 {
		t.Fatal("unexpected device list")
	}
	reject(s.ManagePilotDevice(ctx, "b", "b", "remove", keys[0].ID, ""))
	reject(s.ManagePilotDevice(ctx, "b", "b", "rename", keys[0].ID, "other"))
	reject(s.ManagePilotDevice(ctx, "b", "b", "revoke", sessions[0].ID, ""))
	reject(s.ManagePilotDevice(ctx, "a", "a", "revoke", sessions[0].ID, ""))
	check(s.ManagePilotDevice(ctx, "a", "a", "rename", keys[0].ID, "laptop"))
	_, keys, err = s.PilotDevices(ctx, "a", "a")
	check(err)
	if keys[0].Label != "laptop" {
		t.Fatal("label not updated")
	}
	login("a", "second", 2)
	login("a", "stale", 3)
	_, err = s.Pool.Exec(ctx, s.authSQL("UPDATE auth.pilot_sessions SET authenticated_at=now()-interval '6 minutes' WHERE token_hash=$1"), Hash("stale"))
	check(err)
	reject(s.ManagePilotDevice(ctx, "a", "stale", "remove", keys[0].ID, ""))
	check(s.ManagePilotDevice(ctx, "a", "a", "remove", keys[0].ID, ""))
	replacement := []byte("replacement")
	check(s.SetReplacementTOTP(ctx, "a", "a", replacement))
	reject(s.ConfirmReplacementTOTP(ctx, "a", "second", replacement, 4))
	check(s.SetReplacementTOTP(ctx, "a", "a", nil))
	reject(s.ConfirmReplacementTOTP(ctx, "a", "a", replacement, 4))
	check(s.SetReplacementTOTP(ctx, "a", "a", replacement))
	check(s.ConfirmReplacementTOTP(ctx, "a", "a", replacement, 4))
	for _, token := range []string{"a", "second", "stale"} {
		_, err = s.PilotSession(ctx, token, "a")
		reject(err)
	}
	account, err := s.PilotAccount(ctx, "a")
	check(err)
	if !bytes.Equal(account.TOTPSecret, replacement) {
		t.Fatal("factor not replaced")
	}
	_, err = s.PilotSession(ctx, "b", "b")
	check(err)
	login("b", "other", 2)
	password := PilotAccount{Salt: make([]byte, 16), PasswordHash: bytes.Repeat([]byte{1}, 32)}
	check(s.ChangePilotPassword(ctx, "b", "b", password))
	for _, token := range []string{"b", "other"} {
		_, err = s.PilotSession(ctx, token, "b")
		reject(err)
	}
}
