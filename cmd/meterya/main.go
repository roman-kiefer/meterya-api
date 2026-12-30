package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"meterya.local/api/internal/auth"
	"meterya.local/api/internal/httpapi"
	"meterya.local/api/internal/store"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

var version = "dev"

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}
func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return fmt.Errorf("DATABASE_URL is required")
	}
	s, err := store.Open(ctx, url)
	if err != nil {
		return fmt.Errorf("database connection or migration failed")
	}
	defer s.Pool.Close()
	mode := "serve"
	if len(os.Args) > 1 {
		mode = os.Args[1]
	}
	authMode := env("AUTH_MODE", "oidc")
	if authMode != "local" && authMode != "oidc" && authMode != "bridge" {
		return fmt.Errorf("unknown AUTH_MODE")
	}
	migration := store.MigrationConfig{Mode: authMode, Issuer: os.Getenv("OIDC_ISSUER"), Origin: os.Getenv("PUBLIC_ORIGIN"), Operator: os.Getenv("OPERATOR_SUBJECT")}
	if mode == "auth-migration" {
		f := flag.NewFlagSet(mode, flag.ContinueOnError)
		action := f.String("action", "status", "status, begin, cutover or rollback")
		confirm := f.Bool("confirm", false, "apply transition and revoke sessions")
		if err = f.Parse(os.Args[2:]); err != nil {
			return err
		}
		if f.NArg() != 0 || (*action != "status" && !*confirm) {
			return fmt.Errorf("provide -action and -confirm for transitions")
		}
		report, err := s.Migration(ctx, migration, *action, *confirm)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(report)
	}
	if mode == "auth-backup" || mode == "auth-restore" {
		if authMode != "local" && !(authMode == "bridge" && mode == "auth-backup") {
			return fmt.Errorf("authentication archives require AUTH_MODE=local")
		}
		return authArchive(ctx, s, mode, os.Args[2:])
	}
	if mode == "auth-rotate" {
		if authMode != "local" {
			return fmt.Errorf("rotation requires AUTH_MODE=local")
		}
		return rotateAuthKey(ctx, s, os.Args[2:])
	}
	var client *auth.Auth
	if authMode == "local" && (mode == "serve" || mode == "bootstrap" || mode == "auth-recover") {
		key, errKey := localKey()
		if errKey != nil {
			return errKey
		}
		client, err = auth.NewLocal(s, os.Getenv("PUBLIC_ORIGIN"), key, auth.LocalMail{
			Mailpit: os.Getenv("AUTH_MAILPIT") == "true", Address: os.Getenv("SMTP_ADDR"), From: os.Getenv("SMTP_FROM"), User: os.Getenv("SMTP_USER"), Password: os.Getenv("SMTP_PASSWORD")})
		if err != nil {
			return err
		}
	}
	if mode == "auth-recover" {
		if authMode != "local" {
			return fmt.Errorf("emergency recovery requires AUTH_MODE=local")
		}
		release, err := client.Pilot.HoldAuthKey(ctx, nil)
		if err != nil {
			return err
		}
		defer release()
		return emergency(ctx, client.Pilot, os.Args[2:])
	}
	if mode == "bootstrap" {
		f := flag.NewFlagSet(mode, flag.ContinueOnError)
		name := f.String("name", "Haushalt", "Workspace name")
		sub := f.String("subject", "", "Verified Keycloak subject")
		email := f.String("email", "", "Admin email")
		if err = f.Parse(os.Args[2:]); err != nil {
			return err
		}
		if authMode == "local" {
			if *sub != "" || f.NArg() != 0 {
				return fmt.Errorf("use bootstrap -name NAME -email EMAIL without a subject in local mode")
			}
			if err = client.BootstrapLocal(ctx, *name, *email); err != nil {
				return err
			}
			fmt.Println("Administrator setup link sent. Complete MFA enrollment within 15 minutes.")
			return nil
		}
		if *sub == "" || *email == "" {
			return fmt.Errorf("subject and email are required")
		}
		id, err := s.Bootstrap(ctx, *name, *sub, *email)
		if err == nil {
			fmt.Println(id)
		}
		return err
	}
	if mode == "rebuild" {
		return s.Rebuild(ctx)
	}
	if mode == "import-monthly" {
		return importMonthly(ctx, s)
	}
	if mode != "serve" && !(mode == "invite-existing-user" && authMode == "bridge") {
		return fmt.Errorf("unknown command")
	}
	server := httpapi.Server{Version: version, Store: s}
	if authMode == "oidc" || authMode == "bridge" {
		origin := env("PUBLIC_ORIGIN", "http://localhost:8080")
		issuer := env("OIDC_ISSUER", origin+"/identity/realms/meterya")
		internal := env("OIDC_INTERNAL_BASE", origin+"/identity")
		client, err = auth.New(ctx, s, origin, issuer, internal, env("OIDC_CLIENT_ID", "meterya-web"), os.Getenv("OIDC_CLIENT_SECRET"))
		if err != nil {
			return err
		}
		if authMode == "bridge" {
			key, e := localKey()
			if e != nil {
				return e
			}
			err = client.EnableBridge(os.Getenv("AUTH_MIGRATION_SUBJECTS"), migration.Operator, os.Getenv("AUTH_PILOT_OIDC_CLIENT_ID"), os.Getenv("AUTH_PILOT_OIDC_CLIENT_SECRET"), key, auth.LocalMail{Mailpit: os.Getenv("AUTH_MAILPIT") == "true", Address: os.Getenv("SMTP_ADDR"), From: os.Getenv("SMTP_FROM"), User: os.Getenv("SMTP_USER"), Password: os.Getenv("SMTP_PASSWORD")})
			if err != nil {
				return err
			}
			if mode == "invite-existing-user" {
				if len(os.Args) != 5 || os.Args[4] != "-confirm" {
					return fmt.Errorf("provide verified subject, email and -confirm")
				}
				if err = s.CheckMigrationMode(ctx, migration); err != nil {
					return err
				}
				return client.Pilot.InviteExistingUser(ctx, os.Args[2], os.Args[3])
			}
		} else {
			if err = client.EnablePilot(os.Getenv("AUTH_PILOT_SUBJECT"), os.Getenv("AUTH_PILOT_OIDC_CLIENT_ID"),
				os.Getenv("AUTH_PILOT_OIDC_CLIENT_SECRET"), os.Getenv("AUTH_PILOT_ENCRYPTION_KEY")); err != nil {
				return err
			}
			if os.Getenv("AUTH_PILOT_INVITATIONS") == "true" && (client.Pilot == nil || os.Getenv("AUTH_PILOT_MAILPIT") != "true") {
				return fmt.Errorf("local invitations require an enabled authentication pilot and AUTH_PILOT_MAILPIT=true")
			}
			if client.Pilot != nil {
				client.Pilot.ResetEnabled = os.Getenv("AUTH_PILOT_MAILPIT") == "true"
				client.Pilot.InvitationsEnabled = client.Pilot.ResetEnabled && os.Getenv("AUTH_PILOT_INVITATIONS") == "true"
			}
		}
		server.Identity = auth.Keycloak{Base: internal, Realm: "meterya", ClientID: "meterya-invitations", Secret: os.Getenv("KEYCLOAK_SERVICE_SECRET"), Client: &http.Client{Timeout: 20 * time.Second}}
	}
	if client.Pilot != nil {
		release, err := client.Pilot.HoldAuthKey(ctx, func() { slog.Error("authentication key guard disconnected"); stop() })
		if err != nil {
			return err
		}
		defer release()
		if path := os.Getenv("AUTH_PASSWORD_BLOCKLIST_FILE"); path != "" {
			if err = client.Pilot.LoadPasswordBlocklist(path); err != nil {
				return err
			}
		}
	}
	if client.Pilot == nil {
		release, err := s.HoldAuthKey(ctx, nil, func() { slog.Error("migration guard disconnected"); stop() })
		if err != nil {
			return err
		}
		defer release()
	}
	if err = s.CheckMigrationMode(ctx, migration); err != nil {
		return err
	}
	if client.Pilot != nil && (authMode == "bridge" || client.LocalOnly || os.Getenv("AUTH_PILOT_MAILPIT") == "true") {
		go client.Pilot.RunSecurityMail(ctx)
	}
	server.Auth = client
	server.OperatorSubject = os.Getenv("OPERATOR_SUBJECT")
	go func() {
		ticker := time.NewTicker(15 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cleanup, cancel := context.WithTimeout(ctx, 30*time.Second)
				_ = s.SweepPhotoDrafts(cleanup)
				if client.Pilot != nil {
					_ = s.SweepPilotAuth(cleanup)
				}
				cancel()
			}
		}
	}()
	httpServer := &http.Server{Addr: env("LISTEN_ADDR", ":8081"), Handler: server.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdown)
	}()
	slog.Info("Meterya API ready", "address", httpServer.Addr)
	if err = httpServer.ListenAndServe(); err == http.ErrServerClosed {
		return nil
	}
	return err
}
func main() {
	if err := run(); err != nil {
		slog.Error("Meterya stopped", "error", err)
		os.Exit(1)
	}
}
