package store

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
)

// LocalCredentials is private to the offline archive. Never include it in the operator ZIP.
type LocalCredentials struct {
	Accounts, Passkeys, Codes json.RawMessage
}

var credentialTables = [...]struct{ name, columns string }{
	{"pilot_accounts", "subject,email,username,password_salt,password_hash,password_version,totp_secret,last_totp_step,invitation_verified_at,first_name,last_name,locked_at,emergency_required"},
	{"pilot_passkeys", "credential_id,subject,credential,revision,public_id,label"},
	{"pilot_recovery_codes", "subject,code_hash"},
}

func (c *LocalCredentials) rows() []*json.RawMessage {
	return []*json.RawMessage{&c.Accounts, &c.Passkeys, &c.Codes}
}

func (s *Store) ExportCredentials(ctx context.Context) (LocalCredentials, error) {
	var c LocalCredentials
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return c, err
	}
	defer tx.Rollback(ctx)
	var recovering bool
	if err = tx.QueryRow(ctx, s.authSQL("SELECT EXISTS(SELECT FROM auth.pilot_flows WHERE purpose='recovery' AND expires_at>now())")).Scan(&recovering); err != nil || recovering {
		return c, errors.New("cannot export during recovery")
	}
	for i, t := range credentialTables {
		q := "SELECT COALESCE(jsonb_agg(r),'[]') FROM (SELECT " + t.columns + " FROM auth." + t.name + ") r"
		if err = tx.QueryRow(ctx, s.authSQL(q)).Scan(c.rows()[i]); err != nil {
			return c, err
		}
	}
	return c, tx.Commit(ctx)
}

// ImportCredentials runs the real inserts even for previews. Publish the key
// before committing so an output failure cannot leave unusable accounts.
func (s *Store) ImportCredentials(ctx context.Context, c LocalCredentials, publishKey func() error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = s.requireEmptyInstallation(ctx, tx); err != nil {
		return err
	}
	var occupied bool
	if err = tx.QueryRow(ctx, s.authSQL(`SELECT EXISTS(SELECT FROM auth.local_bootstrap)
 OR EXISTS(SELECT FROM auth.pilot_flows) OR EXISTS(SELECT FROM sessions)
 OR EXISTS(SELECT FROM oidc_states) OR EXISTS(SELECT FROM members)`)).Scan(&occupied); err != nil || occupied {
		return errors.New("installation is not empty")
	}
	for i, t := range credentialTables {
		q := "INSERT INTO auth." + t.name + "(" + t.columns + ") SELECT " + t.columns + " FROM jsonb_populate_recordset(NULL::auth." + t.name + ",$1::jsonb)"
		if _, err = tx.Exec(ctx, s.authSQL(q), *c.rows()[i]); err != nil {
			return errors.New("invalid or incompatible authentication data")
		}
	}
	if publishKey == nil {
		return nil
	}
	if err = publishKey(); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
