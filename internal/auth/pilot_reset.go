package auth

import (
	"context"
	"crypto/tls"
	"errors"
	"github.com/jackc/pgx/v5"
	"log"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"strings"
	"time"

	"meterya.local/api/internal/store"
)

func (p *Pilot) sendMail(address, subject, instructions, link string) error {
	message, err := securityMessage(p.delivery.From, address, subject, instructions, link)
	if err != nil {
		return err
	}
	cfg := p.delivery
	host, _, err := net.SplitHostPort(cfg.Address)

	if err != nil {
		return err
	}
	conn, err := net.DialTimeout("tcp", cfg.Address, 3*time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err = conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	client, err := smtp.NewClient(conn, host)
	if err != nil {
		return err
	}
	defer client.Close()
	if !cfg.Mailpit {
		if err = client.StartTLS(&tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}); err != nil {
			return err
		}
		if cfg.User != "" {
			if err = client.Auth(smtp.PlainAuth("", cfg.User, cfg.Password, host)); err != nil {
				return err
			}
		}
	}
	from := cfg.From
	if err = client.Mail(from); err != nil {
		return err
	}
	if err = client.Rcpt(address); err != nil {
		return err
	}
	body, err := client.Data()
	if err != nil {
		return err
	}
	_, err = body.Write(message)
	if err != nil {
		return err
	}
	return body.Close()
}

func (p *Pilot) requestReset(w http.ResponseWriter, r *http.Request) {
	if !p.post(w, r) {
		return
	}
	id := normalizePilotID(r.PostForm.Get("identifier"))
	account, err := p.auth.Store.LocalAccount(r.Context(), id, p.subject)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		http.Error(w, "SERVICE_UNAVAILABLE", 503)
		return
	}
	allowed, limitErr := p.auth.Store.AllowPilotAttempt(r.Context(), "reset_mail", attemptScope(account.Subject, id), 3)
	if limitErr != nil {
		http.Error(w, "SERVICE_UNAVAILABLE", 503)
		return
	}
	// Always return the same response, including for throttled mail.
	pilotJSONResponse(w, 200, pilotView{Stage: "resetSent"})
	if !allowed || err != nil || id == "" || (id != account.Email && id != account.Username) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		token := Random()
		now := time.Now()
		flow := store.PilotFlow{Purpose: "reset_link", Subject: account.Subject, StartedAt: now, ExpiresAt: now.Add(15 * time.Minute)}
		if p.auth.Store.SaveResetRequest(ctx, token, flow, account) != nil {
			return
		}
		if p.sendMail(account.Email, "Reset your Meterya password", "Open this link within 15 minutes. A registered factor or recovery code is required.", p.auth.Origin+"/pilot#reset="+token) != nil {
			log.Print("pilot password reset delivery failed")
		}
	}()
}

func (p *Pilot) startReset(w http.ResponseWriter, r *http.Request) {
	if !p.post(w, r) {
		return
	}
	link, password := r.PostForm.Get("token"), r.PostForm.Get("password")
	f, err := p.auth.Store.PilotFlow(r.Context(), link, "reset_link")
	if err != nil || !p.acceptsLocalSubject(r.Context(), f.Subject) {
		http.Error(w, "INVALID_RESET", 400)
		return
	}
	if !p.allow(w, r, f.Subject, "reset_password", 10) {
		return
	}
	account, err := p.auth.Store.PilotAccount(r.Context(), f.Subject)
	if err != nil || !p.acceptPassword(password, account.Email, account.Username) {
		http.Error(w, "INVALID_RESET", 400)
		return
	}
	hash, ok := p.passwordHash(password, randBytes(16))
	if !ok {
		http.Error(w, "SERVICE_UNAVAILABLE", 503)
		return
	}
	token := Random()
	f.CSRF = Random()
	f.Reset = true
	f.ExpiresAt = time.Now().Add(pilotLifetime)
	if err = p.auth.Store.ExchangePilotReset(r.Context(), link, token, f, hash); err != nil {
		http.Error(w, "INVALID_RESET", 400)
		return
	}
	p.setFlow(w, token)
	p.renderFactor(w, r, 200, f, "")
}

func (p *Pilot) factorFlow(r *http.Request) (store.PilotFlow, string, error) {
	if pilotJSON(r) {
		if f, token, err := p.currentFlow(r, "reset"); err == nil {
			return f, token, nil
		}
	}
	return p.currentFlow(r, "login")
}

func (p *Pilot) resetDone(w http.ResponseWriter) {
	p.auth.ClearSessionCookies(w)
	pilotJSONResponse(w, 200, pilotView{Stage: "resetDone"})
}

func securityMessage(from, address, subject, instructions, link string) ([]byte, error) {
	if !validMailbox(from) || !validMailbox(address) || strings.ContainsAny(subject+link, "\r\n\x00") {
		return nil, errors.New("invalid security mail")
	}
	recipient := mail.Address{Address: address}
	if link != "" {
		instructions += "\r\n\r\n" + link + "\r\n\r\nIf you did not request this, ignore this message."
	}
	return []byte("From: Meterya <" + from + ">\r\nTo: " + recipient.String() + "\r\nSubject: " + subject + "\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n" + instructions + "\r\n"), nil
}
