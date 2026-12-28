package auth

import (
	"context"
	"errors"
	"strings"
)

// The cohort only controls new migrations. Previously enrolled accounts
// retain local access when the cohort changes or a cutover is rolled back.
func (a *Auth) EnableBridge(cohort, operator, clientID, secret, key string, delivery LocalMail) error {
	ids := map[string]bool{}
	for _, id := range strings.Split(cohort, ",") {
		id = strings.TrimSpace(id)
		if id == "" || id == "*" && cohort != "*" {
			return errors.New("set AUTH_MIGRATION_SUBJECTS to exact subjects or *")
		}
		ids[id] = true
	}
	if clientID == "" || secret == "" {
		return errors.New("dedicated migration client required")
	}
	mail, err := validatedLocalMail(delivery)
	if err != nil {
		return err
	}
	if err = a.enableLocalCredentials("", clientID, secret, key, true); err != nil {
		return err
	}
	p := a.Pilot
	p.cohort = ids
	p.operator = operator
	p.delivery = mail
	p.ResetEnabled = true
	p.InvitationsEnabled = true
	return nil
}

func (p *Pilot) canMigrate(ctx context.Context, subject string) bool {
	if p.auth.LocalOnly || subject == "" {
		return false
	}
	if p.cohort == nil {
		return subject == p.subject
	}
	return (p.cohort["*"] || p.cohort[subject]) && p.auth.Store.MigrationEligible(ctx, subject, p.operator)
}

func (p *Pilot) acceptsLocalSubject(ctx context.Context, subject string) bool {
	return p.auth.LocalOnly || p.cohort != nil || subject == p.subject || p.auth.Store.IsInvitedAccount(ctx, subject)
}
