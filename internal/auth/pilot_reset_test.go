package auth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/webauthn"
	"log/slog"
	"meterya.local/api/internal/testsupport"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pquerna/otp/totp"
	"meterya.local/api/internal/store"
)

func TestPilotResetMailpit(t *testing.T) {
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" || os.Getenv("TEST_MAILPIT") != "true" {
		t.Skip("requires isolated PostgreSQL and Mailpit network")
	}
	var logs bytes.Buffer
	oldLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(oldLogger)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	db, err := pgx.Connect(ctx, raw)
	check(err)
	defer db.Close(context.Background())
	schema := "reset_" + store.Hash(Random())[:12]
	_, err = db.Exec(ctx, "CREATE SCHEMA "+schema)
	check(err)
	defer db.Exec(context.Background(), "DROP SCHEMA "+schema+","+schema+"_auth CASCADE")
	u, err := url.Parse(raw)
	check(err)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	s, err := store.Open(ctx, u.String())
	check(err)
	defer s.Pool.Close()
	// Goose also writes to the default logger. Check all output for secrets,
	// and enforce the authentication field schema only after migrations.
	migrationBytes := logs.Len()
	a := Auth{Store: s, Origin: "http://localhost:8080"}
	const sub = "test-subject"
	check(a.EnablePilot(sub, "test-client", Random(), base64.RawStdEncoding.EncodeToString(randBytes(32))))
	p := a.Pilot
	p.ResetEnabled = true
	mux := http.NewServeMux()
	p.Register(mux)
	email := schema + "@example.test"
	secret, err := p.newPilotTOTPSecret(sub, email)
	check(err)
	seed, err := p.secrets.Open(nil, nil, secret, []byte(sub))
	check(err)
	now := time.Now()
	session := store.Session{Subject: sub, Email: email, CSRF: Random(), ACR: "2", Expires: now.Add(time.Hour)}
	check(s.SaveLegacySession(ctx, "legacy", session))
	f := store.PilotFlow{Subject: sub, Email: email, Username: "test", Purpose: "enrollment", LegacySessionHash: store.Hash("legacy"), TOTPSecret: secret, StartedAt: now, ExpiresAt: session.Expires}
	check(s.SavePilotFlow(ctx, "enroll", f))
	password := Random()
	old, _ := p.passwordHash(password, randBytes(16))
	check(s.ActivatePilotAccount(ctx, "enroll", f, old, 0))
	sensitive := []string{password, sub, email, string(seed), session.CSRF, base64.RawStdEncoding.EncodeToString(old.PasswordHash)}
	var cookie *http.Cookie
	post := func(path string, fields url.Values, status int) pilotView {
		t.Helper()
		req := httptest.NewRequest("POST", pilotPath+path, strings.NewReader(fields.Encode()))
		req.Header.Set("Origin", a.Origin)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != status {
			t.Fatalf("%s: got %d want %d", path, rec.Code, status)
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == p.cookieName("session") && c.Value != "" {
				t.Fatal("reset issued a session")
			}
			if c.Name == p.cookieName("flow") {
				cookie = c
			}
		}
		var view pilotView
		if status == 200 {
			check(json.Unmarshal(rec.Body.Bytes(), &view))
		}
		return view
	}
	for i, method := range []string{"passkey", "totp", "recovery"} {
		t.Log("checking", method)
		before, err := s.PilotAccount(ctx, sub)
		check(err)
		f.Purpose = "login"
		sessions := []string{Random(), Random()}
		for j, id := range sessions {
			check(s.SavePilotFlow(ctx, id, f))
			check(s.CompletePilotLogin(ctx, id, id, session, secret, []int64{0, 2, time.Now().Unix()/30 + 2}[i]+int64(j)+1))
		}
		code := strings.Repeat("12", 16)
		h, _ := recoveryCodeHash(code)
		check(s.ReplacePilotRecoveryCodes(ctx, sessions[0], sub, []string{h}))
		pending := Random()
		check(s.SavePilotPasswordProof(ctx, pending, f, before))
		var private ed25519.PrivateKey
		if method == "passkey" {
			pub, key, err := ed25519.GenerateKey(nil)
			check(err)
			private = key
			// COSE OKP, EdDSA, Ed25519.
			public, err := webauthncbor.Marshal(map[int]any{1: 1, 3: -8, -1: 6, -2: []byte(pub)})
			check(err)
			credential := webauthn.Credential{ID: randBytes(32), PublicKey: public}
			data, err := json.Marshal(credential)
			check(err)
			check(s.RegisterPilotPasskey(ctx, sessions[0], sub, store.PilotPasskey{ID: credential.ID, Data: data}))
		}
		post("/reset/request", url.Values{"identifier": {email}}, 200)
		link := testsupport.MailpitToken(t, email, "reset")
		post("/reset/start", url.Values{"token": {link}, "password": {"password123456789"}}, 400)
		next := Random()
		sensitive = append(sensitive, link, next, pending, code, h, sessions[0], sessions[1])
		fields := url.Values{"token": {link}, "password": {next}}
		v := post("/reset/start", fields, 200)
		if !v.Reset || v.Stage != "factor" {
			t.Fatal("missing reset factor stage")
		}
		post("/reset/start", fields, 400)
		post("/factor", url.Values{"csrf": {v.CSRF}, "code": {"wrong"}}, 401)
		unchanged := func() {
			current, err := s.PilotAccount(ctx, sub)
			check(err)
			if !bytes.Equal(current.PasswordHash, before.PasswordHash) {
				t.Fatal("premature password change")
			}
		}
		unchanged()
		for _, id := range sessions {
			_, err = s.PilotSession(ctx, id, sub)
			check(err)
		}
		if method == "passkey" {
			if !v.Passkey {
				t.Fatal("missing passkey")
			}
			verifyPilotAssertion(t, p, mux, cookie, v.CSRF, private, false)
		} else if method == "totp" {
			otp, err := totp.GenerateCode(string(seed), time.Now())
			check(err)
			v = post("/factor", url.Values{"csrf": {v.CSRF}, "code": {otp}}, 200)
		} else {
			post("/recover/start", url.Values{"csrf": {v.CSRF}, "recovery_code": {code}}, 200)
			unchanged()
			flow, err := s.PilotFlow(ctx, cookie.Value, "recovery")
			check(err)
			replacement, err := p.secrets.Open(nil, nil, flow.TOTPSecret, []byte(sub))
			check(err)
			sensitive = append(sensitive, string(replacement), flow.CSRF, cookie.Value)
			post("/recover", url.Values{"csrf": {flow.CSRF}, "code": {"wrong"}}, 401)
			unchanged()
			otp, err := totp.GenerateCode(string(replacement), time.Now())
			check(err)
			v = post("/recover", url.Values{"csrf": {flow.CSRF}, "code": {otp}}, 200)
		}
		if method != "passkey" && v.Stage != "resetDone" {
			t.Fatal("reset not completed")
		}
		for _, id := range sessions {
			if _, err = s.PilotSession(ctx, id, sub); err != pgx.ErrNoRows {
				t.Fatal("old session survived", err)
			}
		}
		if _, err = s.PilotFlow(ctx, pending, "login"); err != pgx.ErrNoRows {
			t.Fatal("pending login survived")
		}
		if err = s.SavePilotPasswordProof(ctx, Random(), f, before); err != pgx.ErrNoRows {
			t.Fatal("stale password accepted")
		}
		post("/login", url.Values{"identifier": {email}, "password": {password}}, 401)
		if post("/login", url.Values{"identifier": {email}, "password": {next}}, 200).Stage != "factor" {
			t.Fatal("new password did not require MFA")
		}
		password = next
	}
	verifySecurityMail(t, p, schema, email, sub, &logs, migrationBytes, sensitive)
}

func verifyPilotAssertion(t *testing.T, p *Pilot, mux *http.ServeMux, cookie *http.Cookie, csrf string, key ed25519.PrivateKey, wantLogin bool) string {
	var session string
	t.Helper()
	post := func(path string, data []byte, want int) []byte {
		req := httptest.NewRequest("POST", pilotPath+"/passkeys/login/"+path, bytes.NewReader(data))
		req.Header.Set("Origin", p.auth.Origin)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("passkey %s: %d", path, rec.Code)
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == p.cookieName("session") && c.Value != "" {
				session = c.Value
			}
		}
		return rec.Body.Bytes()
	}
	var options struct {
		PublicKey struct {
			Challenge        string
			AllowCredentials []struct{ ID string }
		}
	}
	if err := json.Unmarshal(post("options", []byte("{}"), 200), &options); err != nil || len(options.PublicKey.AllowCredentials) != 1 {
		t.Fatal("missing assertion options")
	}
	id := options.PublicKey.AllowCredentials[0].ID
	client, _ := json.Marshal(map[string]string{"type": "webauthn.get", "origin": p.auth.Origin, "challenge": options.PublicKey.Challenge})
	rp := sha256.Sum256([]byte("localhost"))
	data := append(rp[:], 5, 0, 0, 0, 1)
	digest := sha256.Sum256(client)
	signature := ed25519.Sign(key, append(data, digest[:]...))
	encode := base64.RawURLEncoding.EncodeToString
	assertion, _ := json.Marshal(map[string]any{"id": id, "rawId": id, "type": "public-key", "response": map[string]string{"clientDataJSON": encode(client), "authenticatorData": encode(data), "signature": encode(signature)}})
	post("finish", assertion, 204)
	if (session != "") != wantLogin {
		t.Fatal("unexpected session state after assertion")
	}
	return session
}
