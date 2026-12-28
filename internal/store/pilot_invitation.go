package store

import (
	"context"
	"strings"
)

// Only the configured migration subject and accounts verified by invitation
// can use local sign-in. Never infer identity from workspace membership.
func (s *Store) LocalAccount(ctx context.Context, id, allowed string) (PilotAccount, error) {
	var v PilotAccount
	err := s.Pool.QueryRow(ctx, s.authSQL(`
 SELECT subject,email,username,password_salt,password_hash,password_version,totp_secret
 FROM auth.pilot_accounts WHERE locked_at IS NULL AND ($2='' OR subject=$2 OR invitation_verified_at IS NOT NULL)
 AND (email=$1 OR username=$1) ORDER BY (email=$1) DESC LIMIT 1`), id, allowed).Scan(&v.Subject, &v.Email, &v.Username, &v.Salt, &v.PasswordHash, &v.PasswordVersion, &v.TOTPSecret)
	return v, err
}

func (s *Store) IsInvitedAccount(ctx context.Context, subject string) bool {
	var ok bool
	err := s.Pool.QueryRow(ctx, s.authSQL("SELECT invitation_verified_at IS NOT NULL FROM auth.pilot_accounts WHERE subject=$1"), subject).Scan(&ok)
	return err == nil && ok
}

func (s *Store) InvitationTarget(ctx context.Context, email string) (string, error) {
	var subject string
	err := s.Pool.QueryRow(ctx, `SELECT COALESCE((SELECT subject FROM invitations WHERE email=$1 AND status='SENT'
 AND expires_at>now() AND subject LIKE 'local:%' LIMIT 1),'')
 WHERE NOT EXISTS(SELECT 1 FROM members WHERE lower(email)=$1)`, email).Scan(&subject)
	return subject, err
}

func (s *Store) InvitationProof(ctx context.Context, token string) (PilotFlow, error) {
	var f PilotFlow
	f.InvitationHash = Hash(token)
	err := s.Pool.QueryRow(ctx, `SELECT subject,email,expires_at FROM invitations WHERE token_hash=$1
 AND status='SENT' AND expires_at>now() AND subject IS NOT NULL`, f.InvitationHash).Scan(&f.Subject, &f.Email, &f.ExpiresAt)
	return f, err
}

// Recheck the invitation under lock in the transaction that creates the
// account. A retry or revocation also invalidates already opened forms.
func (s *Store) ActivateInvitation(ctx context.Context, token string, f PilotFlow, hash PilotAccount, step int64) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockAuthSubject(ctx, tx, f.Subject); err != nil {
		return err
	}
	var seed []byte
	err = tx.QueryRow(ctx, s.authSQL(`DELETE FROM auth.pilot_flows WHERE token_hash=$1 AND purpose='enrollment'
 AND invitation_hash=$2 AND invitation_hash<>'' AND subject=$3 AND email=$4 AND expires_at>clock_timestamp()
 RETURNING totp_secret`), Hash(token), f.InvitationHash, f.Subject, f.Email).Scan(&seed)
	if err != nil {
		return err
	}
	if strings.HasPrefix(f.Subject, bootstrapPrefix) {
		if err = s.consumeBootstrap(ctx, tx, f); err != nil {
			return err
		}
	} else if _, err = AcceptInvitation(ctx, tx, f.InvitationHash, Session{Subject: f.Subject, Email: f.Email, ACR: "2"}, true); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, s.authSQL(`INSERT INTO auth.pilot_accounts
 (subject,email,username,password_salt,password_hash,password_version,totp_secret,last_totp_step,invitation_verified_at)
 VALUES ($1,$2,$2,$3,$4,$5,$6,$7,clock_timestamp())`), f.Subject, f.Email, hash.Salt, hash.PasswordHash, hash.PasswordVersion, seed, step)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, s.authSQL("DELETE FROM auth.pilot_flows WHERE invitation_hash=$1"), f.InvitationHash); err != nil {
		return err
	}
	if err = s.securityEvent(ctx, tx, f.Subject, "account_created"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
