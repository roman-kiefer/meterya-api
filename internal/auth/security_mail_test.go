package auth

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"meterya.local/api/internal/store"
	"meterya.local/api/internal/testsupport"
)

// Exercise the actual outbox created by TestPilotResetMailpit, including
// failed password checks, all three reset paths and a simulated SMTP outage.
func verifySecurityMail(t *testing.T, p *Pilot, schema, email, subject string, logs *bytes.Buffer, migrationBytes int, sensitive []string) {
	t.Helper()
	ctx := t.Context()
	db := p.auth.Store.Pool
	s := p.auth.Store
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	acct, err := s.PilotAccount(ctx, subject)
	check(err)
	login := func(secret []byte, step int64) string {
		token := Random()
		sensitive = append(sensitive, token)
		f := store.PilotFlow{Purpose: "login", Subject: subject, StartedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)}
		check(s.SavePilotFlow(ctx, token, f))
		check(s.CompletePilotLogin(ctx, token, token, store.Session{Subject: subject, Expires: time.Now().Add(time.Hour)}, secret, step))
		return token
	}
	step := time.Now().Unix()/30 + 5
	token := login(acct.TOTPSecret, step)
	login(acct.TOTPSecret, step+1)
	label := Random()
	sensitive = append(sensitive, label)
	check(s.RegisterPilotPasskey(ctx, token, subject, store.PilotPasskey{ID: []byte(label), Data: []byte("{}")}))
	sessions, keys, err := s.PilotDevices(ctx, subject, token)
	check(err)
	if len(sessions) != 2 || len(keys) != 1 {
		t.Fatal("unexpected device inventory")
	}
	for _, session := range sessions {
		if session.Current {
			if s.ManagePilotDevice(ctx, subject, token, "revoke", session.ID, "") == nil {
				t.Fatal("revoked current session")
			}
		} else {
			check(s.ManagePilotDevice(ctx, subject, token, "revoke", session.ID, ""))
		}
	}
	check(s.ManagePilotDevice(ctx, subject, token, "rename", keys[0].ID, label))
	check(s.ManagePilotDevice(ctx, subject, token, "remove", keys[0].ID, ""))
	secret, err := p.newPilotTOTPSecret(subject, email)
	check(err)
	check(s.SetReplacementTOTP(ctx, subject, token, secret))
	check(s.ConfirmReplacementTOTP(ctx, subject, token, secret, step+2))
	token = login(secret, step+3)
	codeHash, proof, recovery := store.Hash(Random()), Random(), Random()
	check(s.ReplacePilotRecoveryCodes(ctx, token, subject, []string{codeHash}))
	flow := store.PilotFlow{Purpose: "login", Subject: subject, StartedAt: time.Now(), ExpiresAt: time.Now().Add(time.Minute)}
	check(s.SavePilotFlow(ctx, proof, flow))
	flow.CSRF = Random()
	flow.TOTPSecret, err = p.newPilotTOTPSecret(subject, email)
	check(err)
	check(s.BeginPilotRecovery(ctx, proof, codeHash, recovery, flow))
	token = Random()
	check(s.CompletePilotRecovery(ctx, recovery, token, store.Session{Subject: subject, Expires: time.Now().Add(time.Hour)}, step+4))
	password := Random()
	sensitive = append(sensitive, password, codeHash, proof, recovery, token, flow.CSRF)
	hash, ok := p.passwordHash(password, randBytes(16))
	if !ok {
		t.Fatal("no hash slot")
	}
	check(s.ChangePilotPassword(ctx, subject, token, hash))
	config := p.delivery
	p.delivery.Address = "invalid-" + Random()
	sensitive = append(sensitive, p.delivery.Address)
	if !p.deliverSecurityNotice(ctx) {
		t.Fatal("missing queued notice")
	}
	p.delivery = config
	table := schema + "_auth."
	tag, err := db.Exec(ctx, "UPDATE "+table+"security_mail SET due_at=now() WHERE attempts=1 AND due_at>now()")
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatal("missing retry lease")
	}
	expected := map[string]int{
		"account_migrated": 1, "codes_generated": 4, "passkey_added": 2, "session_revoked": 1, "passkey_removed": 1, "passkey_renamed": 1, "password_changed": 1, "totp_changed": 1, "password_reset": 2,
		"recovery_started": 2, "recovery_completed": 1, "recovery_with_reset": 1,
	}
	checkClean := func(value string) {
		t.Helper()
		for _, v := range sensitive {
			if v != "" && strings.Contains(value, v) {
				t.Fatal("sensitive value found")
			}
		}
	}
	count := 0
	for _, n := range expected {
		count += n
	}
	for range count {
		if !p.deliverSecurityNotice(ctx) {
			t.Fatal("missing notice")
		}
		title, body := testsupport.MailpitMessage(t, email)
		checkClean(title + body)
		if title != "Meterya security notice" || !strings.Contains(body, "Time (UTC)") || !strings.Contains(body, "contact your administrator") || strings.Contains(body, "ignore this message") || strings.Contains(body, "http") {
			t.Fatal("unexpected security message")
		}
		first, _, _ := strings.Cut(body, "\n")
		found := false
		for kind, count := range expected {
			if count > 0 && strings.TrimSpace(first) == securityMessages[kind] {
				expected[kind]--
				found = true
				break
			}
		}
		if !found {
			t.Fatal("unexpected notification type")
		}
	}
	if p.deliverSecurityNotice(ctx) {
		t.Fatal("unexpected extra mail")
	}
	var journal string
	var refs, logins, pending int
	err = db.QueryRow(ctx, "SELECT jsonb_agg(e)::text,count(distinct account_ref),count(*) FILTER(WHERE kind='login_succeeded'),(SELECT count(*) FROM "+table+"security_mail) FROM "+table+"security_events e").Scan(&journal, &refs, &logins, &pending)
	if err != nil || refs != 1 || logins != 9 || pending != 0 {
		t.Fatal("unexpected security journal", err)
	}
	checkClean(journal)
	checkClean(logs.String())
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()[migrationBytes:]), []byte("\n")) {
		var fields map[string]any
		check(json.Unmarshal(line, &fields))
		for k, v := range fields {
			switch k {
			case "time", "level":
			case "stage":
				if v != "totp" && v != "password" {
					t.Fatal("unexpected log stage")
				}
			case "msg":
				if v != "authentication failed" && v != "security mail deferred" {
					t.Fatal("unexpected log text")
				}
			case "attempt":
				if v != float64(1) {
					t.Fatal("unexpected attempt")
				}
			default:
				t.Fatal("unexpected log field")
			}
		}
	}
	t.Logf("verified %d security emails, journal and structured logs", count)
	if !strings.Contains(logs.String(), "security mail deferred") || !strings.Contains(logs.String(), "authentication failed") {
		t.Fatal("missing negative-path log coverage")
	}
}

func TestSecurityMessageHeaders(t *testing.T) {
	const sender, recipient = "service@example.test", "user@example.test"
	for _, input := range []string{"\r\nBcc: other@example.test", "\nInjected", "\rInjected", "\x00"} {
		for _, args := range [][4]string{{sender + input, recipient, "Notice", ""}, {sender, recipient + input, "Notice", ""}, {sender, recipient, "Notice" + input, ""}, {sender, recipient, "Notice", "https://example.test/" + input}} {
			if _, err := securityMessage(args[0], args[1], args[2], "Test", args[3]); err == nil {
				t.Fatal("accepted invalid mail field")
			}
		}
	}
	msg, err := securityMessage(sender, recipient, "Notice", "Test", "https://example.test/")
	if err != nil || !bytes.Contains(msg, []byte("\r\nTo: <user@example.test>\r\n")) {
		t.Fatal("invalid recipient header")
	}
}
