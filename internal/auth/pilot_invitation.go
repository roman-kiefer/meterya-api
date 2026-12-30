package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"meterya.local/api/internal/store"
)

func (p *Pilot) SendInvitation(ctx context.Context, email, token string) (string, error) {
	account, err := p.auth.Store.LocalAccount(ctx, email, p.subject)
	var subject string
	switch {
	case err == nil:
		if account.Email != email {
			return "", errors.New("identifier already in use")
		}
		subject = account.Subject
	case errors.Is(err, pgx.ErrNoRows):
		subject, err = p.auth.Store.InvitationTarget(ctx, email)
		if err != nil {
			return "", err
		}
		if subject == "" {
			subject = "local:" + uuid.NewString()
		}
	default:
		return "", err
	}
	link := p.auth.Origin + "/pilot#invite=" + token
	err = p.sendMail(email, "Meterya workspace invitation", "Open the invitation to verify your email address and set up two-factor authentication. If you already have a local account, sign in before accepting.", link)
	return subject, err
}

func (p *Pilot) openInvitation(w http.ResponseWriter, r *http.Request) {
	if !p.post(w, r) {
		return
	}
	ctx := r.Context()
	token := r.PostForm.Get("token")
	if len(token) == 43 && p.cohort != nil {
		if link, e := p.auth.Store.PilotFlow(ctx, "member-link:"+token, "enrollment"); e == nil && link.Nonce == "member-link" {
			binding := Random()
			if !p.cohort[link.Subject] || p.auth.Store.OpenMemberSetup(ctx, token, binding, Random(), link.Subject) != nil {
				http.Error(w, "INVITATION_UNAVAILABLE", 400)
				return
			}
			p.setFlow(w, binding)
			pilotJSONResponse(w, 200, pilotView{Stage: "refresh"})
			return
		}
	}
	f, err := p.auth.Store.InvitationProof(ctx, token)
	if p.auth.LocalOnly && errors.Is(err, pgx.ErrNoRows) {
		f, err = p.auth.Store.BootstrapProof(ctx, token)
	}
	if len(token) != 43 || err != nil {
		http.Error(w, "INVITATION_UNAVAILABLE", 400)
		return
	}
	account, err := p.auth.Store.LocalAccount(ctx, f.Email, p.subject)
	if err == nil {
		session, sessionErr := p.auth.Session(r)
		if sessionErr != nil || !session.Local || session.Subject != account.Subject || session.Subject != f.Subject || session.Email != f.Email {
			pilotJSONResponse(w, 200, pilotView{Stage: "inviteLogin"})
			return
		}
		tx, err := p.auth.Store.Pool.Begin(ctx)
		if err != nil {
			http.Error(w, "SERVICE_UNAVAILABLE", 503)
			return
		}
		defer tx.Rollback(ctx)
		if _, err = store.AcceptInvitation(ctx, tx, f.InvitationHash, session, false); err != nil {
			http.Error(w, "INVITATION_UNAVAILABLE", 400)
			return
		}
		if err = tx.Commit(ctx); err != nil {
			http.Error(w, "SERVICE_UNAVAILABLE", 503)
			return
		}
		pilotJSONResponse(w, 200, pilotView{Stage: "complete"})
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) || !strings.HasPrefix(f.Subject, "local:") {
		http.Error(w, "INVITATION_UNAVAILABLE", 400)
		return
	}
	f.Purpose = "enrollment"
	f.StartedAt = time.Now()
	if until := f.StartedAt.Add(pilotLifetime); until.Before(f.ExpiresAt) {
		f.ExpiresAt = until
	}
	f.CSRF = Random()
	f.TOTPSecret, err = p.newPilotTOTPSecret(f.Subject, f.Email)
	binding := Random()
	if err != nil || p.auth.Store.SavePilotFlow(ctx, binding, f) != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", 503)
		return
	}
	p.setFlow(w, binding)
	pilotJSONResponse(w, 200, pilotView{Stage: "refresh"})
}

// InviteExistingUser is an offline operator action for a verified, unclaimed
// Keycloak identity. Never expose it through the workspace invitation API.
func (p *Pilot) InviteExistingUser(ctx context.Context, subject, email string) error {
	if !p.cohort[subject] || subject == p.operator || !validMailbox(email) || !strings.HasPrefix(p.auth.Origin, "https://") {
		return errors.New("ineligible member")
	}
	token := Random()
	if err := p.auth.Store.IssueMemberSetup(ctx, subject, email, token); err != nil {
		return errors.New("cannot issue member invitation")
	}
	if err := p.sendMail(email, "Meterya: Set up your existing account", "Your workspace administrator invited you to set up local sign-in for your existing Meterya account. Open the link within 24 hours. Have your passkey device ready before accepting. After acceptance you have five minutes to choose a password and register a passkey. Sign in with your email address and password, then confirm the passkey. Do not forward this single-use link.", p.auth.Origin+"/pilot#invite="+token); err != nil {
		if p.auth.Store.RevokeMemberSetup(ctx, token) != nil {
			return errors.New("delivery and revocation failed")
		}
		return errors.New("invitation delivery failed")
	}
	return nil
}
