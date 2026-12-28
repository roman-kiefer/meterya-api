package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// Only allow-listed event types and random account references enter the journal.
func (s *Store) securityEvent(ctx context.Context, tx pgx.Tx, subject, kind string) error {
	return s.recordSecurityEvent(ctx, tx, subject, kind, subject)
}
func (s *Store) recordSecurityEvent(ctx context.Context, tx pgx.Tx, subject, kind, actor string) error {
	var id int64
	err := tx.QueryRow(ctx, s.authSQL(`INSERT INTO auth.security_events(account_ref,kind,actor_ref)
 SELECT audit_ref,$2,(SELECT audit_ref FROM auth.pilot_accounts WHERE subject=$3) FROM auth.pilot_accounts WHERE subject=$1 RETURNING id`), subject, kind, actor).Scan(&id)
	if err != nil || kind == "key_rotated" || kind == "login_succeeded" || kind == "profile_updated" {
		return err
	}
	_, err = tx.Exec(ctx, s.authSQL("INSERT INTO auth.security_mail(event_id) VALUES($1)"), id)
	return err
}

type SecurityNotice struct {
	ID       int64
	Kind     string
	Occurred time.Time
	Address  string
	Attempt  int
}

// Release the row lock before SMTP. The lease also schedules a retry if
// delivery fails or the worker exits before acknowledging the message.
func (s *Store) ClaimSecurityNotice(ctx context.Context) (SecurityNotice, error) {
	var n SecurityNotice
	err := s.Pool.QueryRow(ctx, s.authSQL(`WITH candidate AS (
 SELECT event_id FROM auth.security_mail WHERE due_at<=now()
 ORDER BY due_at,event_id LIMIT 1 FOR UPDATE SKIP LOCKED
 ), claimed AS (
 UPDATE auth.security_mail m SET attempts=attempts+1,
 due_at=now()+interval '1 minute' * (1 << least(attempts,6))
 FROM candidate c WHERE m.event_id=c.event_id RETURNING m.event_id,m.attempts
 )
 SELECT e.id,e.kind,e.occurred_at,a.email,c.attempts FROM claimed c
 JOIN auth.security_events e ON e.id=c.event_id
 JOIN auth.pilot_accounts a ON a.audit_ref=e.account_ref`)).Scan(&n.ID, &n.Kind, &n.Occurred, &n.Address, &n.Attempt)
	return n, err
}

func (s *Store) AckSecurityNotice(ctx context.Context, n SecurityNotice) error {
	_, err := s.Pool.Exec(ctx, s.authSQL("DELETE FROM auth.security_mail WHERE event_id=$1 AND attempts=$2"), n.ID, n.Attempt)
	return err
}
