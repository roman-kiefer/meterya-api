package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

type SessionInfo struct {
	ID      string    `json:"id"`
	Current bool      `json:"current"`
	Started time.Time `json:"started"`
	Seen    time.Time `json:"seen"`
	Expires time.Time `json:"expires"`
}
type PasskeyInfo struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

func (s *Store) PilotDevices(ctx context.Context, subject, token string) ([]SessionInfo, []PasskeyInfo, error) {
	rows, err := s.Pool.Query(ctx, s.authSQL(`
 SELECT public_id::text,token_hash=$2,authenticated_at,last_seen,expires_at
 FROM auth.pilot_sessions WHERE subject=$1 AND expires_at>now() AND last_seen>now()-interval '30 minutes'
 ORDER BY last_seen DESC`), subject, Hash(token))
	if err != nil {
		return nil, nil, err
	}
	sessions, err := pgx.CollectRows(rows, pgx.RowToStructByPos[SessionInfo])
	if err != nil {
		return nil, nil, err
	}
	rows, err = s.Pool.Query(ctx, s.authSQL("SELECT public_id::text,label FROM auth.pilot_passkeys WHERE subject=$1 ORDER BY public_id"), subject)
	if err != nil {
		return nil, nil, err
	}
	keys, err := pgx.CollectRows(rows, pgx.RowToStructByPos[PasskeyInfo])
	return sessions, keys, err
}

func (s *Store) changeAccount(ctx context.Context, subject, token, event string, change func(pgx.Tx) error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockAuthSubject(ctx, tx, subject); err != nil {
		return err
	}
	if err = s.lockRecentPilotSession(ctx, tx, token, subject); err != nil {
		return err
	}
	if err = change(tx); err != nil {
		return err
	}
	if event != "" {
		if err = s.securityEvent(ctx, tx, subject, event); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func (s *Store) ChangePilotPassword(ctx context.Context, subject, token string, password PilotAccount) error {
	return s.changeAccount(ctx, subject, token, "password_changed", func(tx pgx.Tx) error {
		return s.replacePilotPassword(ctx, tx, subject, password.Salt, password.PasswordHash)
	})
}

func (s *Store) SetReplacementTOTP(ctx context.Context, subject, token string, secret []byte) error {
	return s.changeAccount(ctx, subject, token, "", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, s.authSQL("UPDATE auth.pilot_sessions SET replacement_totp=$3 WHERE subject=$1 AND token_hash=$2"), subject, Hash(token), secret)
		return err
	})
}
func (s *Store) ReplacementTOTP(ctx context.Context, subject, token string) ([]byte, error) {
	var secret []byte
	err := s.Pool.QueryRow(ctx, s.authSQL("SELECT replacement_totp FROM auth.pilot_sessions WHERE subject=$1 AND token_hash=$2 AND replacement_totp IS NOT NULL"), subject, Hash(token)).Scan(&secret)
	return secret, err
}
func (s *Store) ConfirmReplacementTOTP(ctx context.Context, subject, token string, secret []byte, step int64) error {
	return s.changeAccount(ctx, subject, token, "totp_changed", func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, s.authSQL(`UPDATE auth.pilot_accounts SET totp_secret=$3,last_totp_step=$4
 WHERE subject=$1 AND EXISTS(SELECT 1 FROM auth.pilot_sessions WHERE subject=$1 AND token_hash=$2 AND replacement_totp=$3)`), subject, Hash(token), secret, step)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return pgx.ErrNoRows
		}
		return s.revokePilotAuthentication(ctx, tx, subject)
	})
}

func (s *Store) ManagePilotDevice(ctx context.Context, subject, token, action, id, label string) error {
	return s.changeAccount(ctx, subject, token, map[string]string{"rename": "passkey_renamed", "remove": "passkey_removed", "revoke": "session_revoked"}[action], func(tx pgx.Tx) error {
		var query string
		args := []any{subject, id}
		switch action {
		case "rename":
			query = "UPDATE auth.pilot_passkeys SET label=$3 WHERE subject=$1 AND public_id=$2"
			args = append(args, label)
		case "remove":
			query = `DELETE FROM auth.pilot_passkeys WHERE subject=$1 AND public_id=$2 AND (
 EXISTS (SELECT FROM auth.pilot_accounts WHERE subject=$1 AND totp_secret IS NOT NULL)
 OR EXISTS (SELECT FROM auth.pilot_passkeys WHERE subject=$1 AND public_id<>$2))`
		case "revoke":
			query = "DELETE FROM auth.pilot_sessions WHERE subject=$1 AND public_id=$2 AND token_hash<>$3"
			args = append(args, Hash(token))
		default:
			return pgx.ErrNoRows
		}
		tag, err := tx.Exec(ctx, s.authSQL(query), args...)
		if err == nil && tag.RowsAffected() != 1 {
			return pgx.ErrNoRows
		}
		return err
	})
}
