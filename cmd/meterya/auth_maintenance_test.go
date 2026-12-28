package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pquerna/otp/totp"
	"meterya.local/api/internal/auth"
	"meterya.local/api/internal/testsupport"
)

// Run only inside a disposable test network. Start the actual release binary
// on loopback and use the same HTTP contract as the Flutter client.
func TestLocalMaintenanceMailpit(t *testing.T) {
	server := os.Getenv("TEST_METERYA_BINARY")
	raw := os.Getenv("TEST_DATABASE_URL")
	if server == "" || raw == "" || os.Getenv("TEST_MAILPIT") != "true" {
		t.Skip("requires disposable API, PostgreSQL and Mailpit")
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
	schema := "maintenance_" + strings.ToLower(auth.Random()[:12])
	schema = strings.ReplaceAll(schema, "-", "_")
	_, err = db.Exec(ctx, "CREATE SCHEMA "+schema)
	check(err)
	defer db.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+","+schema+"_auth CASCADE")
	u, err := url.Parse(raw)
	check(err)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	const origin = "http://localhost:8080"
	t.Setenv("DATABASE_URL", u.String())
	t.Setenv("AUTH_MODE", "local")
	t.Setenv("AUTH_MAILPIT", "true")
	t.Setenv("LISTEN_ADDR", "127.0.0.1:8080")
	t.Setenv("PUBLIC_ORIGIN", origin)
	t.Setenv("AUTH_ENCRYPTION_KEY_FILE", "")
	key := make([]byte, 32)
	_, err = rand.Read(key)
	check(err)
	t.Setenv("AUTH_ENCRYPTION_KEY", base64.RawStdEncoding.EncodeToString(key))
	email := schema + "@example.test"
	password := auth.Random()
	cli := func(success bool, args ...string) {
		t.Helper()
		cmdCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		err := exec.CommandContext(cmdCtx, server, args...).Run()
		if (err == nil) != success || cmdCtx.Err() != nil {
			t.Fatalf("unexpected result for %s", args[0])
		}
	}
	cli(true, "bootstrap", "-email", email)
	var app *exec.Cmd
	stop := func() {
		if app != nil {
			_ = app.Process.Kill()
			_ = app.Wait()
			app = nil
		}
	}
	defer stop()
	jar, _ := cookiejar.New(nil)
	client := http.Client{Jar: jar, Timeout: 3 * time.Second}
	start := func() {
		app = exec.CommandContext(ctx, server)
		check(app.Start())
		for range 60 {
			r, e := client.Get(origin + "/auth/pilot/availability")
			if e == nil {
				r.Body.Close()
				if r.StatusCode == 200 {
					return
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("API did not start")
	}
	type view struct {
		CSRF, Stage, Seed, Subject string
		Codes                      []string
	}
	call := func(path string, data url.Values, status int) view {
		t.Helper()
		method := "GET"
		if data != nil {
			method = "POST"
		}
		r, err := http.NewRequest(method, origin+path, strings.NewReader(data.Encode()))
		check(err)
		r.Header.Set("Accept", "application/json")
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		res, err := client.Do(r)
		check(err)
		defer res.Body.Close()
		if res.StatusCode != status {
			t.Fatalf("%s got %d want %d", path, res.StatusCode, status)
		}
		var result view
		if status == 200 {
			check(json.NewDecoder(res.Body).Decode(&result))
		}
		return result
	}
	const root = "/auth/pilot/"
	const me = "/api/v1/me"
	otp := func(seed string, offset int) string {
		c, err := totp.GenerateCode(seed, time.Now().Add(time.Duration(offset)*30*time.Second))
		check(err)
		return c
	}
	login := func() view {
		v := call(root+"login", url.Values{"identifier": {email}, "password": {password}}, 200)
		if v.Stage != "factor" {
			t.Fatal("missing MFA challenge")
		}
		call(me, nil, 401)
		return v
	}
	factor := func(v view, code string, status int) {
		t.Helper()
		call(root+"factor", url.Values{"csrf": {v.CSRF}, "code": {code}}, status)
	}
	start()
	call(root+"invitation", url.Values{"token": {testsupport.MailpitToken(t, email, "invite")}}, 200)
	v := call(root+"state", nil, 200)
	seed := v.Seed
	call(root+"enroll", url.Values{"csrf": {v.CSRF}, "password": {password}, "code": {otp(seed, -1)}}, 200)
	factor(login(), otp(seed, 0), 200)
	sub := call(me, nil, 200).Subject
	if sub == "" {
		t.Fatal("missing subject")
	}
	v = call(root+"state", nil, 200)
	codes := call(root+"recovery-codes", url.Values{"csrf": {v.CSRF}}, 200).Codes
	if len(codes) != 8 {
		t.Fatal("missing recovery codes")
	}
	cli(false, "auth-rotate")
	stop()
	file := filepath.Join(t.TempDir(), "runtime.key")
	cli(true, "auth-rotate")
	check(os.WriteFile(file, []byte("existing"), 0600))
	cli(false, "auth-rotate", "-confirm", "-key-out", file)
	start()
	call(me, nil, 200)
	stop()
	file = filepath.Join(t.TempDir(), "rotated.key")
	cli(true, "auth-rotate", "-confirm", "-key-out", file)
	cli(false, "auth-rotate")
	cli(false, "serve")
	t.Setenv("AUTH_ENCRYPTION_KEY", "")
	t.Setenv("AUTH_ENCRYPTION_KEY_FILE", file)
	start()
	call(me, nil, 401)
	factor(login(), otp(seed, 1), 200)
	if call(me, nil, 200).Subject != sub {
		t.Fatal("identity changed")
	}
	t.Log("rotation verified with original authenticator and revoked session")
	issue := func() string {
		cli(true, "auth-recover", "-subject", sub, "-email", email, "-confirm")
		for range 16 {
			title, body := testsupport.MailpitMessage(t, email)
			if title != "Meterya emergency recovery" {
				continue
			}
			m := regexp.MustCompile("Recovery code: ([a-f0-9]{32})").FindStringSubmatch(body)
			if len(m) != 2 {
				t.Fatal("missing code")
			}
			return m[1]
		}
		t.Fatal("missing emergency notice")
		return ""
	}
	cli(false, "auth-recover", "-subject", sub, "-email", "other@example.test", "-confirm")
	call(me, nil, 200)
	expired := issue()
	call(me, nil, 401)
	_, err = db.Exec(ctx, "UPDATE "+schema+"_auth.pilot_accounts SET emergency_expires=now()")
	check(err)
	redeem := func(v view, code string, status int) {
		t.Helper()
		call(root+"recover/start", url.Values{"csrf": {v.CSRF}, "recovery_code": {code}}, status)
		call(me, nil, 401)
	}
	redeem(login(), expired, 401)
	previous := issue()
	current := issue()
	call(root+"login", url.Values{"identifier": {email}, "password": {current}}, 401)
	v = login()
	// Make a previously unused time step available to isolate the
	// emergency restriction from the normal TOTP replay check.
	_, err = db.Exec(ctx, "UPDATE "+schema+"_auth.pilot_accounts SET last_totp_step=0")
	check(err)
	factor(v, otp(seed, 0), 401)
	call(me, nil, 401)
	call(root+"reset/request", url.Values{"identifier": {email}}, 200)
	var resets int
	check(db.QueryRow(ctx, "SELECT count(*) FROM "+schema+"_auth.pilot_flows WHERE purpose='reset_link'").Scan(&resets))
	if resets != 0 {
		t.Fatal("emergency recovery must require the existing password")
	}
	redeem(v, previous, 401)
	redeem(v, codes[0], 401)
	redeem(v, current, 200)
	v = call(root+"state", nil, 200)
	if v.Stage != "recover" || v.Seed == "" || v.Seed == seed {
		t.Fatal("replacement enrollment missing")
	}
	finish := func(code string, status int) {
		t.Helper()
		call(root+"recover", url.Values{"csrf": {v.CSRF}, "code": {code}}, status)
	}
	finish("invalid", 401)
	// Try the same emergency code from a second browser before completing MFA.
	originalJar := client.Jar
	client.Jar, _ = cookiejar.New(nil)
	redeem(login(), current, 401)
	client.Jar = originalJar
	call(me, nil, 401)
	finish(otp(v.Seed, -1), 200)
	if call(me, nil, 200).Subject != sub {
		t.Fatal("incorrect recovered subject")
	}
	jar, _ = cookiejar.New(nil)
	client.Jar = jar
	again := login()
	redeem(again, current, 401)
	factor(again, otp(v.Seed, 0), 200)
	if call(me, nil, 200).Subject != sub {
		t.Fatal("identity mismatch after reauthentication")
	}
	t.Log("emergency recovery verified with password, one-time code and mandatory replacement MFA")
}
