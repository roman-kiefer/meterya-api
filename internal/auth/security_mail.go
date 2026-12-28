package auth

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

var securityMessages = map[string]string{
	"emergency_issued":    "An operator initiated emergency recovery. Previous factors and sessions are disabled.",
	"email_changed":       "Your verified email address was changed.",
	"account_locked":      "An administrator locked your account. All sessions ended.",
	"account_unlocked":    "An administrator unlocked your account. Sign in again with your password and second factor.",
	"account_created":     "Local sign-in and two-factor authentication were enabled.",
	"account_migrated":    "Your sign-in was migrated to a local account.",
	"password_changed":    "Your password was changed.",
	"password_reset":      "Your password was reset.",
	"passkey_added":       "A passkey was added.",
	"passkey_renamed":     "A passkey was renamed.",
	"passkey_removed":     "A passkey was removed.",
	"session_revoked":     "A session was revoked from your security settings.",
	"totp_changed":        "Your authenticator was replaced.",
	"codes_generated":     "New recovery codes were generated.",
	"recovery_started":    "A recovery code was used. Account recovery started.",
	"recovery_completed":  "Account recovery completed. Your previous factors and recovery codes were retired.",
	"recovery_with_reset": "Account recovery completed and your password was reset. Your previous factors and recovery codes were retired.",
}

// RunSecurityMail uses the existing API process and PostgreSQL queue.
func (p *Pilot) RunSecurityMail(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		for i := 0; i < 32 && ctx.Err() == nil; i++ {
			if !p.deliverSecurityNotice(ctx) {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *Pilot) deliverSecurityNotice(ctx context.Context) bool {
	n, err := p.auth.Store.ClaimSecurityNotice(ctx)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) && ctx.Err() == nil {
			slog.Error("security mail queue unavailable")
		}
		return false
	}
	message, ok := securityMessages[n.Kind]
	if !ok {
		slog.Error("unsupported security notification")
		return false
	}
	text := message + "\r\nTime (UTC): " + n.Occurred.UTC().Format(time.RFC3339) + "\r\n\r\nIf you did not make this change, contact your administrator immediately. Open Meterya directly to check your sign-in methods and sessions."
	if err = p.sendMail(n.Address, "Meterya security notice", text, ""); err != nil {
		slog.Warn("security mail deferred", "attempt", n.Attempt)
		return true
	}
	if err = p.auth.Store.AckSecurityNotice(ctx, n); err != nil {
		slog.Error("security mail acknowledgement failed")
		return false
	}
	return true
}
