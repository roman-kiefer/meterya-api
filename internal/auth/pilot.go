package auth

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jackc/pgx/v5"
	"github.com/pquerna/otp/totp"
	"golang.org/x/crypto/argon2"
	"golang.org/x/oauth2"

	"meterya.local/api/internal/store"
)

const (
	pilotPath     = "/auth/pilot"
	pilotLifetime = 5 * time.Minute
)

type Pilot struct {
	cohort             map[string]bool
	operator           string
	delivery           LocalMail
	InvitationsEnabled bool
	auth               *Auth
	subject            string
	oauth              oauth2.Config
	secrets            cipher.AEAD
	webauthn           *webauthn.WebAuthn
	ResetEnabled       bool
	hashSlots          chan struct{}
	loginHashes        sync.Map
	blocked            map[string]struct{}
}

// EnablePilot opts in exactly one existing subject and a separately bound
// Keycloak client. The client must use the required-password and guarded
// WebAuthn flow described in the pilot runbook.
func (a *Auth) EnablePilot(subject, clientID, clientSecret, encryptionKey string) error {
	return a.enableLocalCredentials(subject, clientID, clientSecret, encryptionKey, false)
}
func (a *Auth) enableLocalCredentials(subject, clientID, clientSecret, encryptionKey string, bridge bool) error {
	if !a.LocalOnly && subject == "" && clientID == "" && clientSecret == "" && encryptionKey == "" {
		return nil
	}
	origin, err := publicOrigin(a.Origin)
	if err != nil {
		return err
	}
	if !a.LocalOnly && ((!bridge && subject == "") || clientID == "" || clientID == a.OAuth.ClientID || clientSecret == "") {
		return errors.New("authentication pilot requires a subject and separate OIDC client credentials")
	}
	key, err := base64.RawStdEncoding.DecodeString(encryptionKey)
	if err != nil || len(key) != 32 {
		return errors.New("authentication requires a 32-byte unpadded base64 encryption key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return err
	}
	secrets, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return err
	}
	config := a.OAuth
	config.ClientID = clientID
	config.ClientSecret = clientSecret
	config.RedirectURL = a.Origin + pilotPath + "/callback"
	passkeys, err := newPilotWebAuthn(a.Origin, origin.Hostname())
	if err != nil {
		return err
	}
	a.Pilot = &Pilot{delivery: LocalMail{Mailpit: true, Address: "mailpit:1025", From: "meterya@example.test"}, auth: a, subject: subject, oauth: config, secrets: secrets, webauthn: passkeys, hashSlots: make(chan struct{}, 2)}
	return nil
}

func (p *Pilot) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+pilotPath, p.home)
	mux.HandleFunc("GET "+pilotPath+"/state", p.state)
	mux.HandleFunc("GET "+pilotPath+"/availability", p.availability)
	if !p.auth.LocalOnly {
		mux.HandleFunc("POST "+pilotPath+"/start", p.start)
		mux.HandleFunc("GET "+pilotPath+"/callback", p.callback)
	}
	mux.HandleFunc("GET "+pilotPath+"/enroll", p.enrollment)
	mux.HandleFunc("POST "+pilotPath+"/enroll", p.enroll)
	mux.HandleFunc("POST "+pilotPath+"/login", p.login)
	mux.HandleFunc("GET "+pilotPath+"/factor", p.factor)
	mux.HandleFunc("POST "+pilotPath+"/factor", p.finishLogin)
	mux.HandleFunc("POST "+pilotPath+"/account/{action}", p.manageAccount)
	p.registerPasskeyRoutes(mux)
	p.registerRecoveryRoutes(mux)
	if p.InvitationsEnabled {
		mux.HandleFunc("POST "+pilotPath+"/invitation", p.openInvitation)
	}
	if p.ResetEnabled {
		mux.HandleFunc("POST "+pilotPath+"/reset/request", p.requestReset)
		mux.HandleFunc("POST "+pilotPath+"/reset/start", p.startReset)
	}
}

func (p *Pilot) cookieName(purpose string) string {
	name := "meterya_pilot_" + purpose
	if p.auth.Secure {
		return "__Host-" + name
	}
	return name
}

func (p *Pilot) setFlow(w http.ResponseWriter, token string) {
	p.auth.cookie(w, p.cookieName("flow"), token, int(pilotLifetime.Seconds()))
}

func (p *Pilot) legacy(r *http.Request) (store.Session, string, error) {
	if p.auth.LocalOnly {
		return store.Session{}, "", http.ErrNoCookie
	}
	cookie, err := r.Cookie("meterya_session")
	if err != nil {
		return store.Session{}, "", err
	}
	session, err := p.auth.Store.Session(r.Context(), cookie.Value)
	if err != nil {
		return store.Session{}, "", err
	}
	if !p.canMigrate(r.Context(), session.Subject) {
		return store.Session{}, "", pgx.ErrNoRows
	}
	return session, store.Hash(cookie.Value), nil
}

func pilotEqual(a, b string) bool {
	return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (p *Pilot) post(w http.ResponseWriter, r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if r.Header.Get("Origin") != p.auth.Origin || err != nil || mediaType != "application/x-www-form-urlencoded" {
		http.Error(w, "INVALID_PILOT_REQUEST", http.StatusForbidden)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err = r.ParseForm(); err != nil {
		http.Error(w, "INVALID_PILOT_REQUEST", http.StatusBadRequest)
		return false
	}
	return true
}

func (p *Pilot) allow(w http.ResponseWriter, r *http.Request, subject, purpose string, limit int) bool {
	return p.allowScope(w, r, store.AccountScope(subject), purpose, limit)
}

func attemptScope(subject, identifier string) string {
	if subject != "" {
		return store.AccountScope(subject)
	}
	// Bound database growth for identifiers with no account.
	return "unknown:" + store.Hash(identifier)[:2]
}

func (p *Pilot) allowScope(w http.ResponseWriter, r *http.Request, scope, purpose string, limit int) bool {
	allowed, err := p.auth.Store.AllowPilotAttempt(r.Context(), purpose, scope, limit)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return false
	}
	if !allowed {
		slog.Warn("authentication throttled", "stage", purpose)
		pilotPage(w, r, http.StatusTooManyRequests, "error", "Too many attempts. Try again in five minutes.", "", "")
	}
	return allowed
}

func (p *Pilot) home(w http.ResponseWriter, r *http.Request) {
	if session, err := p.auth.Session(r); err == nil && session.Local {
		http.Redirect(w, r, pilotPath+"/security", http.StatusSeeOther)
		return
	}
	if _, _, err := p.currentFlow(r, "recovery"); err == nil {
		http.Redirect(w, r, pilotPath+"/recover", http.StatusSeeOther)
		return
	}
	session, _, err := p.legacy(r)
	if err == nil {
		providerURL, parseErr := url.Parse(p.oauth.Endpoint.AuthURL)
		if parseErr != nil || providerURL.Host == "" || (providerURL.Scheme != "https" && providerURL.Scheme != "http") {
			http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
			return
		}
		// Chromium checks the target of the cross-origin redirect after the form POST.
		w.Header().Set("Content-Security-Policy", pilotCSP(providerURL.Scheme+"://"+providerURL.Host))
		pilotPage(w, r, http.StatusOK, "start", "", session.CSRF, "")
		return
	}
	renderPilotPage(w, r, 200, pilotView{Stage: "login", LocalOnly: p.auth.LocalOnly, ResetEnabled: p.ResetEnabled})
}

// The Flutter route reloads after OIDC navigation. Derive its current step
// from the server-side flow and cookies rather than from URL parameters.
func (p *Pilot) state(w http.ResponseWriter, r *http.Request) {
	if !pilotJSON(r) {
		http.Error(w, "JSON_REQUIRED", http.StatusNotAcceptable)
		return
	}
	if f, _, err := p.currentFlow(r, "enrollment"); err == nil && f.InvitationHash != "" {
		p.enrollment(w, r)
		return
	}
	if f, _, err := p.currentFlow(r, "reset"); err == nil {
		p.renderFactor(w, r, 200, f, "")
		return
	}
	if session, err := p.auth.Session(r); err == nil && session.Local {
		p.passkeySettings(w, r)
		return
	}
	if _, _, err := p.currentFlow(r, "recovery"); err == nil {
		p.recoveryPage(w, r)
		return
	}
	if _, _, err := p.currentFlow(r, "enrollment"); err == nil {
		p.enrollment(w, r)
		return
	}
	if _, _, err := p.currentFlow(r, "login"); err == nil {
		p.factor(w, r)
		return
	}
	p.home(w, r)
}

func (p *Pilot) availability(w http.ResponseWriter, r *http.Request) {
	session, err := p.auth.Session(r)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{
		"enabled": true, "local_only": p.auth.LocalOnly, "local": err == nil && session.Local,
		"account": err == nil && (session.Local || p.canMigrate(r.Context(), session.Subject)),
	})
}

func (p *Pilot) start(w http.ResponseWriter, r *http.Request) {
	if !p.post(w, r) {
		return
	}
	session, legacyHash, err := p.legacy(r)
	if err != nil || !pilotEqual(r.PostForm.Get("csrf"), session.CSRF) {
		http.Error(w, "PILOT_SESSION_REQUIRED", http.StatusForbidden)
		return
	}
	if !p.allow(w, r, session.Subject, "migration", 10) {
		return
	}
	state := Random()
	now := time.Now()
	flow := store.PilotFlow{Purpose: "migration", Subject: session.Subject, LegacySessionHash: legacyHash,
		Email: session.Email, Nonce: Random(), Verifier: oauth2.GenerateVerifier(), StartedAt: now, ExpiresAt: now.Add(pilotLifetime)}
	if err = p.auth.Store.SavePilotFlow(r.Context(), state, flow); err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	p.setFlow(w, state)
	location := p.oauth.AuthCodeURL(state, oidc.Nonce(flow.Nonce), oauth2.S256ChallengeOption(flow.Verifier),
		oauth2.SetAuthURLParam("prompt", "login"), oauth2.SetAuthURLParam("max_age", "0"))
	if pilotJSON(r) {
		p.auth.cookie(w, p.cookieName("ui"), state, int(pilotLifetime.Seconds()))
		pilotJSONResponse(w, http.StatusOK, pilotView{Stage: "redirect", Location: location})
		return
	}
	http.Redirect(w, r, location, http.StatusSeeOther)
}

func (p *Pilot) callback(w http.ResponseWriter, r *http.Request) {
	state := r.URL.Query().Get("state")
	cookie, err := r.Cookie(p.cookieName("flow"))
	session, legacyHash, legacyErr := p.legacy(r)
	if err != nil || legacyErr != nil || !pilotEqual(state, cookie.Value) {
		authFailure(w, "PILOT_STATE")
		return
	}
	flow, err := p.auth.Store.ConsumePilotMigration(r.Context(), state, legacyHash, session.Subject)
	ui, uiErr := r.Cookie(p.cookieName("ui"))
	p.auth.cookie(w, p.cookieName("flow"), "", -1)
	p.auth.cookie(w, p.cookieName("ui"), "", -1)
	if err != nil || r.URL.Query().Get("code") == "" {
		authFailure(w, "PILOT_STATE_EXPIRED_OR_USED")
		return
	}
	username, err := p.migrationIdentity(r.Context(), flow, r.URL.Query().Get("code"))
	if err != nil {
		authFailure(w, "PILOT_IDENTITY_VERIFICATION")
		return
	}
	secret, err := p.newPilotTOTPSecret(flow.Subject, flow.Email)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	value := Random()
	next := store.PilotFlow{Purpose: "enrollment", Subject: flow.Subject, LegacySessionHash: legacyHash,
		Email: flow.Email, Username: username, CSRF: Random(),
		TOTPSecret: secret,
		StartedAt:  time.Now(), ExpiresAt: time.Now().Add(pilotLifetime)}
	if err = p.auth.Store.SavePilotFlow(r.Context(), value, next); err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	p.setFlow(w, value)
	if uiErr == nil && pilotEqual(ui.Value, state) {
		http.Redirect(w, r, "/pilot", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, pilotPath+"/enroll", http.StatusSeeOther)
}

func (p *Pilot) newPilotTOTPSecret(subject, email string) ([]byte, error) {
	key, err := totp.Generate(totp.GenerateOpts{Issuer: "Meterya Pilot", AccountName: email})
	if err != nil {
		return nil, err
	}
	return p.secrets.Seal(nil, nil, []byte(key.Secret()), []byte(subject)), nil
}

// Only the dedicated migration executions emit these AMR values. Ordinary
// realm MFA, including an OTP or an SSO cookie, is insufficient.
func migrationProof(methods []string) bool {
	if len(methods) != 2 {
		return false
	}
	const password, passkey = "meterya-password", "meterya-passkey"
	return methods[0] == password && methods[1] == passkey ||
		methods[1] == password && methods[0] == passkey
}

func (p *Pilot) migrationIdentity(ctx context.Context, flow store.PilotFlow, code string) (string, error) {
	ctx = oidc.ClientContext(context.WithValue(ctx, oauth2.HTTPClient, p.auth.Client), p.auth.Client)
	token, err := p.oauth.Exchange(ctx, code, oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		return "", err
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok {
		return "", errors.New("missing migration ID token")
	}
	id, err := p.auth.Provider.Verifier(&oidc.Config{ClientID: p.oauth.ClientID}).Verify(ctx, raw)
	if err != nil {
		return "", err
	}
	var claims struct {
		Email         string   `json:"email"`
		EmailVerified bool     `json:"email_verified"`
		Username      string   `json:"preferred_username"`
		AuthTime      int64    `json:"auth_time"`
		Methods       []string `json:"amr"`
	}
	if err = id.Claims(&claims); err != nil {
		return "", err
	}
	now := time.Now()
	if !migrationProof(claims.Methods) || id.Subject != flow.Subject || !pilotEqual(flow.Nonce, id.Nonce) ||
		len(id.Audience) != 1 || id.Audience[0] != p.oauth.ClientID ||
		!claims.EmailVerified || !strings.EqualFold(claims.Email, flow.Email) || flow.Email == "" ||
		claims.AuthTime < flow.StartedAt.Unix() || claims.AuthTime > now.Add(5*time.Second).Unix() ||
		now.Sub(time.Unix(claims.AuthTime, 0)) > pilotLifetime {
		return "", errors.New("migration identity does not match the fresh request")
	}
	username := normalizePilotID(claims.Username)
	if username == "" {
		username = normalizePilotID(flow.Email)
	}
	return username, nil
}

func (p *Pilot) currentFlow(r *http.Request, purpose string) (store.PilotFlow, string, error) {
	cookie, err := r.Cookie(p.cookieName("flow"))
	if err != nil {
		return store.PilotFlow{}, "", err
	}
	flow, err := p.auth.Store.PilotFlow(r.Context(), cookie.Value, purpose)
	if err == nil && purpose == "enrollment" && flow.InvitationHash != "" {
		if (flow.MemberSetup() && !p.cohort[flow.Subject]) || !p.InvitationsEnabled || (!p.auth.LocalOnly && strings.HasPrefix(flow.Subject, "local:first:")) {
			return store.PilotFlow{}, "", pgx.ErrNoRows
		}
		return flow, cookie.Value, nil
	}
	if err != nil || (!p.acceptsLocalSubject(r.Context(), flow.Subject) && purpose != "enrollment") {
		return store.PilotFlow{}, "", pgx.ErrNoRows
	}
	if purpose == "enrollment" {
		session, legacyHash, err := p.legacy(r)
		if err != nil || session.Subject != flow.Subject || !pilotEqual(legacyHash, flow.LegacySessionHash) {
			return store.PilotFlow{}, "", pgx.ErrNoRows
		}
	}
	return flow, cookie.Value, nil
}

func (p *Pilot) enrollment(w http.ResponseWriter, r *http.Request) {
	flow, _, err := p.currentFlow(r, "enrollment")
	if err != nil {
		pilotPage(w, r, http.StatusUnauthorized, "error", "Enrollment expired. Start migration again.", "", "")
		return
	}
	if flow.MemberSetup() {
		renderPilotPage(w, r, 200, pilotView{Stage: "enroll", CSRF: flow.CSRF, Passkey: true, PasskeyOnly: true})
		return
	}
	seed, err := p.secrets.Open(nil, nil, flow.TOTPSecret, []byte(flow.Subject))
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	renderPilotPage(w, r, http.StatusOK, pilotView{Stage: "enroll", CSRF: flow.CSRF, Seed: string(seed), Passkey: flow.InvitationHash == "" && pilotJSON(r)})
}

func (p *Pilot) enroll(w http.ResponseWriter, r *http.Request) {
	if !p.post(w, r) {
		return
	}
	flow, value, err := p.currentFlow(r, "enrollment")
	if err != nil || flow.MemberSetup() || !pilotEqual(r.PostForm.Get("csrf"), flow.CSRF) {
		authFailure(w, "PILOT_ENROLLMENT_STATE")
		return
	}
	if !p.allow(w, r, flow.Subject, "enrollment", 10) {
		return
	}
	seed, err := p.secrets.Open(nil, nil, flow.TOTPSecret, []byte(flow.Subject))
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	password := r.PostForm.Get("password")
	now := time.Now()
	step, valid := pilotTOTPStep(r.PostForm.Get("code"), string(seed), now)
	if !valid || !p.acceptPassword(password, flow.Email, flow.Username) {
		pilotPage(w, r, http.StatusBadRequest, "enroll", "Use a unique 15–128 character password and a valid authenticator code. Avoid common or compromised passwords.", flow.CSRF, string(seed))
		return
	}
	hash, ok := p.passwordHash(password, randBytes(16))
	if !ok {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	if flow.InvitationHash != "" {
		err = p.auth.Store.ActivateInvitation(r.Context(), value, flow, hash, step)
	} else {
		err = p.auth.Store.ActivatePilotAccount(r.Context(), value, flow, hash, step)
	}
	if err != nil {
		authFailure(w, "PILOT_ACTIVATION")
		return
	}
	p.auth.ClearSessionCookies(w)
	renderPilotPage(w, r, http.StatusOK, pilotView{Stage: "login", LocalOnly: p.auth.LocalOnly, ResetEnabled: p.ResetEnabled, Notice: "enrolled",
		Message: "Enrollment complete. Sign in with your new password and the next authenticator code."})
}

func normalizePilotID(value string) string {
	return strings.ToLower(strings.TrimSpace(value))
}

func randBytes(n int) []byte {
	value := make([]byte, n)
	_, _ = rand.Read(value)
	return value
}

func (p *Pilot) passwordHash(password string, salt []byte) (store.PilotAccount, bool) {
	select {
	case p.hashSlots <- struct{}{}:
		defer func() { <-p.hashSlots }()
	default:
		return store.PilotAccount{}, false
	}
	return store.PilotAccount{Salt: salt, PasswordHash: argon2.IDKey([]byte(password), salt, 3, 64*1024, 1, 32), PasswordVersion: 1}, true
}

func pilotTOTPStep(code, seed string, now time.Time) (int64, bool) {
	// Match the exact time step so consuming an adjacent code stays single-use.
	step := now.Unix() / 30
	for _, candidate := range []int64{step, step - 1, step + 1} {
		expected, err := totp.GenerateCode(seed, time.Unix(candidate*30, 0))
		if err == nil && pilotEqual(code, expected) {
			return candidate, true
		}
	}
	return 0, false
}

func (p *Pilot) login(w http.ResponseWriter, r *http.Request) {
	if !p.post(w, r) {
		return
	}
	identifier := normalizePilotID(r.PostForm.Get("identifier"))
	account, err := p.auth.Store.LocalAccount(r.Context(), identifier, p.subject)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	scope := attemptScope(account.Subject, identifier)
	if !p.allowScope(w, r, scope, "password", 12) {
		return
	}
	salt := account.Salt
	if err != nil {
		salt = make([]byte, 16)
	}
	// One login per subject can use a hash slot at a time on this replica.
	if _, busy := p.loginHashes.LoadOrStore(scope, struct{}{}); busy {
		w.Header().Set("Retry-After", "1")
		pilotPage(w, r, http.StatusTooManyRequests, "error", "Sign-in in progress. Try again shortly.", "", "")
		return
	}
	defer p.loginHashes.Delete(scope)
	computed, ok := p.passwordHash(r.PostForm.Get("password"), salt)
	if !ok {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	if err != nil || (identifier != account.Email && identifier != account.Username) ||
		computed.PasswordVersion != account.PasswordVersion || subtle.ConstantTimeCompare(computed.PasswordHash, account.PasswordHash) != 1 {
		slog.Warn("authentication failed", "stage", "password")
		renderPilotPage(w, r, 401, pilotView{Stage: "login", LocalOnly: p.auth.LocalOnly, Message: "Sign-in failed."})
		return
	}
	value := Random()
	now := time.Now()
	flow := store.PilotFlow{Purpose: "login", Subject: account.Subject, CSRF: Random(), StartedAt: now, ExpiresAt: now.Add(pilotLifetime)}
	if err = p.auth.Store.SavePilotPasswordProof(r.Context(), value, flow, account); err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	p.setFlow(w, value)
	if pilotJSON(r) {
		p.renderFactor(w, r, http.StatusOK, flow, "")
		return
	}
	http.Redirect(w, r, pilotPath+"/factor", http.StatusSeeOther)
}

func (p *Pilot) factor(w http.ResponseWriter, r *http.Request) {
	flow, _, err := p.currentFlow(r, "login")
	if err != nil {
		pilotPage(w, r, http.StatusUnauthorized, "error", "Sign-in expired. Start again.", "", "")
		return
	}
	p.renderFactor(w, r, http.StatusOK, flow, "")
}

func (p *Pilot) renderFactor(w http.ResponseWriter, r *http.Request, status int, flow store.PilotFlow, message string) {
	keys, err := p.auth.Store.PilotPasskeys(r.Context(), flow.Subject)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	count, err := p.auth.Store.PilotRecoveryCodeCount(r.Context(), flow.Subject)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	account, err := p.auth.Store.PilotAccount(r.Context(), flow.Subject)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", 503)
		return
	}
	renderPilotPage(w, r, status, pilotView{Stage: "factor", PasskeyOnly: len(account.TOTPSecret) == 0, Reset: flow.Reset, Message: message, CSRF: flow.CSRF, Passkey: len(keys) > 0, RecoveryCount: count})
}

func (p *Pilot) finishLogin(w http.ResponseWriter, r *http.Request) {
	if !p.post(w, r) {
		return
	}
	flow, value, err := p.factorFlow(r)
	if err != nil || !pilotEqual(r.PostForm.Get("csrf"), flow.CSRF) {
		authFailure(w, "PILOT_LOGIN_STATE")
		return
	}
	if !p.allow(w, r, flow.Subject, "totp", 12) {
		return
	}
	account, err := p.auth.Store.PilotAccount(r.Context(), flow.Subject)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	if len(account.TOTPSecret) == 0 {
		authFailure(w, "PILOT_TOTP_UNAVAILABLE")
		return
	}
	seed, err := p.secrets.Open(nil, nil, account.TOTPSecret, []byte(flow.Subject))
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	step, valid := pilotTOTPStep(r.PostForm.Get("code"), string(seed), time.Now())
	if !valid {
		slog.Warn("authentication failed", "stage", "totp")
		p.renderFactor(w, r, http.StatusUnauthorized, flow, "Use a new valid authenticator code.")
		return
	}
	sessionToken, session := newPilotSession(account.Subject)
	if flow.Reset {
		err = p.auth.Store.CompletePilotReset(r.Context(), value, flow.Subject, account.TOTPSecret, step, nil)
	} else {
		err = p.auth.Store.CompletePilotLogin(r.Context(), value, sessionToken, session, account.TOTPSecret, step)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		slog.Warn("authentication failed", "stage", "totp")
		p.renderFactor(w, r, http.StatusUnauthorized, flow, "Use a new valid authenticator code.")
		return
	}
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	if flow.Reset {
		p.resetDone(w)
		return
	}
	p.setSession(w, sessionToken)
	if pilotJSON(r) {
		pilotJSONResponse(w, http.StatusOK, pilotView{Stage: "complete"})
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func newPilotSession(subject string) (string, store.Session) {
	return Random(), store.Session{Subject: subject, CSRF: Random(), Expires: time.Now().Add(8 * time.Hour)}
}

func (p *Pilot) setSession(w http.ResponseWriter, token string) {
	p.auth.ClearSessionCookies(w)
	p.auth.cookie(w, p.cookieName("session"), token, 8*60*60)
}

var pilotTemplate = template.Must(template.New("pilot").Parse(`<!doctype html>
<html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Meterya account security</title>
<main><h1>Meterya account security</h1>
{{if .Message}}<p role="status">{{.Message}}</p>{{end}}
{{if eq .Stage "start"}}
<form method="post" action="/auth/pilot/start"><input type="hidden" name="csrf" value="{{.CSRF}}">
<button>Verify your Keycloak account</button></form>
{{else if eq .Stage "enroll"}}
<p>Add a time-based account to your authenticator app with this setup key: <code id="totp-seed">{{.Seed}}</code></p>
<form method="post" action="/auth/pilot/enroll"><input type="hidden" name="csrf" value="{{.CSRF}}">
<p><label>New password <input name="password" type="password" autocomplete="new-password" required></label></p>
<p><label>Authenticator code <input name="code" inputmode="numeric" autocomplete="one-time-code" required></label></p>
<button>Activate local sign-in</button></form>
{{else if eq .Stage "login"}}
<form method="post" action="/auth/pilot/login">
<p><label>Username or verified email <input name="identifier" autocomplete="username" required></label></p>
<p><label>Password <input name="password" type="password" autocomplete="current-password" required></label></p>
<button>Sign in</button></form>{{if not .LocalOnly}}<p><a href="/auth/login">Sign in with Keycloak</a></p>{{end}}
{{else if eq .Stage "factor"}}
{{if .Passkey}}
<p><button type="button" hidden data-passkey-action="login" data-csrf="{{.CSRF}}">Use passkey</button></p>
{{end}}
{{if not .PasskeyOnly}}<form method="post" action="/auth/pilot/factor"><input type="hidden" name="csrf" value="{{.CSRF}}">
<p><label>Authenticator code <input name="code" inputmode="numeric" autocomplete="one-time-code" required></label></p>
<button>Verify code</button></form>{{end}}
{{if gt .RecoveryCount 0}}<details><summary>Use a recovery code</summary>
<form method="post" action="/auth/pilot/recover/start"><input type="hidden" name="csrf" value="{{.CSRF}}">
<p><label>Recovery code <input name="recovery_code" autocomplete="off" spellcheck="false" maxlength="35" required></label></p>
<button>Start recovery</button></form></details>{{end}}
{{else if eq .Stage "security"}}
<p>Registered passkeys: {{.PasskeyCount}}</p>
{{if .Passkey}}<p><button type="button" hidden data-passkey-action="register" data-csrf="{{.CSRF}}">Add passkey</button></p>{{end}}
<p>Unused recovery codes: {{.RecoveryCount}}</p>
{{if .ManageRecovery}}
<form method="post" action="/auth/pilot/recovery-codes"><input type="hidden" name="csrf" value="{{.CSRF}}">
{{if gt .RecoveryCount 0}}<p>A new set replaces your remaining recovery codes.</p>{{end}}
<button>Generate recovery codes</button></form>
{{end}}
<p><a href="/">Continue to Meterya</a></p>
{{else if eq .Stage "recovery-codes"}}
<p>Save these one-time codes somewhere safe. This is the only time they are displayed.</p>
<ol id="recovery-codes">{{range .RecoveryCodes}}<li><code>{{.}}</code></li>{{end}}</ol>
<p><a href="/auth/pilot/security">Back to pilot security</a></p>
{{else if eq .Stage "recover"}}
<p>Add a time-based account to your authenticator app with this replacement setup key: <code id="totp-seed">{{.Seed}}</code></p>
<p>Confirming the new authenticator replaces your previous second factors and recovery codes.</p>
<form method="post" action="/auth/pilot/recover"><input type="hidden" name="csrf" value="{{.CSRF}}">
<p><label>New authenticator code <input name="code" inputmode="numeric" autocomplete="one-time-code" required></label></p>
<button>Confirm new factor</button></form>
{{else}}<p><a href="/auth/pilot">Back to pilot sign-in</a></p>{{end}}
{{if .Passkey}}<p id="passkey-result" role="status"></p><script src="/auth/pilot/passkeys.js" defer></script>{{end}}
</main></html>`))

type pilotView struct {
	LocalOnly      bool                `json:"local_only,omitempty"`
	Sessions       []store.SessionInfo `json:"sessions,omitempty"`
	Keys           []store.PasskeyInfo `json:"keys,omitempty"`
	Reset          bool                `json:"reset,omitempty"`
	ResetEnabled   bool                `json:"reset_enabled,omitempty"`
	Stage          string              `json:"stage"`
	Message        string              `json:"-"`
	CSRF           string              `json:"csrf,omitempty"`
	Seed           string              `json:"seed,omitempty"`
	PasskeyOnly    bool                `json:"passkey_only,omitempty"`
	Passkey        bool                `json:"passkey,omitempty"`
	PasskeyCount   int                 `json:"passkey_count,omitempty"`
	ManageRecovery bool                `json:"manage_recovery,omitempty"`
	RecoveryCount  int                 `json:"recovery_count,omitempty"`
	RecoveryCodes  []string            `json:"codes,omitempty"`
	Location       string              `json:"location,omitempty"`
	Notice         string              `json:"notice,omitempty"`
}

func pilotJSON(r *http.Request) bool {
	return r.Header.Get("Accept") == "application/json"
}

func pilotJSONResponse(w http.ResponseWriter, status int, view pilotView) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(view)
}

func pilotPage(w http.ResponseWriter, r *http.Request, status int, stage, message, csrf, seed string) {
	renderPilotPage(w, r, status, pilotView{Stage: stage, Message: message, CSRF: csrf, Seed: seed})
}

func renderPilotPage(w http.ResponseWriter, r *http.Request, status int, view pilotView) {
	if pilotJSON(r) {
		pilotJSONResponse(w, status, view)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// Browsers send Origin: null for HTML form navigation from a no-referrer page.
	// Send only the origin so form POSTs can require an exact Origin without revealing paths.
	w.Header().Set("Referrer-Policy", "strict-origin")
	if w.Header().Get("Content-Security-Policy") == "" {
		policy := pilotCSP("")
		if view.Passkey {
			policy += "; script-src 'self'; connect-src 'self'"
		}
		w.Header().Set("Content-Security-Policy", policy)
	}
	w.WriteHeader(status)
	_ = pilotTemplate.Execute(w, view)
}

func pilotCSP(redirectOrigin string) string {
	targets := "'self'"
	if redirectOrigin != "" {
		targets += " " + redirectOrigin
	}
	return "default-src 'none'; form-action " + targets + "; base-uri 'none'; frame-ancestors 'none'"
}
