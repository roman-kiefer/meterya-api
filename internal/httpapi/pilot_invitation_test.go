package httpapi

import (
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
	"github.com/jackc/pgx/v5"
	"github.com/pquerna/otp/totp"
	"meterya.local/api/internal/auth"
	"meterya.local/api/internal/store"
	"meterya.local/api/internal/testsupport"
)

func TestPilotInvitationMailpit(t *testing.T) {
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
	a := &auth.Auth{Store: db, Origin: "http://localhost:8080"}
	check(a.EnablePilot("migration", "pilot", auth.Random(), base64.RawStdEncoding.EncodeToString(make([]byte, 32))))
	a.Pilot.InvitationsEnabled = true
	a.Pilot.ResetEnabled = true
	s := Server{Store: db, Auth: a}
	handler := s.Handler()
	admin := store.Session{Subject: "admin", Email: "admin@example.test", ACR: "2", CSRF: auth.Random(), Expires: time.Now().Add(time.Hour)}
	ws, err := db.Bootstrap(ctx, "Home", admin.Subject, admin.Email)
	check(err)
	adminToken := auth.Random()
	check(db.SaveLegacySession(ctx, adminToken, admin))
	email := uuid.NewString() + "@example.test"
	password := auth.Random()
	adminPost := func(workspace, path, body string, want int) invitation {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/v1/workspaces/"+workspace+"/invitations"+path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "meterya_session", Value: adminToken})
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", a.Origin)
		r.Header.Set("X-CSRF-Token", admin.CSRF)
		r.Header.Set("Idempotency-Key", uuid.NewString())
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("admin status %d", w.Code)
		}
		var i invitation
		check(json.Unmarshal(w.Body.Bytes(), &i))
		return i
	}
	type view struct{ Stage, CSRF, Seed, Subject, Email string }
	cookies := map[string]*http.Cookie{}
	call := func(path string, data url.Values, want int) view {
		t.Helper()
		method := "POST"
		if data == nil {
			method = "GET"
		}
		r := httptest.NewRequest(method, path, strings.NewReader(data.Encode()))
		for _, c := range cookies {
			r.AddCookie(c)
		}
		r.Header.Set("Origin", a.Origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Accept", "application/json")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s status %d, want %d", path, w.Code, want)
		}
		for _, c := range w.Result().Cookies() {
			if c.Value == "" {
				delete(cookies, c.Name)
			} else {
				if !c.HttpOnly {
					t.Fatal("non-HttpOnly auth cookie")
				}
				cookies[c.Name] = c
			}
		}
		var v view
		if want == 200 {
			check(json.Unmarshal(w.Body.Bytes(), &v))
		}
		return v
	}
	invite := func(workspace string) invitation {
		i := adminPost(workspace, "", `{"email":"`+email+`","role":"MODERATOR"}`, 201)
		if i.Status != "SENT" {
			t.Fatal("delivery failed")
		}
		return i
	}
	link := func() url.Values { return url.Values{"token": {testsupport.MailpitToken(t, email, "invite")}} }
	const open = "/auth/pilot/invitation"
	const me = "/api/v1/me"
	setup := func(token url.Values) url.Values {
		if call(open, token, 200).Stage != "refresh" {
			t.Fatal("expected setup")
		}
		v := call("/auth/pilot/state", nil, 200)
		if v.Stage != "enroll" || v.Seed == "" {
			t.Fatal("no enrollment")
		}
		otp, err := totp.GenerateCode(v.Seed, time.Now())
		check(err)
		return url.Values{"csrf": {v.CSRF}, "password": {password}, "code": {otp}}
	}
	expired := invite(ws)
	expiredToken := link()
	expiredForm := setup(expiredToken)
	_, err = db.Pool.Exec(ctx, "UPDATE invitations SET expires_at=now()-interval '1 minute' WHERE id=$1", expired.ID)
	check(err)
	call(open, expiredToken, 400)
	call("/auth/pilot/enroll", expiredForm, 401)
	adminPost(ws, "/"+expired.ID+"/revoke", `{"expected_version":1}`, 200)
	i := invite(ws)
	original := link()
	form := setup(original)
	adminPost(ws, "/"+i.ID+"/retry", `{"expected_version":1}`, 200)
	call(open, original, 400)
	call("/auth/pilot/enroll", form, 401)
	retry := link()
	form = setup(retry)
	adminPost(ws, "/"+i.ID+"/revoke", `{"expected_version":2}`, 200)
	call("/auth/pilot/enroll", form, 401)
	call(open, retry, 400)
	invite(ws)
	token := link()
	form = setup(token)
	state := call("/auth/pilot/state", nil, 200)
	valid, err := totp.GenerateCode(state.Seed, time.Now())
	check(err)
	form.Set("code", "wrong")
	call("/auth/pilot/enroll", form, 400)
	login := url.Values{"identifier": {email}, "password": {password}}
	call("/auth/pilot/login", login, 401)
	call(me, nil, 401)
	if _, err = db.LocalAccount(ctx, email, "migration"); err != pgx.ErrNoRows {
		t.Fatal("account before MFA")
	}
	var member bool
	check(db.Pool.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM members WHERE email=$1)", email).Scan(&member))
	if member {
		t.Fatal("membership before MFA")
	}
	form.Set("code", valid)
	if call("/auth/pilot/enroll", form, 200).Stage != "login" {
		t.Fatal("must sign in after enrollment")
	}
	call(open, token, 400)
	call(me, nil, 401)
	factor := call("/auth/pilot/login", login, 200)
	if factor.Stage != "factor" {
		t.Fatal("missing second factor")
	}
	call(me, nil, 401)
	call("/auth/pilot/factor", url.Values{"csrf": {factor.CSRF}, "code": {valid}}, 401)
	call(me, nil, 401)
	otp, err := totp.GenerateCode(state.Seed, time.Now())
	if otp == valid {
		otp, err = totp.GenerateCode(state.Seed, time.Now().Add(30*time.Second))
	}
	check(err)
	call("/auth/pilot/factor", url.Values{"csrf": {factor.CSRF}, "code": {otp}}, 200)
	user := call(me, nil, 200)
	if user.Email != email || !strings.HasPrefix(user.Subject, "local:") {
		t.Fatal("incorrect local identity")
	}
	other, err := db.Bootstrap(ctx, "Other", admin.Subject, admin.Email)
	check(err)
	invite(other)
	existing := link()
	saved := cookies
	cookies = map[string]*http.Cookie{}
	if call(open, existing, 200).Stage != "inviteLogin" {
		t.Fatal("existing account allowed re-enrollment")
	}
	cookies = saved
	if call(open, existing, 200).Stage != "complete" {
		t.Fatal("acceptance failed")
	}
	for _, workspace := range []string{ws, other} {
		role, err := db.Role(ctx, workspace, user.Subject)
		check(err)
		if role != "MODERATOR" {
			t.Fatal("incorrect role")
		}
	}
}
