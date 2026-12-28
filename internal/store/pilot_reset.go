package store

import (
	"context"
	"github.com/jackc/pgx/v5"
)

// A password check can overlap a reset. Recheck the hash under the same
// subject lock that serializes password replacement and session issuance.
func (s *Store) SavePilotPasswordProof(ctx context.Context, token string, f PilotFlow, account PilotAccount) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockAuthSubject(ctx, tx, account.Subject); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, s.authSQL(`INSERT INTO auth.pilot_flows(token_hash,purpose,subject,csrf,started_at,expires_at)
 SELECT $1,'login',subject,$2,$3,$4 FROM auth.pilot_accounts WHERE subject=$5 AND password_hash=$6 AND locked_at IS NULL AND email=$7`), Hash(token), f.CSRF, f.StartedAt, f.ExpiresAt, account.Subject, account.PasswordHash, account.Email)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return pgx.ErrNoRows
	}
	return tx.Commit(ctx)
}

func (s *Store) ExchangePilotReset(ctx context.Context, link, token string, f PilotFlow, password PilotAccount) error {
	tag, err := s.Pool.Exec(ctx, s.authSQL(`UPDATE auth.pilot_flows SET token_hash=$1,purpose='reset',csrf=$2,
 pending_salt=$3,pending_hash=$4,expires_at=least(expires_at,$5)
 WHERE token_hash=$6 AND subject=$7 AND purpose='reset_link' AND expires_at>now()`),
		Hash(token), f.CSRF, password.Salt, password.PasswordHash, f.ExpiresAt, Hash(link), f.Subject)
	if err == nil && tag.RowsAffected() != 1 {
		return pgx.ErrNoRows
	}
	return err
}

func (s *Store) consumeReset(ctx context.Context, tx pgx.Tx, token, subject string) ([]byte, []byte, error) {
	var salt, hash []byte
	err := tx.QueryRow(ctx, s.authSQL(`DELETE FROM auth.pilot_flows WHERE token_hash=$1 AND subject=$2
 AND purpose='reset' AND expires_at>clock_timestamp() AND NOT EXISTS
 (SELECT 1 FROM auth.pilot_flows WHERE subject=$2 AND purpose='recovery' AND expires_at>now())
 RETURNING pending_salt,pending_hash`), Hash(token), subject).Scan(&salt, &hash)
	return salt, hash, err
}

func (s *Store) replacePilotPassword(ctx context.Context, tx pgx.Tx, subject string, salt, hash []byte) error {
	tag, err := tx.Exec(ctx, s.authSQL(`UPDATE auth.pilot_accounts SET password_salt=$2,password_hash=$3,password_version=1 WHERE subject=$1`), subject, salt, hash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return pgx.ErrNoRows
	}
	if _, err = tx.Exec(ctx, "DELETE FROM sessions WHERE subject=$1", subject); err != nil {
		return err
	}
	return s.revokePilotAuthentication(ctx, tx, subject)
}

func (s *Store) CompletePilotReset(ctx context.Context, token, subject string, secret []byte, step int64, key *PilotPasskey) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockAuthSubject(ctx, tx, subject); err != nil {
		return err
	}
	salt, hash, err := s.consumeReset(ctx, tx, token, subject)
	if err != nil {
		return err
	}
	if key != nil {
		if err = s.updatePilotPasskey(ctx, tx, subject, *key); err != nil {
			return err
		}
	} else {
		tag, err := tx.Exec(ctx, s.authSQL("UPDATE auth.pilot_accounts SET last_totp_step=$2 WHERE subject=$1 AND last_totp_step<$2 AND totp_secret=$3"), subject, step, secret)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return pgx.ErrNoRows
		}
	}
	if err = s.replacePilotPassword(ctx, tx, subject, salt, hash); err != nil {
		return err
	}
	if err = s.securityEvent(ctx, tx, subject, "password_reset"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// A reset email can race a mailbox change or lock while the mail worker starts.
func (s *Store) SaveResetRequest(ctx context.Context, token string, f PilotFlow, account PilotAccount) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockAuthSubject(ctx, tx, f.Subject); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, s.authSQL(`INSERT INTO auth.pilot_flows(token_hash,purpose,subject,csrf,started_at,expires_at)
 SELECT $1,'reset_link',subject,'',$2,$3 FROM auth.pilot_accounts WHERE subject=$4 AND email=$5 AND password_hash=$6 AND locked_at IS NULL AND emergency_required IS NOT TRUE`), Hash(token), f.StartedAt, f.ExpiresAt, f.Subject, account.Email, account.PasswordHash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return pgx.ErrNoRows
	}
	return tx.Commit(ctx)
}
