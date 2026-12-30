package auth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/jackc/pgx/v5"
	"meterya.local/api/internal/store"
)

func TestMigrationPasskeyOnly(t *testing.T)      { testPasskeySetup(t, false) }
func TestExistingMemberPasskeyOnly(t *testing.T) { testPasskeySetup(t, true) }
func testPasskeySetup(t *testing.T, member bool) {
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("requires PostgreSQL")
	}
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
	schema := "passkey_" + store.Hash(Random())[:12]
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
	a := Auth{Store: s, Origin: "http://localhost:8080"}
	const sub = "test-subject"
	check(a.EnablePilot(sub, "test-client", Random(), base64.RawStdEncoding.EncodeToString(randBytes(32))))
	p := a.Pilot

	p.InvitationsEnabled = member
	mux := http.NewServeMux()
	p.Register(mux)
	email := "user@example.test"
	binding, csrf, identifier := "enroll", "csrf", "user"
	if member {
		p.cohort = map[string]bool{sub: true}
		ws, e := s.Bootstrap(ctx, "Workspace", "admin", "admin@example.test")
		check(e)
		_, e = s.Pool.Exec(ctx, "INSERT INTO members(workspace_id,subject,email,role) VALUES($1,$2,$3,'USER')", ws, sub, email)
		check(e)
		_, e = s.Migration(ctx, store.MigrationConfig{Mode: "bridge", Origin: a.Origin, Issuer: "https://issuer.example.test", Operator: "admin"}, "begin", true)
		check(e)
		if s.IssueMemberSetup(ctx, "admin", "admin@example.test", Random()) == nil || s.IssueMemberSetup(ctx, sub, "other@example.test", Random()) == nil {
			t.Fatal("unbound invitation")
		}
		link := Random()
		check(s.IssueMemberSetup(ctx, sub, email, link))
		for _, want := range []int{200, 400} {
			req := httptest.NewRequest("POST", pilotPath+"/invitation", strings.NewReader(url.Values{"token": {link}}.Encode()))
			req.Header.Set("Origin", a.Origin)
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Accept", "application/json")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code != want {
				t.Fatalf("invitation: got %d want %d", rec.Code, want)
			}
			for _, c := range rec.Result().Cookies() {
				if c.Name == p.cookieName("flow") {
					binding = c.Value
				}
			}
		}
		flow, e := s.PilotFlow(ctx, binding, "enrollment")
		check(e)
		csrf = flow.CSRF
		identifier = email
		if !flow.MemberSetup() || flow.Subject != sub || flow.Verifier != ws {
			t.Fatal("wrong member")
		}
	} else {
		_, err = s.Bootstrap(ctx, "Workspace", sub, email)
		check(err)
		now := time.Now()
		check(s.SaveLegacySession(ctx, "legacy", store.Session{Subject: sub, Email: email, ACR: "2", CSRF: "legacy", Expires: now.Add(time.Hour)}))
		flow := store.PilotFlow{Purpose: "enrollment", LegacySessionHash: store.Hash("legacy"), Subject: sub, Username: "user", Email: email, CSRF: "csrf", StartedAt: now, ExpiresAt: now.Add(time.Minute), TOTPSecret: randBytes(32)}
		check(s.SavePilotFlow(ctx, "enroll", flow))

	}
	post := func(path, csrf string, body any, want int) []byte {
		data, err := json.Marshal(body)
		check(err)
		req := httptest.NewRequest("POST", pilotPath+"/passkeys/enroll/"+path, bytes.NewReader(data))
		req.Header.Set("Origin", a.Origin)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CSRF-Token", csrf)
		req.AddCookie(&http.Cookie{Name: p.cookieName("flow"), Value: binding})
		if !member {
			req.AddCookie(&http.Cookie{Name: "meterya_session", Value: "legacy"})
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s: got %d want %d", path, rec.Code, want)
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == p.cookieName("session") && c.Value != "" {
				t.Fatal("session during enrollment")
			}
		}
		return rec.Body.Bytes()
	}
	pub, private, err := ed25519.GenerateKey(nil)
	check(err)
	public, err := webauthncbor.Marshal(map[int]any{1: 1, 3: -8, -1: 6, -2: []byte(pub)})
	check(err)
	password := Random()
	input := map[string]string{"password": password}
	post("options", "wrong", input, 403)
	post("options", csrf, map[string]string{"password": "short"}, 400)
	for _, flags := range []byte{0x41, 0x45} {
		var o struct{ PublicKey struct{ Challenge string } }
		check(json.Unmarshal(post("options", csrf, input, 200), &o))
		client, _ := json.Marshal(map[string]string{"type": "webauthn.create", "origin": a.Origin, "challenge": o.PublicKey.Challenge})
		rp := sha256.Sum256([]byte("localhost"))
		data := append(rp[:], flags, 0, 0, 0, 0)
		data = append(data, make([]byte, 17)...)
		id := randBytes(32)
		data = append(data, 32)
		data = append(data, id...)
		data = append(data, public...)
		att, err := webauthncbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": data})
		check(err)
		enc := base64.RawURLEncoding.EncodeToString
		response := map[string]any{"id": enc(id), "rawId": enc(id), "type": "public-key", "response": map[string]string{"clientDataJSON": enc(client), "attestationObject": enc(att)}}
		if flags == 0x41 {
			post("finish", csrf, response, 401)
			post("finish", csrf, response, 401)
			if _, err = s.PilotAccount(ctx, sub); err != pgx.ErrNoRows {
				t.Fatal("account before verification")
			}
		} else {
			post("finish", csrf, response, 200)
		}
	}
	account, err := s.PilotAccount(ctx, sub)
	check(err)
	if account.TOTPSecret != nil {
		t.Fatal("unconfirmed TOTP persisted")
	}
	req := httptest.NewRequest("POST", pilotPath+"/login", strings.NewReader(url.Values{"identifier": {identifier}, "password": {password}}.Encode()))
	req.Header.Set("Origin", a.Origin)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	var view pilotView
	check(json.Unmarshal(rec.Body.Bytes(), &view))
	if !view.PasskeyOnly || !view.Passkey {
		t.Fatal("wrong factors")
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == p.cookieName("flow") {
			token := verifyPilotAssertion(t, p, mux, c, view.CSRF, private, true)
			_, keys, err := s.PilotDevices(ctx, sub, token)
			check(err)
			if s.ManagePilotDevice(ctx, sub, token, "remove", keys[0].ID, "") == nil {
				t.Fatal("removed last factor")
			}
			return
		}
	}
	t.Fatal("missing password flow")
}
