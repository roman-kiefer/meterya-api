package store

import (
	"testing"
	"time"
)

func TestLocalProfileAndLock(t *testing.T) {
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
		if err == nil {
			t.Fatal("unexpected success")
		}
	}
	ws, err := s.Bootstrap(ctx, "Home", "admin", "admin@example.test")
	check(err)
	for _, sub := range []string{"admin", "mod", "user"} {
		_, err = s.Pool.Exec(ctx, s.authSQL(`INSERT INTO auth.pilot_accounts(subject,email,username,password_salt,password_hash,password_version,totp_secret,last_totp_step)
 VALUES($1,$2,$2,$3,$4,1,$5,0)`), sub, sub+"@example.test", make([]byte, 16), make([]byte, 32), []byte("factor"))
		check(err)
		if sub != "admin" {
			role := "USER"
			if sub == "mod" {
				role = "MODERATOR"
			}
			_, err = s.Pool.Exec(ctx, "INSERT INTO members(workspace_id,subject,email,role) VALUES($1,$2,$3,$4)", ws, sub, sub+"@example.test", role)
			check(err)
		}
		_, err = s.Pool.Exec(ctx, s.authSQL("INSERT INTO auth.pilot_sessions(token_hash,subject,csrf,expires_at) VALUES($1,$2,'test',now()+interval '1 hour')"), Hash(sub), sub)
		check(err)
	}
	check(s.SaveLocalNames(ctx, "user", "user", "Test", "Person"))
	check(s.BeginLocalEmail(ctx, "user", "user", "admin@example.test", "collision"))
	reject(s.ConfirmLocalEmail(ctx, "user", "user", "collision"))
	check(s.BeginLocalEmail(ctx, "user", "user", "new@example.test", "proof"))
	reject(s.ConfirmLocalEmail(ctx, "user", "user", "collision"))
	reject(s.ConfirmLocalEmail(ctx, "mod", "mod", "proof"))
	_, err = s.Pool.Exec(ctx, s.authSQL("UPDATE auth.pilot_sessions SET email_expiry=now() WHERE subject='user'"))
	check(err)
	reject(s.ConfirmLocalEmail(ctx, "user", "user", "proof"))
	check(s.BeginLocalEmail(ctx, "user", "user", "new@example.test", "newproof"))
	check(s.ConfirmLocalEmail(ctx, "user", "user", "newproof"))
	reject(s.ConfirmLocalEmail(ctx, "user", "user", "newproof"))
	_, err = s.LocalSession(ctx, "user", "")
	reject(err)
	acct, err := s.LocalAccount(ctx, "new@example.test", "")
	check(err)
	if acct.Username != acct.Email || acct.Subject != "user" {
		t.Fatal("identity mismatch")
	}
	_, err = s.LocalAccount(ctx, "user@example.test", "")
	reject(err)
	f := PilotFlow{Subject: "user", Purpose: "login", StartedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)}
	check(s.SavePilotPasswordProof(ctx, "pending", f, acct))
	reject(s.SetLocalLock(ctx, "mod", "mod", "user", "", true))
	reject(s.SetLocalLock(ctx, "admin", "admin", "admin", "", true))
	reject(s.SetLocalLock(ctx, "admin", "admin", "user", "user", true))
	check(s.SetLocalLock(ctx, "admin", "admin", "user", "", true))
	_, err = s.PilotFlow(ctx, "pending", "login")
	reject(err)
	reject(s.SavePilotPasswordProof(ctx, "late", f, acct))
	reject(s.SaveResetRequest(ctx, "late", f, acct))
	_, err = s.LocalAccount(ctx, acct.Email, "")
	reject(err)
	data, err := s.ExportCredentials(ctx)
	check(err)
	other := testStore(t)
	check(other.ImportCredentials(ctx, data, func() error { return nil }))
	_, err = other.LocalAccount(ctx, acct.Email, "")
	reject(err)
	check(s.SetLocalLock(ctx, "admin", "admin", "user", "", false))
	p, err := s.LocalProfile(ctx, "user")
	check(err)
	if p.First != "Test" || p.Last != "Person" || p.Admin {
		t.Fatal("unexpected user profile")
	}
	role, err := s.Role(ctx, ws, "user")
	check(err)
	if role != "USER" {
		t.Fatal("role changed")
	}
}
