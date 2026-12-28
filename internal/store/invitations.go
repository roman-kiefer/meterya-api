package store

import (
	"context"
	"encoding/json"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"meterya.local/api/internal/domain"
	"strings"
	"time"
)

func AcceptInvitation(ctx context.Context, tx pgx.Tx, tokenHash string, v Session, register bool) (string, error) {
	var err error
	var id, ws, email, role, status, subject string
	var expiry time.Time
	var version int64
	err = tx.QueryRow(ctx, "SELECT id,workspace_id,email,role,status,expires_at,COALESCE(subject,''),version FROM invitations WHERE token_hash=$1 FOR UPDATE", tokenHash).Scan(&id, &ws, &email, &role, &status, &expiry, &subject, &version)
	if err == pgx.ErrNoRows {
		return "", domain.Fail("INVITATION_UNAVAILABLE")
	}
	if err != nil {
		return "", err
	}
	if !register && status == "ACCEPTED" && subject == v.Subject {
		return ws, nil
	}
	if status != "SENT" || !time.Now().Before(expiry) {
		return "", domain.Fail("INVITATION_UNAVAILABLE")
	}
	if email != strings.ToLower(v.Email) || subject != v.Subject {
		return "", domain.Fail("PERMISSION_DENIED")
	}
	if CanManage(role) && v.ACR != "2" {
		return "", domain.Fail("MFA_REQUIRED")
	}
	if register {
		var known bool
		if err = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM members WHERE lower(email)=$1)", email).Scan(&known); err != nil {
			return "", err
		}
		if known {
			return "", domain.Fail("CONFLICT")
		}
	}
	var workspaceVersion int64
	if err = tx.QueryRow(ctx, "SELECT version FROM workspaces WHERE id=$1 FOR UPDATE", ws).Scan(&workspaceVersion); err != nil {
		return "", err
	}
	// Do not silently change an existing membership through an invitation.
	tag, err := tx.Exec(ctx, "INSERT INTO members(workspace_id,subject,email,role) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING", ws, v.Subject, email, role)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() != 1 {
		return "", domain.Fail("CONFLICT")
	}
	_, err = tx.Exec(ctx, "UPDATE invitations SET status='ACCEPTED',version=version+1 WHERE id=$1", id)
	if err != nil {
		return "", err
	}
	payload, _ := json.Marshal(map[string]string{"workspace_id": ws, "subject": v.Subject, "email": email, "role": role})
	_, err = tx.Exec(ctx, "INSERT INTO events(id,aggregate_id,aggregate_version,workspace_id,event_type,actor,payload) VALUES($1,$2,$3,$4,'InvitationAccepted',$5,$6)", uuid.NewString(), id, version+1, ws, v.Subject, payload)
	if err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, "INSERT INTO events(id,aggregate_id,aggregate_version,workspace_id,event_type,actor,payload) VALUES($1,$2,$3,$2,'WorkspaceMemberAdded',$4,$5)", uuid.NewString(), ws, workspaceVersion+1, v.Subject, payload); err != nil {
		return "", err
	}
	if _, err = tx.Exec(ctx, "UPDATE workspaces SET version=version+1 WHERE id=$1", ws); err != nil {
		return "", err
	}
	return ws, nil
}
