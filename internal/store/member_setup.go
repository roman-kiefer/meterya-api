package store

import (
	"context"
	"github.com/jackc/pgx/v5"
)

// These enrollment subtypes are issued offline only. A link is never a browser
// session. Exchanging it rotates its binding and starts a short WebAuthn flow.
func (f PilotFlow) MemberSetup() bool {
	return f.Purpose == "enrollment" && f.Nonce == "member-setup" && f.InvitationHash != "" && f.LegacySessionHash == ""
}

func (s *Store) memberWorkspace(ctx context.Context, tx pgx.Tx, subject, email string) (string, error) {
	var workspace string
	err := tx.QueryRow(ctx, s.authSQL(`SELECT workspace_id::text FROM members
 WHERE subject=$1 AND lower(email)=$2 AND active AND role='USER'
 AND (SELECT count(*) FROM members WHERE subject=$1 OR lower(email)=$2)=1
 AND NOT EXISTS(SELECT FROM auth.pilot_accounts WHERE subject=$1 OR email=$2 OR username=$2)
 AND NOT EXISTS(SELECT FROM sessions WHERE subject=$1 AND expires_at>now())
 AND EXISTS(SELECT FROM auth.migration_mode WHERE mode='bridge' AND operator_subject<>$1)
 FOR UPDATE`), subject, email).Scan(&workspace)
	return workspace, err
}

func (s *Store) IssueMemberSetup(ctx context.Context, subject, email, token string) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockAuthSubject(ctx, tx, subject); err != nil {
		return err
	}
	workspace, err := s.memberWorkspace(ctx, tx, subject, email)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, s.authSQL(`DELETE FROM auth.pilot_flows WHERE subject=$1 AND purpose='enrollment' AND nonce IN ('member-link','member-setup')`), subject); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, s.authSQL(`INSERT INTO auth.pilot_flows(token_hash,purpose,subject,email,username,nonce,verifier,invitation_hash,started_at,expires_at)
 VALUES($1,'enrollment',$2,$3,$3,'member-link',$4,$5,now(),now()+interval '24 hours')`), Hash("member-link:"+token), subject, email, workspace, Hash(token))
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) RevokeMemberSetup(ctx context.Context, token string) error {
	_, err := s.Pool.Exec(ctx, s.authSQL(`DELETE FROM auth.pilot_flows WHERE invitation_hash=$1 AND nonce IN ('member-link','member-setup')`), Hash(token))
	return err
}

func (s *Store) OpenMemberSetup(ctx context.Context, token, binding, csrf, subject string) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockAuthSubject(ctx, tx, subject); err != nil {
		return err
	}
	var email, w string
	err = tx.QueryRow(ctx, s.authSQL(`UPDATE auth.pilot_flows SET token_hash=$1,csrf=$2,nonce='member-setup',expires_at=least(expires_at,now()+interval '5 minutes')
 WHERE token_hash=$3 AND subject=$4 AND purpose='enrollment' AND nonce='member-link' AND expires_at>now()
 RETURNING email,verifier`), Hash(binding), csrf, Hash("member-link:"+token), subject).Scan(&email, &w)
	if err != nil {
		return err
	}
	workspace, err := s.memberWorkspace(ctx, tx, subject, email)
	if err != nil || w != workspace {
		return pgx.ErrNoRows
	}
	return tx.Commit(ctx)
}
