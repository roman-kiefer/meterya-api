package auth

import (
	"context"
	"errors"
	"net"
	"net/mail"
	"strings"
	"unicode/utf8"

	"meterya.local/api/internal/store"
)

type LocalMail struct {
	Address, From, User, Password string
	Mailpit                       bool
}

func validMailbox(address string) bool {
	parsed, err := mail.ParseAddress(address)
	return err == nil && parsed.Address == address && len(address) <= 254 && !strings.ContainsAny(address, "\r\n")
}

func NewLocal(s *store.Store, origin, key string, delivery LocalMail) (*Auth, error) {
	delivery, err := validatedLocalMail(delivery)
	if err != nil {
		return nil, err
	}
	a := &Auth{LocalOnly: true, Origin: origin, Secure: strings.HasPrefix(origin, "https://"), Store: s}
	if err := a.EnablePilot("", "", "", key); err != nil {
		return nil, err
	}
	a.Pilot.delivery = delivery
	a.Pilot.ResetEnabled = true
	a.Pilot.InvitationsEnabled = true
	return a, nil
}

// BootstrapLocal is deliberately available only to the operator CLI.
func (a *Auth) BootstrapLocal(ctx context.Context, name, email string) error {
	name = strings.TrimSpace(name)
	email = normalizePilotID(email)
	if !a.LocalOnly || !validMailbox(email) || name == "" || utf8.RuneCountInString(name) > 100 {
		return errors.New("local bootstrap requires a workspace name and an administrator email")
	}
	token := Random()
	if err := a.Store.IssueBootstrap(ctx, name, email, token); err != nil {
		return err
	}
	if err := a.Pilot.sendMail(email, "Set up your Meterya administrator account", "Verify your email within 15 minutes. Set a password and confirm the authenticator before signing in.", a.Origin+"/pilot#invite="+token); err != nil {
		return errors.New("administrator mail delivery failed, rerun bootstrap to replace the link")
	}
	return nil
}

func validatedLocalMail(delivery LocalMail) (LocalMail, error) {
	if delivery.Mailpit {
		delivery = LocalMail{Mailpit: true, Address: "mailpit:1025", From: "meterya@example.test"}
	} else {
		host, port, err := net.SplitHostPort(delivery.Address)
		if err != nil || host == "" || port == "" || !validMailbox(delivery.From) || (delivery.User == "") != (delivery.Password == "") {
			return LocalMail{}, errors.New("configure SMTP_ADDR, SMTP_FROM and optionally both SMTP_USER and SMTP_PASSWORD")
		}
	}
	return delivery, nil
}
