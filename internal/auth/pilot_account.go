package auth

import (
	"crypto/subtle"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

func (p *Pilot) manageAccount(w http.ResponseWriter, r *http.Request) {
	if !p.post(w, r) {
		return
	}
	session, err := p.auth.Session(r)
	cookie, cookieErr := r.Cookie(p.cookieName("session"))
	form := r.PostForm
	if err != nil || cookieErr != nil || !recentPilotSignIn(session) || !pilotEqual(session.CSRF, form.Get("csrf")) {
		authFailure(w, "ACCOUNT_STATE")
		return
	}
	ctx, db, subject, token := r.Context(), p.auth.Store, session.Subject, cookie.Value
	action := r.PathValue("action")
	switch action {
	case "password":
		if !p.allow(w, r, subject, "password", 12) {
			return
		}
		current, next := form.Get("current"), form.Get("password")
		if current == next {
			http.Error(w, "INVALID_PASSWORD", 400)
			return
		}
		account, err := db.PilotAccount(ctx, subject)
		if err != nil {
			http.Error(w, "SERVICE_UNAVAILABLE", 503)
			return
		}
		if !p.acceptPassword(next, account.Email, account.Username) {
			http.Error(w, "INVALID_PASSWORD", 400)
			return
		}
		proof, ok := p.passwordHash(current, account.Salt)
		if !ok || subtle.ConstantTimeCompare(proof.PasswordHash, account.PasswordHash) != 1 {
			authFailure(w, "CURRENT_PASSWORD")
			return
		}
		password, ok := p.passwordHash(next, randBytes(16))
		if !ok {
			http.Error(w, "SERVICE_UNAVAILABLE", 503)
			return
		}
		if err = db.ChangePilotPassword(ctx, subject, token, password); err != nil {
			authFailure(w, "PASSWORD_CHANGE")
			return
		}
		p.resetDone(w)
		return
	case "totp-start":
		secret, err := p.newPilotTOTPSecret(subject, session.Email)
		if err != nil || db.SetReplacementTOTP(ctx, subject, token, secret) != nil {
			authFailure(w, "TOTP_SETUP")
			return
		}
		seed, err := p.secrets.Open(nil, nil, secret, []byte(subject))
		if err != nil {
			authFailure(w, "TOTP_SETUP")
			return
		}
		pilotJSONResponse(w, 200, pilotView{Stage: "changeTotp", CSRF: session.CSRF, Seed: string(seed)})
		return
	case "totp-confirm":
		if !p.allow(w, r, subject, "totp", 12) {
			return
		}
		secret, err := db.ReplacementTOTP(ctx, subject, token)
		if err != nil {
			authFailure(w, "TOTP_SETUP")
			return
		}
		seed, err := p.secrets.Open(nil, nil, secret, []byte(subject))
		if err != nil {
			authFailure(w, "TOTP_SETUP")
			return
		}
		step, valid := pilotTOTPStep(form.Get("code"), string(seed), time.Now())
		if !valid || db.ConfirmReplacementTOTP(ctx, subject, token, secret, step) != nil {
			authFailure(w, "TOTP_CONFIRM")
			return
		}
		p.auth.ClearSessionCookies(w)
		pilotJSONResponse(w, 200, pilotView{Stage: "totpDone"})
		return
	case "rename", "remove", "revoke":
		id, label := form.Get("id"), strings.TrimSpace(form.Get("label"))
		if _, err = uuid.Parse(id); err != nil || action == "rename" && (label == "" || !utf8.ValidString(label) || utf8.RuneCountInString(label) > 64 || strings.IndexFunc(label, unicode.IsControl) >= 0) {
			http.Error(w, "INVALID_DEVICE", 400)
			return
		}
		if err = db.ManagePilotDevice(ctx, subject, token, action, id, label); err != nil {
			authFailure(w, "DEVICE_CHANGE")
			return
		}
	case "totp-cancel":
		if err = db.SetReplacementTOTP(ctx, subject, token, nil); err != nil {
			authFailure(w, "TOTP_CANCEL")
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	pilotJSONResponse(w, 200, pilotView{Stage: "refresh"})
}
