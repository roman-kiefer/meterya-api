package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"

	"meterya.local/api/internal/auth"
	"meterya.local/api/internal/store"
)

func rotateAuthKey(ctx context.Context, s *store.Store, args []string) error {
	f := flag.NewFlagSet("auth-rotate", flag.ContinueOnError)
	confirm := f.Bool("confirm", false, "commit rotation and revoke local sessions")
	out := f.String("key-out", "", "new private key file")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 || *confirm != (*out != "") {
		return errors.New("preview without arguments or supply -confirm and -key-out together")
	}
	encoded, err := localKey()
	if err != nil {
		return err
	}
	key, err := base64.RawStdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return errors.New("invalid current key")
	}
	old, err := archiveCipher(key)
	if err != nil {
		return err
	}
	raw := make([]byte, 32)
	if _, err = rand.Read(raw); err != nil {
		return err
	}
	next, err := archiveCipher(raw)
	if err != nil {
		return err
	}
	var publish func() error
	if *confirm {
		publish = func() error { return writeNew(*out, []byte(base64.RawStdEncoding.EncodeToString(raw)+"\n")) }
	}
	count, err := s.RotateAuthKey(ctx, old, next, publish)
	if err != nil {
		return err
	}
	fmt.Printf("Local accounts checked: %d (rotation committed=%t)\n", count, *confirm)
	return nil
}

func emergency(ctx context.Context, p *auth.Pilot, args []string) error {
	f := flag.NewFlagSet("auth-recover", flag.ContinueOnError)
	subject := f.String("subject", "", "verified local account subject")
	email := f.String("email", "", "current verified email address")
	confirm := f.Bool("confirm", false, "invalidate all sessions and factors and require enrollment")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 || !*confirm || *subject == "" || *email == "" {
		return errors.New("use auth-recover -subject ID -email ADDRESS -confirm")
	}
	if err := p.EmergencyRecovery(ctx, *subject, *email); err != nil {
		return err
	}
	fmt.Println("Recovery sent. Password and confirmation of a new authenticator required.")
	return nil
}
