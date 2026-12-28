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
