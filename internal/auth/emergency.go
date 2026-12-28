package auth

import (
	"context"
	"encoding/hex"
	"errors"
)

// EmergencyRecovery is available only to the local operator CLI. A code
// never substitutes for the password or for verifying the replacement TOTP.
func (p *Pilot) EmergencyRecovery(ctx context.Context, subject, email string) error {
	email = normalizePilotID(email)
	if !p.auth.LocalOnly || subject == "" || !validMailbox(email) {
		return errors.New("expected a local subject and verified mailbox")
	}
	account, err := p.auth.Store.LocalAccount(ctx, email, "")
	if err != nil || account.Subject != subject || account.Email != email {
		return errors.New("no matching unlocked local account")
	}
	raw := hex.EncodeToString(randBytes(16))
	digest, _ := recoveryCodeHash(raw)
	if err = p.auth.Store.IssueEmergency(ctx, subject, email, digest); err != nil {
		return errors.New("cannot start emergency recovery")
	}
	if err = p.sendMail(email, "Meterya emergency recovery",
		"An operator initiated account recovery. If unexpected, contact your administrator immediately. Otherwise open Meterya directly, enter your existing password and choose Use a recovery code. This code expires in 15 minutes. You must confirm a new authenticator before access is restored. Never share this code.\r\n\r\nRecovery code: "+raw, ""); err != nil {
		return errors.New("account remains restricted, correct mail delivery and reissue recovery")
	}
	return nil
}

func (p *Pilot) HoldAuthKey(ctx context.Context, onLoss func()) (func(), error) {
	return p.auth.Store.HoldAuthKey(ctx, p.secrets, onLoss)
}
