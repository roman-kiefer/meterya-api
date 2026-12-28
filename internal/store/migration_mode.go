package store

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

type MigrationConfig struct{ Mode, Issuer, Origin, Operator string }
type MigrationAccount struct {
	Subject, Status string
	Operator        bool
	Memberships     []MigrationMembership
}
type MigrationMembership struct {
	Workspace, Role string
	Active          bool
}
type MigrationReport struct {
	Mode            string
	Ready           bool
	OpenInvitations int
	Accounts        []MigrationAccount
}

func (s *Store) migrationMode(ctx context.Context, tx pgx.Tx, c MigrationConfig) (string, error) {
	var mode, issuer, origin, op string
	err := tx.QueryRow(ctx, s.authSQL("SELECT mode,issuer,origin,operator_subject FROM auth.migration_mode")).Scan(&mode, &issuer, &origin, &op)
	if errors.Is(err, pgx.ErrNoRows) {
		return "unmanaged", nil
	}
	if err != nil {
		return "", err
	}
	if c.Origin != origin || c.Operator != op || (c.Mode != "local" && issuer != c.Issuer) {
		return "", errors.New("migration origin, issuer or operator mismatch")
	}
	return mode, nil
}

func (s *Store) CheckMigrationMode(ctx context.Context, c MigrationConfig) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	mode, err := s.migrationMode(ctx, tx, c)
	if err != nil {
		return err
	}
	if mode == "unmanaged" && c.Mode != "bridge" {
		if c.Mode == "local" {
			var legacy bool
			err = tx.QueryRow(ctx, s.authSQL("SELECT EXISTS(SELECT FROM members m WHERE m.active AND NOT EXISTS(SELECT FROM auth.pilot_accounts a WHERE a.subject=m.subject))")).Scan(&legacy)
			if err != nil {
				return err
			}
			if legacy {
				return errors.New("unmigrated members require the migration bridge")
			}
		}
		return nil
	}
	if mode != c.Mode {
		return errors.New("authentication mode differs from the migration state, use auth-migration")
	}
	return nil
}

func (s *Store) MigrationEligible(ctx context.Context, sub, operator string) bool {
	var eligible bool
	err := s.Pool.QueryRow(ctx, "SELECT $1::text=$2 OR EXISTS(SELECT FROM members WHERE subject=$1 AND active)", sub, operator).Scan(&eligible)
	return err == nil && eligible && sub != ""
}

// Report all membership rows, including inactive ones. Never infer identity from email.
func (s *Store) Migration(ctx context.Context, c MigrationConfig, action string, confirm bool) (MigrationReport, error) {
	var r MigrationReport
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
	if err != nil {
		return r, err
	}
	defer tx.Rollback(ctx)
	if action != "status" && c.Mode != "bridge" {
		return r, errors.New("state changes require the original bridge configuration")
	}
	if action != "status" && confirm {
		var ok bool
		if err = tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1)", int64(keyLock)).Scan(&ok); err != nil || !ok {
			return r, errors.New("stop all API replicas before changing mode")
		}
	}
	r.Mode, err = s.migrationMode(ctx, tx, c)
	if err != nil {
		return r, err
	}
	rows, err := tx.Query(ctx, s.authSQL(`WITH ids AS (
 SELECT subject FROM members UNION SELECT subject FROM auth.pilot_accounts UNION SELECT $1::text WHERE $1<>'')
 SELECT i.subject, i.subject=$1,
 CASE WHEN a.subject IS NULL THEN 'pending'
 WHEN a.locked_at IS NOT NULL THEN 'locked'
 WHEN a.emergency_required OR EXISTS(SELECT FROM auth.pilot_flows f WHERE f.subject=i.subject AND f.purpose='recovery' AND expires_at>now()) THEN 'recovering'
 WHEN EXISTS(SELECT FROM auth.security_events e WHERE e.account_ref=a.audit_ref AND e.kind='login_succeeded') THEN 'verified'
 ELSE 'enrolled' END,
 coalesce(m.workspace_id::text,''),coalesce(m.role,''),coalesce(m.active,false)
 FROM ids i LEFT JOIN auth.pilot_accounts a USING(subject) LEFT JOIN members m USING(subject)
 ORDER BY i.subject,m.workspace_id`), c.Operator)
	if err != nil {
		return r, err
	}
	defer rows.Close()
	admin := false
	r.Ready = true
	for rows.Next() {
		var a MigrationAccount
		var m MigrationMembership
		if err = rows.Scan(&a.Subject, &a.Operator, &a.Status, &m.Workspace, &m.Role, &m.Active); err != nil {
			return r, err
		}
		if (a.Operator || m.Active) && a.Status != "verified" {
			r.Ready = false
		}
		if m.Active && m.Role == "ADMIN" && a.Status == "verified" {
			admin = true
		}
		if len(r.Accounts) == 0 || r.Accounts[len(r.Accounts)-1].Subject != a.Subject {
			r.Accounts = append(r.Accounts, a)
		}
		last := &r.Accounts[len(r.Accounts)-1]
		if m.Workspace != "" {
			last.Memberships = append(last.Memberships, m)
		}
	}
	if err = rows.Err(); err != nil {
		return r, err
	}
	if err = tx.QueryRow(ctx, s.authSQL(`SELECT count(*) FROM invitations i WHERE status IN ('PENDING','SENT') AND expires_at>now()
 AND coalesce(i.subject,'') NOT LIKE 'local:%'
 AND NOT EXISTS(SELECT FROM auth.pilot_accounts a WHERE a.subject=i.subject)`)).Scan(&r.OpenInvitations); err != nil {
		return r, err
	}
	r.Ready = r.Ready && admin && r.OpenInvitations == 0
	if action == "status" || !confirm {
		return r, nil
	}
	switch action {
	case "begin":
		if r.Mode != "unmanaged" || c.Mode != "bridge" || c.Issuer == "" || c.Origin == "" {
			return r, errors.New("begin requires an unmanaged installation with bridge configuration")
		}
		_, err = tx.Exec(ctx, s.authSQL("INSERT INTO auth.migration_mode(mode,issuer,origin,operator_subject) VALUES('bridge',$1,$2,$3)"), c.Issuer, c.Origin, c.Operator)
		r.Mode = "bridge"
	case "cutover", "rollback":
		if action == "cutover" {
			if r.Mode != "bridge" || !r.Ready {
				return r, errors.New("cutover requires bridge mode and a ready migration report")
			}
			r.Mode = "local"
		} else {
			if r.Mode != "local" || c.Mode != "bridge" {
				return r, errors.New("rollback requires local state and original bridge configuration")
			}
			r.Mode = "bridge"
		}
		_, err = tx.Exec(ctx, s.authSQL("UPDATE auth.migration_mode SET mode=$1,changed_at=now()"), r.Mode)
	default:
		return r, errors.New("unknown migration action")
	}
	if err != nil {
		return r, err
	}
	if _, err = tx.Exec(ctx, s.authSQL("DELETE FROM sessions; DELETE FROM oidc_states; DELETE FROM auth.pilot_sessions; DELETE FROM auth.pilot_flows; DELETE FROM auth.pilot_ceremonies")); err != nil {
		return r, err
	}
	return r, tx.Commit(ctx)
}
