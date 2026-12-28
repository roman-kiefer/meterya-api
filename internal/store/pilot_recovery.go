package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

func (s *Store) PilotRecoveryCodeCount(ctx context.Context, subject string) (int, error) {
	var count int
	err := s.Pool.QueryRow(ctx, s.authSQL("SELECT (SELECT count(*) FROM auth.pilot_recovery_codes WHERE subject=$1)+(SELECT count(*) FROM auth.pilot_accounts WHERE subject=$1 AND emergency_required AND emergency_hash IS NOT NULL AND emergency_expires>now())"), subject).Scan(&count)
	return count, err
}

func (s *Store) lockRecentPilotSession(ctx context.Context, tx pgx.Tx, sessionToken, subject string) error {
	var active bool
	return tx.QueryRow(ctx, s.authSQL(`
		SELECT true FROM auth.pilot_sessions WHERE token_hash=$1 AND subject=$2
		AND expires_at>now() AND authenticated_at>now()-interval '5 minutes'
		FOR UPDATE`), Hash(sessionToken), subject).Scan(&active)
}

func (s *Store) ReplacePilotRecoveryCodes(ctx context.Context, sessionToken, subject string, hashes []string) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockAuthSubject(ctx, tx, subject); err != nil {
		return err
	}
	if err = s.lockRecentPilotSession(ctx, tx, sessionToken, subject); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, s.authSQL("DELETE FROM auth.pilot_recovery_codes WHERE subject=$1"), subject); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, s.authSQL(`
		INSERT INTO auth.pilot_recovery_codes(subject,code_hash) SELECT $1,unnest($2::text[])`), subject, hashes)
	if err != nil {
		return err
	}
	if err = s.securityEvent(ctx, tx, subject, "codes_generated"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// BeginPilotRecovery redeems a code and creates a restricted flow atomically.
// If the code is invalid the password flow remains available for another try.
func (s *Store) BeginPilotRecovery(ctx context.Context, loginToken, codeHash, recoveryToken string, flow PilotFlow) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockAuthSubject(ctx, tx, flow.Subject); err != nil {
		return err
	}
	var salt, hash []byte
	if flow.Reset {
		salt, hash, err = s.consumeReset(ctx, tx, loginToken, flow.Subject)
	} else {
		err = s.consumePilotLogin(ctx, tx, loginToken, flow.Subject)
	}
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, s.authSQL(`
		DELETE FROM auth.pilot_recovery_codes WHERE subject=$1 AND code_hash=$2`), flow.Subject, codeHash)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 && !flow.Reset {
		tag, err = tx.Exec(ctx, s.authSQL(`UPDATE auth.pilot_accounts SET emergency_hash=NULL,emergency_expires=NULL
 WHERE subject=$1 AND locked_at IS NULL AND emergency_required AND emergency_hash=$2 AND emergency_expires>clock_timestamp()`), flow.Subject, codeHash)
		if err != nil {
			return err
		}
	}
	if tag.RowsAffected() != 1 {
		return pgx.ErrNoRows
	}
	if err = s.revokePilotAuthentication(ctx, tx, flow.Subject); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, s.authSQL(`
		INSERT INTO auth.pilot_flows(token_hash,purpose,subject,csrf,totp_secret,started_at,expires_at,pending_salt,pending_hash)
		VALUES($1,'recovery',$2,$3,$4,$5,$6,$7,$8)`), Hash(recoveryToken), flow.Subject, flow.CSRF, flow.TOTPSecret, flow.StartedAt, flow.ExpiresAt, salt, hash)
	if err != nil {
		return err
	}
	if err = s.securityEvent(ctx, tx, flow.Subject, "recovery_started"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) CompletePilotRecovery(ctx context.Context, recoveryToken, sessionToken string, session Session, step int64) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockAuthSubject(ctx, tx, session.Subject); err != nil {
		return err
	}
	var newSecret, salt, hash []byte
	err = tx.QueryRow(ctx, s.authSQL(`
		DELETE FROM auth.pilot_flows WHERE token_hash=$1 AND subject=$2 AND purpose='recovery' AND expires_at>now()
		RETURNING totp_secret,pending_salt,pending_hash`), Hash(recoveryToken), session.Subject).Scan(&newSecret, &salt, &hash)
	if err != nil {
		return err
	}
	if len(newSecret) == 0 {
		return errors.New("missing replacement factor in recovery flow")
	}
	if err = s.revokePilotAuthentication(ctx, tx, session.Subject); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, s.authSQL("DELETE FROM auth.pilot_passkeys WHERE subject=$1"), session.Subject); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, s.authSQL("DELETE FROM auth.pilot_recovery_codes WHERE subject=$1"), session.Subject); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, s.authSQL("UPDATE auth.pilot_accounts SET emergency_required=NULL,emergency_hash=NULL,emergency_expires=NULL,totp_secret=$2,last_totp_step=$3 WHERE subject=$1"), session.Subject, newSecret, step); err != nil {
		return err
	}
	if hash != nil {
		if err = s.replacePilotPassword(ctx, tx, session.Subject, salt, hash); err != nil {
			return err
		}
		if err = s.securityEvent(ctx, tx, session.Subject, "recovery_with_reset"); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	if err = s.savePilotSession(ctx, tx, sessionToken, session); err != nil {
		return err
	}
	if err = s.securityEvent(ctx, tx, session.Subject, "recovery_completed"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) revokePilotAuthentication(ctx context.Context, tx pgx.Tx, subject string) error {
	for _, query := range []string{
		"DELETE FROM auth.pilot_flows WHERE subject=$1",
		"DELETE FROM auth.pilot_sessions WHERE subject=$1",
		"DELETE FROM auth.pilot_ceremonies WHERE subject=$1",
	} {
		if _, err := tx.Exec(ctx, s.authSQL(query), subject); err != nil {
			return err
		}
	}
	return nil
}
