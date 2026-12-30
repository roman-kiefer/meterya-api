package store

import (
	"context"
	"crypto/cipher"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// A serving process holds a shared lock on a dedicated connection. Rotation
// takes the exclusive transaction lock before validating or writing any seeds.
const keyLock = 76213908013

func (s *Store) HoldAuthKey(ctx context.Context, box cipher.AEAD, onLoss func()) (func(), error) {
	conn, err := pgx.ConnectConfig(ctx, s.Pool.Config().ConnConfig.Copy())
	if err != nil {
		return nil, errors.New("cannot establish authentication key guard")
	}
	closeGuard := func() {
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = conn.Close(c)
	}
	var ok bool
	if err = conn.QueryRow(ctx, "SELECT pg_try_advisory_lock_shared($1)", int64(keyLock)).Scan(&ok); err != nil || !ok {
		closeGuard()
		return nil, errors.New("authentication key maintenance in progress")
	}
	if box != nil {
		rows, err := conn.Query(ctx, s.authSQL("SELECT subject,totp_secret FROM auth.pilot_accounts WHERE totp_secret IS NOT NULL"))
		if err != nil {
			closeGuard()
			return nil, errors.New("cannot verify authentication key")
		}
		defer rows.Close()
		for rows.Next() {
			var sub string
			var encrypted []byte
			if rows.Scan(&sub, &encrypted) != nil {
				rows.Close()
				closeGuard()
				return nil, errors.New("cannot read encrypted factors")
			}
			seed, openErr := box.Open(nil, nil, encrypted, []byte(sub))
			clear(seed)
			if openErr != nil {
				rows.Close()
				closeGuard()
				return nil, errors.New("authentication key does not match stored factors")
			}
		}
		if rows.Err() != nil {
			closeGuard()
			return nil, errors.New("cannot verify stored factors")
		}
	}
	// Do not keep serving with a stale key after a database restart.
	if onLoss == nil {
		return closeGuard, nil
	}
	watch, stop := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-watch.Done():
				return
			case <-ticker.C:
				ping, cancel := context.WithTimeout(watch, 3*time.Second)
				err := conn.Ping(ping)
				cancel()
				if err != nil {
					if watch.Err() == nil {
						onLoss()
					}
					return
				}
			}
		}
	}()
	return func() { stop(); <-done; closeGuard() }, nil
}

func (s *Store) RotateAuthKey(ctx context.Context, old, next cipher.AEAD, publish func() error) (int, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	var ok bool
	if err = tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1)", int64(keyLock)).Scan(&ok); err != nil || !ok {
		return 0, errors.New("stop all API replicas before rotating the key")
	}
	if _, err = tx.Exec(ctx, s.authSQL("LOCK TABLE auth.pilot_accounts IN EXCLUSIVE MODE")); err != nil {
		return 0, err
	}
	rows, err := tx.Query(ctx, s.authSQL("SELECT subject,totp_secret FROM auth.pilot_accounts WHERE totp_secret IS NOT NULL"))
	if err != nil {
		return 0, err
	}
	type factor struct {
		Subject   string
		Encrypted []byte
	}
	factors, err := pgx.CollectRows(rows, pgx.RowToStructByPos[factor])
	if err != nil {
		return 0, err
	}
	if len(factors) == 0 {
		return 0, errors.New("no local accounts to rotate")
	}
	for _, f := range factors {
		aad := []byte(f.Subject)
		seed, err := old.Open(nil, nil, f.Encrypted, aad)
		if err != nil {
			return 0, errors.New("authentication key does not match stored factors")
		}
		data := next.Seal(nil, nil, seed, aad)
		clear(seed)
		if _, err = tx.Exec(ctx, s.authSQL("UPDATE auth.pilot_accounts SET totp_secret=$2 WHERE subject=$1"), f.Subject, data); err != nil {
			return 0, err
		}
		if err = s.recordSecurityEvent(ctx, tx, f.Subject, "key_rotated", ""); err != nil {
			return 0, err
		}
	}
	for _, q := range []string{"DELETE FROM auth.pilot_sessions", "DELETE FROM auth.pilot_ceremonies", "DELETE FROM auth.pilot_flows", "UPDATE auth.pilot_accounts SET emergency_hash=NULL,emergency_expires=NULL WHERE emergency_required"} {
		if _, err = tx.Exec(ctx, s.authSQL(q)); err != nil {
			return 0, err
		}
	}
	if publish == nil {
		return len(factors), nil
	}
	if err = publish(); err != nil {
		return 0, err
	}
	return len(factors), tx.Commit(ctx)
}

func (s *Store) IssueEmergency(ctx context.Context, subject, email, digest string) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockAuthSubject(ctx, tx, subject); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, s.authSQL(`UPDATE auth.pilot_accounts SET emergency_required=true,emergency_hash=$3,
 emergency_expires=clock_timestamp()+interval '15 minutes' WHERE subject=$1 AND email=$2 AND locked_at IS NULL`), subject, email, digest)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return pgx.ErrNoRows
	}
	if err = s.revokePilotAuthentication(ctx, tx, subject); err != nil {
		return err
	}
	for _, q := range []string{"DELETE FROM auth.pilot_passkeys WHERE subject=$1", "DELETE FROM auth.pilot_recovery_codes WHERE subject=$1", "DELETE FROM sessions WHERE subject=$1"} {
		if _, err = tx.Exec(ctx, s.authSQL(q), subject); err != nil {
			return err
		}
	}
	if err = s.recordSecurityEvent(ctx, tx, subject, "emergency_issued", ""); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
