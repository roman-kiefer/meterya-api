package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"github.com/jackc/pgx/v5"
	"github.com/pquerna/otp/totp"
	"meterya.local/api/internal/store"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func TestLocalAccountLimits(t *testing.T) {
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("requires isolated PostgreSQL network")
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
	schema := "limits_" + store.Hash(Random())[:12]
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
	a, err := NewLocal(s, "http://localhost:8080", base64.RawStdEncoding.EncodeToString(randBytes(32)), LocalMail{Mailpit: true})
	check(err)
	p := a.Pilot
	mux := http.NewServeMux()
	p.Register(mux)
	type user struct {
		name, password, seed, csrf string
		cookie                     *http.Cookie
	}
	create := func(name string) *user {
		email := name + "@example.test"
		secret, err := p.newPilotTOTPSecret(name, email)
		check(err)
		seed, err := p.secrets.Open(nil, nil, secret, []byte(name))
		check(err)
		u := &user{name: name, password: Random(), seed: string(seed)}
		h, ok := p.passwordHash(u.password, randBytes(16))
		if !ok {
			t.Fatal("hash unavailable")
		}
		_, err = s.Pool.Exec(ctx, "INSERT INTO "+schema+"_auth.pilot_accounts (subject,email,username,password_salt,password_hash,password_version,totp_secret,last_totp_step) VALUES($1,$2,$1,$3,$4,1,$5,0)", name, email, h.Salt, h.PasswordHash, secret)
		check(err)
		return u
	}
	post := func(u *user, path string, data url.Values, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", pilotPath+path, strings.NewReader(data.Encode()))
		r.Header.Set("Origin", a.Origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Accept", "application/json")
		if u.cookie != nil {
			r.AddCookie(u.cookie)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Fatalf("%s %s got %d want %d", u.name, path, rec.Code, want)
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == p.cookieName("flow") {
				u.cookie = c
			}
			if c.Name == p.cookieName("session") && c.Value != "" {
				if path != "/factor" || want != 200 {
					t.Fatal("unexpected session")
				}
				v, err := a.Store.LocalSession(ctx, c.Value, "")
				check(err)
				if v.Subject != u.name {
					t.Fatal("wrong session subject")
				}
				return
			}
		}
		if want == 200 {
			if path == "/factor" {
				t.Fatal("missing session")
			}
			var v pilotView
			check(json.Unmarshal(rec.Body.Bytes(), &v))
			if v.Stage != "factor" {
				t.Fatal("missing MFA")
			}
			u.csrf = v.CSRF
		}
	}
	login := func(u *user, id, pw string, status int) {
		t.Helper()
		post(u, "/login", url.Values{"identifier": {id}, "password": {pw}}, status)
	}
	factor := func(u *user, code string, status int) {
		t.Helper()
		post(u, "/factor", url.Values{"csrf": {u.csrf}, "code": {code}}, status)
	}
	alice, bob, carol := create("alice"), create("bob"), create("carol")
	for i := range 12 {
		id := "alice"
		if i%2 == 0 {
			id = "ALICE@example.test"
		}
		login(alice, id, "incorrect", 401)
	}
	login(alice, "alice", alice.password, 429)
	login(bob, "bob", bob.password, 200)
	for range 12 {
		factor(bob, "invalid", 401)
	}
	factor(bob, "invalid", 429)
	// Simulate an in-flight login occupying one of the two hash slots.
	p.loginHashes.Store(store.AccountScope("bob"), struct{}{})
	p.hashSlots <- struct{}{}
	login(bob, "bob@example.test", bob.password, 429)
	login(carol, "carol@example.test", carol.password, 200)
	<-p.hashSlots
	p.loginHashes.Delete(store.AccountScope("bob"))
	otp, err := totp.GenerateCode(carol.seed, time.Now())
	check(err)
	factor(carol, otp, 200)
	login(alice, "alice@example.test", alice.password, 429)
	factor(bob, "invalid", 429)
	_, err = s.Pool.Exec(ctx, "UPDATE "+schema+"_auth.account_attempts SET window_start=now()-interval '6 minutes' WHERE scope=$1", store.AccountScope("alice"))
	check(err)
	login(alice, "alice", alice.password, 200)
	otp, err = totp.GenerateCode(alice.seed, time.Now())
	check(err)
	factor(alice, otp, 200)
	factor(bob, "invalid", 429)
}
