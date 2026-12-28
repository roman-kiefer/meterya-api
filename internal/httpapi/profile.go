package httpapi

import (
	"errors"
	"github.com/jackc/pgx/v5"
	"meterya.local/api/internal/auth"
	"meterya.local/api/internal/domain"
	"meterya.local/api/internal/store"
	"net/http"
)

func (s *Server) profile(w http.ResponseWriter, r *http.Request, session store.Session) error {
	if session.Local {
		w.Header().Set("Cache-Control", "no-store")
		p, err := s.Store.LocalProfile(r.Context(), session.Subject)
		if err != nil {
			return err
		}
		write(w, 200, auth.UserProfile{Local: true, CanManageAccounts: p.Admin, Username: p.Username, FirstName: p.First, LastName: p.Last, Email: p.Email, EmailVerified: true, AuthenticationMethods: auth.AuthenticationMethods{Password: true, OTP: true, Passkey: p.Passkey, Recovery: p.Recovery}})
		return nil
	}
	w.Header().Set("Cache-Control", "no-store")
	profile, err := s.Identity.UserProfile(r.Context(), session.Subject)
	if err != nil {
		return err
	}
	write(w, http.StatusOK, profile)
	return nil
}
func (s *Server) saveProfile(w http.ResponseWriter, r *http.Request, session store.Session) error {
	var input struct {
		FirstName string `json:"firstName"`
		LastName  string `json:"lastName"`
	}
	if _, err := decode(r, &input); err != nil {
		return err
	}
	if session.Local {
		token, err := s.Auth.Pilot.RecentToken(r, session)
		if err != nil {
			return err
		}
		if err = s.Auth.Pilot.LocalNames(r.Context(), session, token, input.FirstName, input.LastName); err != nil {
			return localProfileError(err)
		}
		return s.profile(w, r, session)
	}
	profile, err := s.Identity.SaveUserNames(r.Context(), session.Subject, input.FirstName, input.LastName)
	if err != nil {
		return err
	}
	w.Header().Set("Cache-Control", "no-store")
	write(w, http.StatusOK, profile)
	return nil
}

func localProfileError(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Fail("VALIDATION_FAILED")
	}
	return err
}
func (s *Server) localEmail(w http.ResponseWriter, r *http.Request, v store.Session) error {
	if !v.Local {
		return domain.Fail("PERMISSION_DENIED")
	}
	token, err := s.Auth.Pilot.RecentToken(r, v)
	if err != nil {
		return err
	}
	var input struct {
		Value string `json:"value"`
	}
	if _, err = decode(r, &input); err != nil {
		return err
	}
	confirm := r.URL.Path == "/api/v1/profile/email/confirm"
	if err = s.Auth.Pilot.ChangeEmail(r.Context(), v, token, input.Value, confirm); err != nil {
		return localProfileError(err)
	}
	if confirm {
		s.Auth.ClearSessionCookies(w)
	}
	write(w, 200, map[string]bool{"confirmed": confirm})
	return nil
}

func (s *Server) localAccounts(w http.ResponseWriter, r *http.Request, v store.Session) error {
	if !v.Local {
		return domain.Fail("PERMISSION_DENIED")
	}
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	p, err := s.Store.LocalProfile(ctx, v.Subject)
	if err != nil {
		return err
	}
	if !p.Admin {
		return domain.Fail("PERMISSION_DENIED")
	}
	if r.Method == "POST" {
		token, err := s.Auth.Pilot.RecentToken(r, v)
		if err != nil {
			return err
		}
		var input struct {
			Subject string `json:"subject"`
			Locked  *bool  `json:"locked"`
		}
		if _, err = decode(r, &input); err != nil || input.Locked == nil {
			return domain.Fail("VALIDATION_FAILED")
		}
		if err = s.Store.SetLocalLock(ctx, v.Subject, token, input.Subject, s.OperatorSubject, *input.Locked); err != nil {
			return localProfileError(err)
		}
	}
	accounts, err := s.Store.ManagedAccounts(ctx, v.Subject, s.OperatorSubject)
	if err != nil {
		return err
	}
	write(w, 200, accounts)
	return nil
}
