package store

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const bootstrapPrefix = "local:first:"

// Serialize issuing and consuming the first invitation. The domain and
// credential checks are repeated at activation, before any grant is made.
func (s *Store) requireEmptyInstallation(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, s.authSQL("LOCK TABLE auth.local_bootstrap,workspaces,auth.pilot_accounts IN SHARE ROW EXCLUSIVE MODE")); err != nil {
		return err
	}
	var occupied bool
	err := tx.QueryRow(ctx, s.authSQL(`SELECT EXISTS(SELECT FROM workspaces)
 OR EXISTS(SELECT FROM auth.pilot_accounts) OR EXISTS(SELECT FROM events)`)).Scan(&occupied)
	if err != nil {
		return err
	}
	if occupied {
		return errors.New("local bootstrap requires an empty installation")
	}
	return nil
}

func (s *Store) IssueBootstrap(ctx context.Context, name, email, token string) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = s.requireEmptyInstallation(ctx, tx); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, s.authSQL("DELETE FROM auth.local_bootstrap")); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, s.authSQL(`INSERT INTO auth.local_bootstrap(subject,email,workspace_name,token_hash,expires_at)
 VALUES($1,$2,$3,$4,clock_timestamp()+interval '15 minutes')`), bootstrapPrefix+uuid.NewString(), email, name, Hash(token))
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) BootstrapProof(ctx context.Context, token string) (PilotFlow, error) {
	f := PilotFlow{InvitationHash: Hash(token)}
	err := s.Pool.QueryRow(ctx, s.authSQL(`SELECT subject,email,expires_at FROM auth.local_bootstrap
 WHERE token_hash=$1 AND expires_at>clock_timestamp()`), f.InvitationHash).Scan(&f.Subject, &f.Email, &f.ExpiresAt)
	return f, err
}

func (s *Store) consumeBootstrap(ctx context.Context, tx pgx.Tx, f PilotFlow) error {
	if err := s.requireEmptyInstallation(ctx, tx); err != nil {
		return err
	}
	var name string
	err := tx.QueryRow(ctx, s.authSQL(`DELETE FROM auth.local_bootstrap
 WHERE token_hash=$1 AND subject=$2 AND email=$3 AND expires_at>clock_timestamp()
 RETURNING workspace_name`), f.InvitationHash, f.Subject, f.Email).Scan(&name)
	if err != nil {
		return err
	}
	_, err = bootstrapWorkspace(ctx, tx, name, f.Subject, f.Email)
	return err
}
