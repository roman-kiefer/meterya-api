package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

type PilotPasskey struct {
	ID, Data []byte
	Revision int64
}

const MaxPilotPasskeys = 10

func (s *Store) PilotPasskeys(ctx context.Context, subject string) ([]PilotPasskey, error) {
	rows, err := s.Pool.Query(ctx, s.authSQL(`
		SELECT credential_id,credential,revision FROM auth.pilot_passkeys WHERE subject=$1 ORDER BY credential_id`), subject)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[PilotPasskey])
}

func (s *Store) SavePilotCeremony(ctx context.Context, binding, purpose, subject string, data []byte, expires time.Time) error {
	_, err := s.Pool.Exec(ctx, s.authSQL(`
		INSERT INTO auth.pilot_ceremonies(binding_hash,purpose,subject,ceremony,expires_at)
		VALUES($1,$2,$3,$4,$5)
		ON CONFLICT (binding_hash,purpose) DO UPDATE SET ceremony=EXCLUDED.ceremony,expires_at=EXCLUDED.expires_at
		WHERE pilot_ceremonies.subject=EXCLUDED.subject`), Hash(binding), purpose, subject, data, expires)
	return err
}

func (s *Store) ConsumePilotCeremony(ctx context.Context, binding, purpose, subject string) ([]byte, error) {
	var data []byte
	err := s.Pool.QueryRow(ctx, s.authSQL(`
		DELETE FROM auth.pilot_ceremonies WHERE binding_hash=$1 AND purpose=$2 AND subject=$3 AND expires_at>now()
		RETURNING ceremony`), Hash(binding), purpose, subject).Scan(&data)
	return data, err
}

func (s *Store) RegisterPilotPasskey(ctx context.Context, sessionToken, subject string, key PilotPasskey) error {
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
	tag, err := tx.Exec(ctx, s.authSQL(`
		INSERT INTO auth.pilot_passkeys(credential_id,subject,credential)
		SELECT $1,$2,$3 WHERE (SELECT count(*) FROM auth.pilot_passkeys WHERE subject=$2) < $4
		ON CONFLICT DO NOTHING`), key.ID, subject, key.Data, MaxPilotPasskeys)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return pgx.ErrNoRows
	}
	if err = s.securityEvent(ctx, tx, subject, "passkey_added"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) CompletePilotPasskeyLogin(ctx context.Context, flowToken, sessionToken string, v Session, key PilotPasskey) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockAuthSubject(ctx, tx, v.Subject); err != nil {
		return err
	}
	if err = s.consumePilotLogin(ctx, tx, flowToken, v.Subject); err != nil {
		return err
	}
	if err = s.updatePilotPasskey(ctx, tx, v.Subject, key); err != nil {
		return err
	}
	if err = s.savePilotSession(ctx, tx, sessionToken, v); err != nil {
		return err
	}
	if err = s.securityEvent(ctx, tx, v.Subject, "login_succeeded"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) updatePilotPasskey(ctx context.Context, tx pgx.Tx, subject string, key PilotPasskey) error {
	tag, err := tx.Exec(ctx, s.authSQL(`
		UPDATE auth.pilot_passkeys SET credential=$3,revision=revision+1
		WHERE credential_id=$1 AND subject=$2 AND revision=$4`), key.ID, subject, key.Data, key.Revision)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return pgx.ErrNoRows
	}
	return nil
}
