package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"meterya.local/api/internal/domain"
	"meterya.local/api/internal/store"
)

func (p *Pilot) RecentToken(r *http.Request, v store.Session) (string, error) {
	c, err := r.Cookie(p.cookieName("session"))
	if err != nil || !recentPilotSignIn(v) || v.ACR != "2" {
		return "", domain.Fail("MFA_REQUIRED")
	}
	return c.Value, nil
}

func (p *Pilot) LocalNames(ctx context.Context, v store.Session, token, first, last string) error {
	first, last = strings.TrimSpace(first), strings.TrimSpace(last)
	if first == "" || last == "" || utf8.RuneCountInString(first) > 100 || utf8.RuneCountInString(last) > 100 || strings.ContainsAny(first+last, "\r\n\x00") {
		return domain.Fail("VALIDATION_FAILED")
	}
	return p.auth.Store.SaveLocalNames(ctx, v.Subject, token, first, last)
}

func (p *Pilot) ChangeEmail(ctx context.Context, v store.Session, token, value string, confirm bool) error {
	purpose, limit := "email_send", 3
	if confirm {
		purpose, limit = "email_verify", 8
	}
	db := p.auth.Store
	allowed, err := db.AllowPilotAttempt(ctx, purpose, store.AccountScope(v.Subject), limit)
	if err != nil {
		return err
	}
	if !allowed {
		return domain.Fail("EMAIL_LIMIT")
	}
	if confirm {
		if err = db.ConfirmLocalEmail(ctx, v.Subject, token, strings.ToLower(strings.TrimSpace(value))); err != nil {
			return err
		}
		if err = p.sendMail(v.Email, "Meterya security notice", "Your Meterya email address was changed. If you did not make this change, contact your administrator immediately.", ""); err != nil {
			slog.Warn("previous mailbox notification failed")
		}
		return nil
	}
	address := normalizePilotID(value)
	if !validMailbox(address) || address == v.Email {
		return domain.Fail("VALIDATION_FAILED")
	}
	var raw [8]byte
	if _, err = rand.Read(raw[:]); err != nil {
		return err
	}
	code := hex.EncodeToString(raw[:])
	if err = db.BeginLocalEmail(ctx, v.Subject, token, address, code); err != nil {
		return err
	}
	if err = p.sendMail(address, "Verify your Meterya email address", "Enter this verification code in the original Meterya session within five minutes. Never share it. If you did not request this change, ignore this message.\r\n\r\nVerification code: "+code, ""); err != nil {
		return domain.Fail("EMAIL_DELIVERY_FAILED")
	}
	return nil
}
