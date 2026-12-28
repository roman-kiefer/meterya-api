package auth

import (
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"meterya.local/api/internal/store"
)

const pilotRecoveryCodeCount = 8

func recoveryCodeHash(input string) (string, bool) {
	value := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(input), "-", ""))
	if len(value) != 32 {
		return "", false
	}
	if _, err := hex.DecodeString(value); err != nil {
		return "", false
	}
	return store.Hash("meterya pilot recovery code:" + value), true
}

func (p *Pilot) registerRecoveryRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST "+pilotPath+"/recovery-codes", p.generateRecoveryCodes)
	mux.HandleFunc("POST "+pilotPath+"/recover/start", p.beginRecovery)
	mux.HandleFunc("GET "+pilotPath+"/recover", p.recoveryPage)
	mux.HandleFunc("POST "+pilotPath+"/recover", p.confirmRecovery)
}

func (p *Pilot) generateRecoveryCodes(w http.ResponseWriter, r *http.Request) {
	if !p.post(w, r) {
		return
	}
	session, err := p.auth.Session(r)
	cookie, cookieErr := r.Cookie(p.cookieName("session"))
	if err != nil || cookieErr != nil || !recentPilotSignIn(session) || !pilotEqual(r.PostForm.Get("csrf"), session.CSRF) {
		http.Error(w, "RECENT_PILOT_SIGN_IN_REQUIRED", http.StatusForbidden)
		return
	}
	if !p.allow(w, r, session.Subject, "recovery_codes", 5) {
		return
	}
	var codes, hashes []string
	for range pilotRecoveryCodeCount {
		raw := hex.EncodeToString(randBytes(16))
		hash, _ := recoveryCodeHash(raw)
		codes = append(codes, strings.ToUpper(raw[:8]+"-"+raw[8:16]+"-"+raw[16:24]+"-"+raw[24:]))
		hashes = append(hashes, hash)
	}
	err = p.auth.Store.ReplacePilotRecoveryCodes(r.Context(), cookie.Value, session.Subject, hashes)
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "RECENT_PILOT_SIGN_IN_REQUIRED", http.StatusForbidden)
		return
	}
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	renderPilotPage(w, r, http.StatusOK, pilotView{Stage: "recovery-codes", RecoveryCodes: codes})
}

func (p *Pilot) beginRecovery(w http.ResponseWriter, r *http.Request) {
	if !p.post(w, r) {
		return
	}
	login, loginToken, err := p.factorFlow(r)
	if err != nil || !pilotEqual(r.PostForm.Get("csrf"), login.CSRF) {
		authFailure(w, "PILOT_LOGIN_STATE")
		return
	}
	if !p.allow(w, r, login.Subject, "recovery_code", 10) {
		return
	}
	hash, valid := recoveryCodeHash(r.PostForm.Get("recovery_code"))
	if !valid {
		slog.Warn("authentication failed", "stage", "recovery_code")
		p.renderFactor(w, r, http.StatusUnauthorized, login, "The recovery code could not be accepted.")
		return
	}
	account, err := p.auth.Store.PilotAccount(r.Context(), login.Subject)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	secret, err := p.newPilotTOTPSecret(login.Subject, account.Email)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	token := Random()
	now := time.Now()
	flow := store.PilotFlow{Reset: login.Reset, Subject: login.Subject, CSRF: Random(), TOTPSecret: secret, StartedAt: now, ExpiresAt: now.Add(pilotLifetime)}
	err = p.auth.Store.BeginPilotRecovery(r.Context(), loginToken, hash, token, flow)
	if errors.Is(err, pgx.ErrNoRows) {
		slog.Warn("authentication failed", "stage", "recovery_code")
		p.renderFactor(w, r, http.StatusUnauthorized, login, "The recovery code could not be accepted.")
		return
	}
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	p.auth.ClearSessionCookies(w)
	p.setFlow(w, token)
	if pilotJSON(r) {
		pilotJSONResponse(w, http.StatusOK, pilotView{Stage: "refresh"})
		return
	}
	http.Redirect(w, r, pilotPath+"/recover", http.StatusSeeOther)
}

func (p *Pilot) recoveryPage(w http.ResponseWriter, r *http.Request) {
	flow, _, err := p.currentFlow(r, "recovery")
	if err != nil {
		pilotPage(w, r, http.StatusUnauthorized, "error", "Recovery expired. Start again with an unused recovery code.", "", "")
		return
	}
	seed, err := p.secrets.Open(nil, nil, flow.TOTPSecret, []byte(flow.Subject))
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	pilotPage(w, r, http.StatusOK, "recover", "", flow.CSRF, string(seed))
}

func (p *Pilot) confirmRecovery(w http.ResponseWriter, r *http.Request) {
	if !p.post(w, r) {
		return
	}
	flow, token, err := p.currentFlow(r, "recovery")
	if err != nil || !pilotEqual(r.PostForm.Get("csrf"), flow.CSRF) {
		authFailure(w, "PILOT_RECOVERY_STATE")
		return
	}
	if !p.allow(w, r, flow.Subject, "recovery_factor", 10) {
		return
	}
	seed, err := p.secrets.Open(nil, nil, flow.TOTPSecret, []byte(flow.Subject))
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	step, valid := pilotTOTPStep(r.PostForm.Get("code"), string(seed), time.Now())
	if !valid {
		pilotPage(w, r, http.StatusUnauthorized, "recover", "Enter a code from the new authenticator setup.", flow.CSRF, string(seed))
		return
	}
	sessionToken, session := newPilotSession(flow.Subject)
	err = p.auth.Store.CompletePilotRecovery(r.Context(), token, sessionToken, session, step)
	if errors.Is(err, pgx.ErrNoRows) {
		authFailure(w, "PILOT_RECOVERY_STATE")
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
	http.Redirect(w, r, pilotPath+"/security?recovered=1", http.StatusSeeOther)
}
