package store

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var ErrAlreadyMigrated = errors.New("account has migrated")

func authSchemaFor(schema string) string {
	if schema == "public" {
		return "auth"
	}
	return schema + "_auth"
}

func (s *Store) authSQL(query string) string {
	if s.authSchema == "" || s.authSchema == "auth" {
		return query
	}
	return strings.ReplaceAll(query, "auth.", pgx.Identifier{s.authSchema}.Sanitize()+".")
}

type PilotFlow struct {
	InvitationHash                         string
	Reset                                  bool
	Purpose, Subject, LegacySessionHash    string
	Email, Username, CSRF, Nonce, Verifier string
	TOTPSecret                             []byte
	StartedAt, ExpiresAt                   time.Time
}

type PilotAccount struct {
	Subject, Email, Username       string
	Salt, PasswordHash, TOTPSecret []byte
	PasswordVersion                int
}

func AccountScope(subject string) string { return "user:" + Hash(subject) }

func (s *Store) AllowPilotAttempt(ctx context.Context, purpose, scope string, limit int) (bool, error) {
	tag, err := s.Pool.Exec(ctx, s.authSQL(`
		INSERT INTO auth.account_attempts (purpose,scope,window_start,attempts) VALUES ($1,$3,now(),1)
		ON CONFLICT (purpose,scope) DO UPDATE SET
			window_start=CASE WHEN account_attempts.window_start <= now()-interval '5 minutes' THEN now() ELSE account_attempts.window_start END,
			attempts=CASE WHEN account_attempts.window_start <= now()-interval '5 minutes' THEN 1 ELSE account_attempts.attempts+1 END
		WHERE account_attempts.window_start <= now()-interval '5 minutes' OR account_attempts.attempts < $2`), purpose, limit, scope)
	return tag.RowsAffected() == 1, err
}

func (s *Store) SavePilotFlow(ctx context.Context, token string, v PilotFlow) error {
	_, err := s.Pool.Exec(ctx, s.authSQL(`
		INSERT INTO auth.pilot_flows(token_hash,purpose,subject,legacy_session_hash,email,username,csrf,nonce,verifier,totp_secret,started_at,expires_at,invitation_hash)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`),
		Hash(token), v.Purpose, v.Subject, v.LegacySessionHash, v.Email, v.Username, v.CSRF, v.Nonce, v.Verifier, v.TOTPSecret, v.StartedAt, v.ExpiresAt, v.InvitationHash)
	return err
}

const pilotFlowColumns = "purpose,subject,legacy_session_hash,email,username,csrf,nonce,verifier,totp_secret,started_at,expires_at,pending_hash IS NOT NULL,invitation_hash"

func scanPilotFlow(row pgx.Row) (PilotFlow, error) {
	var v PilotFlow
	err := row.Scan(&v.Purpose, &v.Subject, &v.LegacySessionHash, &v.Email, &v.Username, &v.CSRF, &v.Nonce, &v.Verifier, &v.TOTPSecret, &v.StartedAt, &v.ExpiresAt, &v.Reset, &v.InvitationHash)
	return v, err
}

func (s *Store) PilotFlow(ctx context.Context, token, purpose string) (PilotFlow, error) {
	return scanPilotFlow(s.Pool.QueryRow(ctx, s.authSQL("SELECT "+pilotFlowColumns+" FROM auth.pilot_flows WHERE token_hash=$1 AND purpose=$2 AND expires_at>now()"), Hash(token), purpose))
}

func (s *Store) ConsumePilotMigration(ctx context.Context, token, legacyHash, subject string) (PilotFlow, error) {
	return scanPilotFlow(s.Pool.QueryRow(ctx, s.authSQL("DELETE FROM auth.pilot_flows WHERE token_hash=$1 AND purpose='migration' AND legacy_session_hash=$2 AND subject=$3 AND expires_at>now() RETURNING "+pilotFlowColumns), Hash(token), legacyHash, subject))
}

// Serialize local activation and the issuance of new legacy sessions for this subject.
func lockAuthSubject(ctx context.Context, tx pgx.Tx, subject string) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 55111))", subject)
	return err
}

func (s *Store) SaveLegacySession(ctx context.Context, token string, v Session) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockAuthSubject(ctx, tx, v.Subject); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, s.authSQL(`
		INSERT INTO sessions(token_hash,subject,email,acr,csrf,expires_at)
		SELECT $1,$2,$3,$4,$5,$6 WHERE NOT EXISTS (SELECT 1 FROM auth.pilot_accounts WHERE subject=$2)`),
		Hash(token), v.Subject, v.Email, v.ACR, v.CSRF, v.Expires)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrAlreadyMigrated
	}
	return tx.Commit(ctx)
}

func (s *Store) PilotMigrated(ctx context.Context, subject string) (bool, error) {
	var active bool
	err := s.Pool.QueryRow(ctx, s.authSQL("SELECT EXISTS(SELECT 1 FROM auth.pilot_accounts WHERE subject=$1)"), subject).Scan(&active)
	return active, err
}

func (s *Store) ActivatePilotAccount(ctx context.Context, flowToken string, flow PilotFlow, account PilotAccount, step int64) error {
	if len(flow.TOTPSecret) == 0 {
		return pgx.ErrNoRows
	}
	return s.activatePilotAccount(ctx, flowToken, flow, account, step, nil)
}

func (s *Store) ActivatePilotWithPasskey(ctx context.Context, flowToken string, flow PilotFlow, account PilotAccount, key PilotPasskey) error {
	if len(key.ID) == 0 || len(key.Data) == 0 || (flow.InvitationHash != "" && !flow.MemberSetup()) {
		return pgx.ErrNoRows
	}
	flow.TOTPSecret = nil
	return s.activatePilotAccount(ctx, flowToken, flow, account, -1, &key)
}

func (s *Store) activatePilotAccount(ctx context.Context, flowToken string, flow PilotFlow, account PilotAccount, step int64, key *PilotPasskey) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockAuthSubject(ctx, tx, flow.Subject); err != nil {
		return err
	}
	var subject string
	if flow.MemberSetup() {
		if key == nil {
			return pgx.ErrNoRows
		}
		workspace, e := s.memberWorkspace(ctx, tx, flow.Subject, flow.Email)
		if e != nil || workspace != flow.Verifier {
			return pgx.ErrNoRows
		}
		subject = flow.Subject
	} else {
		err = tx.QueryRow(ctx, `
  SELECT subject FROM sessions WHERE token_hash=$1 AND subject=$2 AND expires_at>now()
		AND last_seen>now()-interval '30 minutes' FOR UPDATE`, flow.LegacySessionHash, flow.Subject).Scan(&subject)
		if err != nil {
			return err
		}
	}
	tag, err := tx.Exec(ctx, s.authSQL(`
  DELETE FROM auth.pilot_flows WHERE token_hash=$1 AND subject=$2 AND purpose='enrollment'
		AND legacy_session_hash=$3 AND invitation_hash=$4 AND nonce=$5 AND expires_at>clock_timestamp()`), Hash(flowToken), subject, flow.LegacySessionHash, flow.InvitationHash, flow.Nonce)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return pgx.ErrNoRows
	}
	_, err = tx.Exec(ctx, s.authSQL(`
		INSERT INTO auth.pilot_accounts(subject,email,username,password_salt,password_hash,password_version,totp_secret,last_totp_step)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8)`),
		subject, flow.Email, flow.Username, account.Salt, account.PasswordHash, account.PasswordVersion, flow.TOTPSecret, step)
	if err != nil {
		return err
	}
	if key != nil {
		if _, err = tx.Exec(ctx, s.authSQL("INSERT INTO auth.pilot_passkeys(credential_id,subject,credential) VALUES($1,$2,$3)"), key.ID, subject, key.Data); err != nil {
			return err
		}
		if err = s.securityEvent(ctx, tx, subject, "passkey_added"); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(ctx, "DELETE FROM sessions WHERE subject=$1", subject); err != nil {
		return err
	}
	if err = s.securityEvent(ctx, tx, subject, "account_migrated"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) PilotAccount(ctx context.Context, subject string) (PilotAccount, error) {
	var v PilotAccount
	err := s.Pool.QueryRow(ctx, s.authSQL(`
		SELECT subject,email,username,password_salt,password_hash,password_version,totp_secret
		FROM auth.pilot_accounts WHERE subject=$1`), subject).Scan(&v.Subject, &v.Email, &v.Username, &v.Salt, &v.PasswordHash, &v.PasswordVersion, &v.TOTPSecret)
	return v, err
}

func (s *Store) CompletePilotLogin(ctx context.Context, flowToken, sessionToken string, v Session, secret []byte, step int64) error {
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
	tag, err := tx.Exec(ctx, s.authSQL("UPDATE auth.pilot_accounts SET last_totp_step=$2 WHERE subject=$1 AND last_totp_step<$2 AND totp_secret=$3"), v.Subject, step, secret)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return pgx.ErrNoRows
	}
	if err = s.savePilotSession(ctx, tx, sessionToken, v); err != nil {
		return err
	}
	if err = s.securityEvent(ctx, tx, v.Subject, "login_succeeded"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Store) consumePilotLogin(ctx context.Context, tx pgx.Tx, flowToken, subject string) error {
	tag, err := tx.Exec(ctx, s.authSQL(`
		DELETE FROM auth.pilot_flows WHERE token_hash=$1 AND subject=$2 AND purpose='login' AND expires_at>now()
		AND NOT EXISTS (SELECT 1 FROM auth.pilot_flows WHERE subject=$2 AND purpose='recovery' AND expires_at>now())`), Hash(flowToken), subject)
	if err == nil && tag.RowsAffected() != 1 {
		return pgx.ErrNoRows
	}
	return err
}

func (s *Store) savePilotSession(ctx context.Context, tx pgx.Tx, sessionToken string, v Session) error {
	if _, err := tx.Exec(ctx, s.authSQL("DELETE FROM auth.account_attempts WHERE scope=$1 AND purpose IN ('password','totp','assertion','recovery_code')"), AccountScope(v.Subject)); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, s.authSQL("INSERT INTO auth.pilot_sessions(token_hash,subject,csrf,expires_at) SELECT $1,$2,$3,$4 FROM auth.pilot_accounts WHERE subject=$2 AND locked_at IS NULL AND emergency_required IS NOT TRUE"), Hash(sessionToken), v.Subject, v.CSRF, v.Expires)
	if err == nil && tag.RowsAffected() != 1 {
		return pgx.ErrNoRows
	}
	return err
}

func (s *Store) PilotSession(ctx context.Context, token, subject string) (Session, error) {
	return s.pilotSession(ctx, token, subject, false)
}
func (s *Store) LocalSession(ctx context.Context, token, migrationSubject string) (Session, error) {
	return s.pilotSession(ctx, token, migrationSubject, true)
}
func (s *Store) pilotSession(ctx context.Context, token, subject string, invited bool) (Session, error) {
	v := Session{ACR: "2", Local: true}
	err := s.Pool.QueryRow(ctx, s.authSQL(`
		UPDATE auth.pilot_sessions sess SET last_seen=now() FROM auth.pilot_accounts account
		WHERE sess.token_hash=$1 AND (sess.subject=$2 OR ($3 AND ($2='' OR account.invitation_verified_at IS NOT NULL))) AND account.subject=sess.subject AND account.locked_at IS NULL
		AND sess.expires_at>now() AND sess.last_seen>now()-interval '30 minutes'
		RETURNING sess.subject,account.email,sess.csrf,sess.expires_at,sess.authenticated_at`), Hash(token), subject, invited).Scan(&v.Subject, &v.Email, &v.CSRF, &v.Expires, &v.AuthenticatedAt)
	return v, err
}

func (s *Store) DeletePilotSession(ctx context.Context, token string) error {
	_, err := s.Pool.Exec(ctx, s.authSQL("DELETE FROM auth.pilot_sessions WHERE token_hash=$1"), Hash(token))
	return err
}

func (s *Store) SweepPilotAuth(ctx context.Context) error {
	_, err := s.Pool.Exec(ctx, s.authSQL(`
		UPDATE auth.pilot_accounts SET emergency_hash=NULL,emergency_expires=NULL WHERE emergency_expires<=now();
		DELETE FROM auth.account_attempts WHERE window_start<=now()-interval '5 minutes';
		DELETE FROM auth.pilot_flows WHERE expires_at<=now();
		DELETE FROM auth.pilot_ceremonies WHERE expires_at<=now();
		DELETE FROM auth.pilot_sessions WHERE expires_at<=now() OR last_seen<=now()-interval '30 minutes'`))
	return err
}

// A migration precedes the account referenced by regular passkey ceremonies.
// Keep the pending registration on the expiring flow and consume it once.
func (s *Store) SaveMigrationRegistration(ctx context.Context, token, subject string, data []byte) error {
	tag, err := s.Pool.Exec(ctx, s.authSQL(`UPDATE auth.pilot_flows SET migration_registration=$3
 WHERE token_hash=$1 AND subject=$2 AND purpose='enrollment' AND (invitation_hash='' OR nonce='member-setup') AND expires_at>now()`), Hash(token), subject, data)
	if err == nil && tag.RowsAffected() != 1 {
		return pgx.ErrNoRows
	}
	return err
}
func (s *Store) ConsumeMigrationRegistration(ctx context.Context, token, subject string) ([]byte, error) {
	var data []byte
	err := s.Pool.QueryRow(ctx, s.authSQL(`WITH pending AS (
 SELECT token_hash,migration_registration FROM auth.pilot_flows
 WHERE token_hash=$1 AND subject=$2 AND purpose='enrollment' AND (invitation_hash='' OR nonce='member-setup')
 AND expires_at>now() AND migration_registration IS NOT NULL FOR UPDATE)
 UPDATE auth.pilot_flows f SET migration_registration=NULL FROM pending
 WHERE f.token_hash=pending.token_hash RETURNING pending.migration_registration`), Hash(token), subject).Scan(&data)
	return data, err
}
