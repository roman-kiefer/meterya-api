package store

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"meterya.local/api/internal/domain"
)

type LocalProfile struct {
	Username, First, Last, Email string
	Passkey, Recovery, Admin     bool
}

const systemAdminSQL = "EXISTS(SELECT FROM members WHERE subject=$1 AND active AND role='ADMIN')"

func (s *Store) LocalProfile(ctx context.Context, subject string) (LocalProfile, error) {
	var p LocalProfile
	err := s.Pool.QueryRow(ctx, s.authSQL(`SELECT username,coalesce(first_name,''),coalesce(last_name,''),email,
 EXISTS(SELECT FROM auth.pilot_passkeys WHERE subject=$1),
 EXISTS(SELECT FROM auth.pilot_recovery_codes WHERE subject=$1),`+systemAdminSQL+`
 FROM auth.pilot_accounts WHERE subject=$1 AND locked_at IS NULL`), subject).Scan(&p.Username, &p.First, &p.Last, &p.Email, &p.Passkey, &p.Recovery, &p.Admin)
	return p, err
}

func (s *Store) SaveLocalNames(ctx context.Context, subject, token, first, last string) error {
	return s.changeAccount(ctx, subject, token, "profile_updated", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, s.authSQL("UPDATE auth.pilot_accounts SET first_name=$2,last_name=$3 WHERE subject=$1"), subject, first, last)
		return err
	})
}

func (s *Store) BeginLocalEmail(ctx context.Context, subject, token, email, code string) error {
	return s.changeAccount(ctx, subject, token, "", func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, s.authSQL(`UPDATE auth.pilot_sessions SET pending_email=$2,email_proof=$3,email_expiry=now()+interval '5 minutes' WHERE token_hash=$1`), Hash(token), email, Hash(code))
		return err
	})
}

func (s *Store) ConfirmLocalEmail(ctx context.Context, subject, token, code string) error {
	return s.changeAccount(ctx, subject, token, "email_changed", func(tx pgx.Tx) error {
		var address string
		err := tx.QueryRow(ctx, s.authSQL(`SELECT pending_email FROM auth.pilot_sessions WHERE token_hash=$1 AND email_proof=$2 AND email_expiry>clock_timestamp()`), Hash(token), Hash(code)).Scan(&address)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, s.authSQL(`UPDATE auth.pilot_accounts SET username=CASE WHEN username=email THEN $2 ELSE username END,email=$2
 WHERE subject=$1 AND email<>$2 AND locked_at IS NULL
 AND NOT EXISTS(SELECT FROM auth.pilot_accounts WHERE subject<>$1 AND (email=$2 OR username=$2))
 AND NOT EXISTS(SELECT FROM members WHERE subject<>$1 AND lower(email)=$2)
 AND NOT EXISTS(SELECT FROM invitations WHERE email=$2 AND status='SENT' AND expires_at>now() AND subject IS DISTINCT FROM $1)`), subject, address)
		var pg *pgconn.PgError
		if errors.As(err, &pg) && pg.Code == "23505" {
			return domain.Fail("CONFLICT")
		}
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return domain.Fail("CONFLICT")
		}
		if _, err = tx.Exec(ctx, "UPDATE members SET email=$2 WHERE subject=$1", subject, address); err != nil {
			return err
		}
		return s.revokePilotAuthentication(ctx, tx, subject)
	})
}

// A replay reconstructs historical memberships. Apply current verified contact data afterwards.
func (s *Store) syncLocalEmails(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, s.authSQL("UPDATE members m SET email=a.email FROM auth.pilot_accounts a WHERE m.subject=a.subject AND m.email<>a.email"))
	return err
}

type ManagedAccount struct {
	Subject string `json:"subject"`
	Email   string `json:"email"`
	Locked  bool   `json:"locked"`
}

func (s *Store) ManagedAccounts(ctx context.Context, actor, operator string) ([]ManagedAccount, error) {
	rows, err := s.Pool.Query(ctx, s.authSQL("SELECT subject,email,locked_at IS NOT NULL FROM auth.pilot_accounts WHERE "+systemAdminSQL+" AND subject NOT IN ($1,$2) ORDER BY email"), actor, operator)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ManagedAccount])
}

func (s *Store) SetLocalLock(ctx context.Context, actor, token, target, operator string, locked bool) error {
	if target == actor || target == operator || target == "" {
		return domain.Fail("PERMISSION_DENIED")
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Serialize administrative changes, including two administrators attempting to lock each other.
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(514023321)"); err != nil {
		return err
	}
	if err = lockAuthSubject(ctx, tx, target); err != nil {
		return err
	}
	if err = s.lockRecentPilotSession(ctx, tx, token, actor); err != nil {
		return err
	}
	var ok bool
	if err = tx.QueryRow(ctx, "SELECT true FROM members WHERE subject=$1 AND active AND role='ADMIN' LIMIT 1 FOR SHARE", actor).Scan(&ok); err != nil {
		return domain.Fail("PERMISSION_DENIED")
	}
	tag, err := tx.Exec(ctx, s.authSQL("UPDATE auth.pilot_accounts SET emergency_hash=NULL,emergency_expires=NULL,locked_at=CASE WHEN $2 THEN now() END WHERE subject=$1 AND (locked_at IS NOT NULL)<>$2"), target, locked)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return domain.Fail("CONFLICT")
	}
	if err = s.revokePilotAuthentication(ctx, tx, target); err != nil {
		return err
	}
	kind := "account_locked"
	if !locked {
		kind = "account_unlocked"
	}
	if err = s.recordSecurityEvent(ctx, tx, target, kind, actor); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
