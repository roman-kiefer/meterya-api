package store

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestMigrationCutoverAndRollback(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	c := MigrationConfig{Mode: "bridge", Origin: "https://app.example.test", Issuer: "https://app.example.test/identity/realms/meterya", Operator: "a"}
	for _, name := range []string{"north", "south"} {
		ws, err := s.Bootstrap(ctx, name, "a", "a@example.test")
		check(err)
		role := "MODERATOR"
		if name == "south" {
			role = "USER"
		}
		_, err = s.Pool.Exec(ctx, "INSERT INTO members(workspace_id,subject,email,role) VALUES($1,'b','b@example.test',$2)", ws, role)
		check(err)
	}
	state := func(action string, success bool) MigrationReport {
		t.Helper()
		r, err := s.Migration(ctx, c, action, action != "status")
		if (err == nil) != success {
			t.Fatalf("%s unexpected result: %v", action, err)
		}
		return r
	}
	local := c
	local.Mode = "local"
	local.Issuer = ""
	if s.CheckMigrationMode(ctx, local) == nil {
		t.Fatal("unmanaged legacy installation bypassed migration")
	}
	before := state("begin", true)
	if before.Ready || len(before.Accounts) != 2 {
		t.Fatal("incorrect initial status")
	}
	bad := c
	bad.Issuer += "/other"
	if s.CheckMigrationMode(ctx, bad) == nil {
		t.Fatal("issuer changed")
	}
	check(s.CheckMigrationMode(ctx, c))
	now := time.Now()
	for _, sub := range []string{"a", "b"} {
		email := sub + "@example.test"
		v := Session{Subject: sub, Email: email, ACR: "2", Expires: now.Add(time.Hour)}
		check(s.SaveLegacySession(ctx, sub, v))
		f := PilotFlow{Purpose: "enrollment", Subject: sub, Username: sub, Email: email, LegacySessionHash: Hash(sub), TOTPSecret: []byte(sub), StartedAt: now, ExpiresAt: now.Add(time.Minute)}
		check(s.SavePilotFlow(ctx, sub, f))
		check(s.ActivatePilotAccount(ctx, sub, f, PilotAccount{Salt: make([]byte, 16), PasswordHash: make([]byte, 32), PasswordVersion: 1}, 1))
		r := state("cutover", false)
		if r.Ready {
			t.Fatal("unverified account passed cutover")
		}
		f.Purpose = "login"
		f.LegacySessionHash = ""
		check(s.SavePilotFlow(ctx, sub, f))
		check(s.CompletePilotLogin(ctx, sub, sub, v, f.TOTPSecret, 2))
	}
	r := state("cutover", true)
	if r.Mode != "local" || !r.Ready {
		t.Fatal("expected local mode")
	}
	check(s.CheckMigrationMode(ctx, local))
	if s.CheckMigrationMode(ctx, c) == nil {
		t.Fatal("bridge allowed before rollback")
	}
	for _, sub := range []string{"a", "b"} {
		if _, err := s.LocalSession(ctx, sub, ""); err == nil {
			t.Fatal("session survived cutover")
		}
	}
	r = state("rollback", true)
	check(s.CheckMigrationMode(ctx, c))
	if s.CheckMigrationMode(ctx, local) == nil {
		t.Fatal("local allowed after rollback")
	}
	for i, a := range r.Accounts {
		old := before.Accounts[i]
		if a.Subject != old.Subject || a.Operator != old.Operator || !reflect.DeepEqual(a.Memberships, old.Memberships) || a.Status != "verified" {
			t.Fatal("identity or membership drift")
		}
		if err := s.SaveLegacySession(ctx, "legacy", Session{Subject: a.Subject, Expires: now.Add(time.Hour)}); !errors.Is(err, ErrAlreadyMigrated) {
			t.Fatal("rollback reopened legacy login")
		}
	}
}
