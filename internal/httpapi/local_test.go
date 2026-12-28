package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/pquerna/otp/totp"
	"meterya.local/api/internal/auth"
	"meterya.local/api/internal/store"
	"meterya.local/api/internal/testsupport"
)

func TestLocalRoutesWithoutProvider(t *testing.T) {
	a, err := auth.NewLocal(nil, "http://localhost:8080", base64.RawStdEncoding.EncodeToString(make([]byte, 32)), auth.LocalMail{Mailpit: true})
	if err != nil {
		t.Fatal(err)
	}
	handler := (&Server{Auth: a}).Handler()
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{"GET", "/auth/login", 303}, {"GET", "/auth/callback", 404}, {"GET", "/auth/pilot/callback", 404}, {"POST", "/auth/pilot/start", 404}, {"GET", "/api/v1/me", 401},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.AddCookie(&http.Cookie{Name: "meterya_session", Value: "legacy"})
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != tc.status || tc.status == 303 && w.Header().Get("Location") != "/pilot" {
			t.Fatalf("%s: %d", tc.path, w.Code)
		}
	}
}

func TestLocalBootstrapMailpit(t *testing.T) {
	if os.Getenv("TEST_MAILPIT") != "true" {
		t.Skip("requires local Mailpit")
	}
	db := invitationStore(t)
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	a, err := auth.NewLocal(db, "http://localhost:8080", base64.RawStdEncoding.EncodeToString(make([]byte, 32)), auth.LocalMail{Mailpit: true})
	check(err)
	handler := (&Server{Store: db, Auth: a}).Handler()
	email := uuid.NewString() + "@example.test"
	issue := func() string {
		check(a.BootstrapLocal(ctx, "Local", email))
		return testsupport.MailpitToken(t, email, "invite")
	}
	var flow *http.Cookie
	call := func(path string, data url.Values, status int) map[string]any {
		t.Helper()
		method := "POST"
		if data == nil {
			method = "GET"
		}
		r := httptest.NewRequest(method, "/auth/pilot/"+path, strings.NewReader(data.Encode()))
		if flow != nil {
			r.AddCookie(flow)
		}
		r.Header.Set("Accept", "application/json")
		r.Header.Set("Origin", a.Origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != status {
			t.Fatalf("%s status %d, want %d", path, w.Code, status)
		}
		for _, c := range w.Result().Cookies() {
			if c.Name == "meterya_pilot_flow" {
				flow = c
			}
			if c.Name == "meterya_pilot_session" && c.Value != "" {
				t.Fatal("bootstrap created session")
			}
		}
		var view map[string]any
		if status == 200 {
			check(json.Unmarshal(w.Body.Bytes(), &view))
		}
		return view
	}
	open := func(token string, status int) { call("invitation", url.Values{"token": {token}}, status) }
	form := func() url.Values {
		state := call("state", nil, 200)
		code, err := totp.GenerateCode(state["seed"].(string), time.Now())
		check(err)
		return url.Values{"csrf": {state["csrf"].(string)}, "password": {auth.Random()}, "code": {code}}
	}
	first := issue()
	open(first, 200)
	stale := form()
	second := issue()
	open(first, 400)
	call("enroll", stale, 401)
	open(second, 200)
	valid := form()
	code := valid.Get("code")
	valid.Set("code", "wrong")
	call("enroll", valid, 400)
	var count int
	check(db.Pool.QueryRow(ctx, "SELECT count(*) FROM workspaces").Scan(&count))
	if count != 0 {
		t.Fatal("workspace before MFA")
	}
	valid.Set("code", code)
	if call("enroll", valid, 200)["local_only"] != true {
		t.Fatal("expected local login")
	}
	open(second, 400)
	if a.BootstrapLocal(ctx, "Again", email) == nil {
		t.Fatal("initialization was repeated")
	}
	account, err := db.LocalAccount(ctx, email, "")
	check(err)
	admin, err := db.IsAdmin(ctx, account.Subject)
	check(err)
	worker, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); a.Pilot.RunSecurityMail(worker) }()
	defer func() { stop(); <-done }()
	title, body := testsupport.MailpitMessage(t, email)
	if title != "Meterya security notice" || !strings.Contains(body, "Local sign-in and two-factor authentication were enabled.") || strings.Contains(body, valid.Get("password")) {
		t.Fatal("unexpected bootstrap notice")
	}
	if !admin {
		t.Fatal("missing administrator role")
	}
	check(db.SaveLegacySession(ctx, "legacy", store.Session{Subject: "unrelated", Email: "another@example.test", Expires: time.Now().Add(time.Hour)}))
	r := httptest.NewRequest("GET", "/api/v1/me", nil)
	r.AddCookie(&http.Cookie{Name: "meterya_session", Value: "legacy"})
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatal("accepted a legacy session")
	}
}
