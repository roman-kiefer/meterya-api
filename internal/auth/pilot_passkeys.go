package auth

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jackc/pgx/v5"

	"meterya.local/api/internal/store"
)

//go:embed pilot_passkeys.js
var pilotPasskeyScript []byte

type pilotPasskeyUser struct {
	store.PilotAccount
	handle      [32]byte
	credentials webauthn.Credentials
}

func (u pilotPasskeyUser) WebAuthnID() []byte                         { return u.handle[:] }
func (u pilotPasskeyUser) WebAuthnName() string                       { return u.Username }
func (u pilotPasskeyUser) WebAuthnDisplayName() string                { return u.Username }
func (u pilotPasskeyUser) WebAuthnCredentials() []webauthn.Credential { return u.credentials }

func newPilotWebAuthn(origin, hostname string) (*webauthn.WebAuthn, error) {
	timeout := webauthn.TimeoutConfig{Enforce: true, Timeout: 2 * time.Minute}
	return webauthn.New(&webauthn.Config{
		RPDisplayName:         "Meterya",
		RPID:                  hostname,
		RPOrigins:             []string{origin},
		AttestationPreference: protocol.PreferNoAttestation,
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementPreferred,
			UserVerification: protocol.VerificationRequired,
		},
		Timeouts: webauthn.TimeoutsConfig{Registration: timeout, Login: timeout},
	})
}

func (p *Pilot) registerPasskeyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+pilotPath+"/passkeys.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(pilotPasskeyScript)
	})
	mux.HandleFunc("GET "+pilotPath+"/security", p.passkeySettings)
	mux.HandleFunc("POST "+pilotPath+"/passkeys/enroll/options", p.enrollOptions)
	mux.HandleFunc("POST "+pilotPath+"/passkeys/enroll/finish", p.finishPasskeyEnrollment)
	mux.HandleFunc("POST "+pilotPath+"/passkeys/register/options", p.registrationOptions)
	mux.HandleFunc("POST "+pilotPath+"/passkeys/register/finish", p.finishRegistration)
	mux.HandleFunc("POST "+pilotPath+"/passkeys/login/options", p.passkeyLoginOptions)
	mux.HandleFunc("POST "+pilotPath+"/passkeys/login/finish", p.finishPasskeyLogin)
}

func (p *Pilot) passkeyUser(r *http.Request, subject string) (pilotPasskeyUser, []store.PilotPasskey, error) {
	var user pilotPasskeyUser
	account, err := p.auth.Store.PilotAccount(r.Context(), subject)
	if err != nil {
		return user, nil, err
	}
	user.PilotAccount = account
	user.handle = pilotHandle(subject)
	keys, err := p.auth.Store.PilotPasskeys(r.Context(), subject)
	if err != nil {
		return user, nil, err
	}
	for _, key := range keys {
		var credential webauthn.Credential
		if err = json.Unmarshal(key.Data, &credential); err != nil {
			return user, nil, err
		}
		if !bytes.Equal(credential.ID, key.ID) {
			return user, nil, errors.New("inconsistent pilot passkey record")
		}
		user.credentials = append(user.credentials, credential)
	}
	return user, keys, nil
}

func (p *Pilot) passkeySettings(w http.ResponseWriter, r *http.Request) {
	session, err := p.auth.Session(r)
	if err != nil || !session.Local {
		http.Redirect(w, r, pilotPath, http.StatusSeeOther)
		return
	}
	keys, err := p.auth.Store.PilotPasskeys(r.Context(), session.Subject)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	count, err := p.auth.Store.PilotRecoveryCodeCount(r.Context(), session.Subject)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	account, err := p.auth.Store.PilotAccount(r.Context(), session.Subject)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", 503)
		return
	}
	view := pilotView{Stage: "security", PasskeyOnly: len(account.TOTPSecret) == 0, CSRF: session.CSRF, PasskeyCount: len(keys), RecoveryCount: count, ManageRecovery: recentPilotSignIn(session)}
	if pilotJSON(r) {
		cookie, err := r.Cookie(p.cookieName("session"))
		if err != nil {
			authFailure(w, "ACCOUNT_STATE")
			return
		}
		view.Sessions, view.Keys, err = p.auth.Store.PilotDevices(r.Context(), session.Subject, cookie.Value)
		if err != nil {
			http.Error(w, "SERVICE_UNAVAILABLE", 503)
			return
		}
	}
	switch {
	case !view.ManageRecovery:
		view.Message = "Sign out and sign in again to change your security settings."
	case len(keys) >= store.MaxPilotPasskeys:
		view.Message = "The pilot passkey limit has been reached."
	default:
		view.Passkey = true
	}
	if r.URL.Query().Get("recovered") == "1" && view.ManageRecovery {
		view.Message = "Your new authenticator is active. Generate a new set of recovery codes."
	}
	renderPilotPage(w, r, http.StatusOK, view)
}

func recentPilotSignIn(session store.Session) bool {
	return session.Local && time.Since(session.AuthenticatedAt) < pilotLifetime
}

func (p *Pilot) passkeyPost(w http.ResponseWriter, r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if r.Header.Get("Origin") != p.auth.Origin || err != nil || mediaType != "application/json" {
		http.Error(w, "INVALID_PILOT_REQUEST", http.StatusForbidden)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64*1024)
	return true
}

func (p *Pilot) registrationBinding(w http.ResponseWriter, r *http.Request) (store.Session, string, bool) {
	if !p.passkeyPost(w, r) {
		return store.Session{}, "", false
	}
	cookie, cookieErr := r.Cookie(p.cookieName("session"))
	session, err := p.auth.Session(r)
	if cookieErr != nil || err != nil || !recentPilotSignIn(session) || !pilotEqual(r.Header.Get("X-CSRF-Token"), session.CSRF) {
		http.Error(w, "RECENT_PILOT_SIGN_IN_REQUIRED", http.StatusForbidden)
		return store.Session{}, "", false
	}
	return session, cookie.Value, true
}

func (p *Pilot) assertionBinding(w http.ResponseWriter, r *http.Request) (store.PilotFlow, string, bool) {
	if !p.passkeyPost(w, r) {
		return store.PilotFlow{}, "", false
	}
	flow, binding, err := p.factorFlow(r)
	if err != nil || !pilotEqual(r.Header.Get("X-CSRF-Token"), flow.CSRF) {
		http.Error(w, "PILOT_LOGIN_STATE_REQUIRED", http.StatusForbidden)
		return store.PilotFlow{}, "", false
	}
	return flow, binding, true
}

func (p *Pilot) serveCeremony(w http.ResponseWriter, r *http.Request, binding, purpose, subject string, options any, session *webauthn.SessionData) {
	data, err := json.Marshal(session)
	if err == nil {
		err = p.auth.Store.SavePilotCeremony(r.Context(), binding, purpose, subject, data, session.Expires)
	}
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(options)
}

func (p *Pilot) loadCeremony(r *http.Request, binding, purpose, subject string) (webauthn.SessionData, error) {
	var session webauthn.SessionData
	data, err := p.auth.Store.ConsumePilotCeremony(r.Context(), binding, purpose, subject)
	if err == nil {
		err = json.Unmarshal(data, &session)
	}
	return session, err
}

func (p *Pilot) registrationOptions(w http.ResponseWriter, r *http.Request) {
	session, binding, ok := p.registrationBinding(w, r)
	if !ok {
		return
	}
	user, keys, err := p.passkeyUser(r, session.Subject)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	if len(keys) >= store.MaxPilotPasskeys {
		http.Error(w, "PILOT_PASSKEY_LIMIT", http.StatusConflict)
		return
	}
	options, ceremony, err := p.webauthn.BeginRegistration(user, webauthn.WithExclusions(user.credentials.CredentialDescriptors()))
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	p.serveCeremony(w, r, binding, "registration", user.Subject, options, ceremony)
}

func (p *Pilot) finishRegistration(w http.ResponseWriter, r *http.Request) {
	session, binding, ok := p.registrationBinding(w, r)
	if !ok || !p.allow(w, r, session.Subject, "registration", 15) {
		return
	}
	ceremony, err := p.loadCeremony(r, binding, "registration", session.Subject)
	if err != nil {
		authFailure(w, "PILOT_PASSKEY_REGISTRATION_STATE")
		return
	}
	user, _, err := p.passkeyUser(r, session.Subject)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	credential, err := p.webauthn.FinishRegistration(user, ceremony, r)
	if err != nil {
		authFailure(w, "PILOT_PASSKEY_REGISTRATION")
		return
	}
	credential.Attestation = webauthn.CredentialAttestation{}
	data, err := json.Marshal(credential)
	if err == nil {
		err = p.auth.Store.RegisterPilotPasskey(r.Context(), binding, user.Subject, store.PilotPasskey{ID: credential.ID, Data: data})
	}
	if errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "PILOT_PASSKEY_NOT_REGISTERED", http.StatusConflict)
		return
	}
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (p *Pilot) passkeyLoginOptions(w http.ResponseWriter, r *http.Request) {
	flow, binding, ok := p.assertionBinding(w, r)
	if !ok {
		return
	}
	user, keys, err := p.passkeyUser(r, flow.Subject)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	if len(keys) == 0 {
		http.Error(w, "PILOT_PASSKEY_NOT_REGISTERED", http.StatusConflict)
		return
	}
	options, ceremony, err := p.webauthn.BeginLogin(user, webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	p.serveCeremony(w, r, binding, "assertion", flow.Subject, options, ceremony)
}

func (p *Pilot) finishPasskeyLogin(w http.ResponseWriter, r *http.Request) {
	flow, binding, ok := p.assertionBinding(w, r)
	if !ok || !p.allow(w, r, flow.Subject, "assertion", 15) {
		return
	}
	ceremony, err := p.loadCeremony(r, binding, "assertion", flow.Subject)
	if err != nil {
		authFailure(w, "PILOT_PASSKEY_ASSERTION_STATE")
		return
	}
	user, keys, err := p.passkeyUser(r, flow.Subject)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
		return
	}
	credential, err := p.webauthn.FinishLogin(user, ceremony, r)
	if err != nil || credential.Authenticator.CloneWarning {
		authFailure(w, "PILOT_PASSKEY_ASSERTION")
		return
	}
	for _, key := range keys {
		if !bytes.Equal(key.ID, credential.ID) {
			continue
		}
		token, session := newPilotSession(user.Subject)
		key.Data, err = json.Marshal(credential)
		if err == nil && flow.Reset {
			err = p.auth.Store.CompletePilotReset(r.Context(), binding, flow.Subject, nil, 0, &key)
		} else if err == nil {
			err = p.auth.Store.CompletePilotPasskeyLogin(r.Context(), binding, token, session, key)
		}
		if errors.Is(err, pgx.ErrNoRows) {
			authFailure(w, "PILOT_PASSKEY_LOGIN_STATE")
			return
		}
		if err != nil {
			http.Error(w, "SERVICE_UNAVAILABLE", http.StatusServiceUnavailable)
			return
		}
		if flow.Reset {
			p.auth.ClearSessionCookies(w)
		} else {
			p.setSession(w, token)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	authFailure(w, "PILOT_PASSKEY_NOT_REGISTERED")
}

func pilotHandle(subject string) [32]byte {
	return sha256.Sum256([]byte("meterya pilot webauthn user\x00" + subject))
}

type migrationRegistration struct {
	Ceremony webauthn.SessionData
	Password store.PilotAccount
}

func (p *Pilot) migrationRegistrationBinding(w http.ResponseWriter, r *http.Request) (store.PilotFlow, string, bool) {
	if !p.passkeyPost(w, r) {
		return store.PilotFlow{}, "", false
	}
	flow, token, err := p.currentFlow(r, "enrollment")
	if err != nil || (!flow.MemberSetup() && (flow.InvitationHash != "" || flow.LegacySessionHash == "")) || !pilotEqual(r.Header.Get("X-CSRF-Token"), flow.CSRF) {
		http.Error(w, "PILOT_ENROLLMENT_STATE", http.StatusForbidden)
		return store.PilotFlow{}, "", false
	}

	return flow, token, true
}

func migrationUser(flow store.PilotFlow) pilotPasskeyUser {
	return pilotPasskeyUser{PilotAccount: store.PilotAccount{Subject: flow.Subject, Username: flow.Username, Email: flow.Email}, handle: pilotHandle(flow.Subject)}
}

func (p *Pilot) enrollOptions(w http.ResponseWriter, r *http.Request) {
	flow, token, ok := p.migrationRegistrationBinding(w, r)
	user := migrationUser(flow)
	if !ok || !p.allow(w, r, user.Subject, "enrollment", 10) {
		return
	}
	var input struct{ Password string }
	if json.NewDecoder(r.Body).Decode(&input) != nil || !p.acceptPassword(input.Password, user.Email, user.Username) {
		http.Error(w, "INVALID_PASSWORD", 400)
		return
	}
	password, ok := p.passwordHash(input.Password, randBytes(16))
	if !ok {
		http.Error(w, "SERVICE_UNAVAILABLE", 503)
		return
	}
	options, ceremony, err := p.webauthn.BeginRegistration(user)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", 503)
		return
	}
	data, err := json.Marshal(migrationRegistration{*ceremony, password})
	if err != nil || p.auth.Store.SaveMigrationRegistration(r.Context(), token, user.Subject, data) != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", 503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(options)
}

func (p *Pilot) finishPasskeyEnrollment(w http.ResponseWriter, r *http.Request) {
	flow, token, ok := p.migrationRegistrationBinding(w, r)
	user := migrationUser(flow)
	if !ok {
		return
	}
	data, err := p.auth.Store.ConsumeMigrationRegistration(r.Context(), token, user.Subject)
	var pending migrationRegistration
	if err != nil || json.Unmarshal(data, &pending) != nil {
		authFailure(w, "PILOT_PASSKEY_REGISTRATION_STATE")
		return
	}
	credential, err := p.webauthn.FinishRegistration(user, pending.Ceremony, r)
	if err != nil || !credential.Flags.UserVerified {
		authFailure(w, "PILOT_PASSKEY_REGISTRATION")
		return
	}
	credential.Attestation = webauthn.CredentialAttestation{}
	data, err = json.Marshal(credential)
	if err != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", 503)
		return
	}
	if p.auth.Store.ActivatePilotWithPasskey(r.Context(), token, flow, pending.Password, store.PilotPasskey{ID: credential.ID, Data: data}) != nil {
		authFailure(w, "PILOT_ACTIVATION")
		return
	}
	p.auth.ClearSessionCookies(w)
	renderPilotPage(w, r, http.StatusOK, pilotView{Stage: "login", LocalOnly: p.auth.LocalOnly, ResetEnabled: p.ResetEnabled, Notice: "enrolled"})
}
