package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/pquerna/otp/totp"
	"meterya.local/api/internal/auth"
	"meterya.local/api/internal/store"
)

const archiveVersion = "meterya-local-auth-v1"
const archiveLimit = 64 << 20

type authSnapshot struct {
	Origin, Key string
	Created     time.Time
	Data        store.LocalCredentials
}

func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, errors.New("cannot read file within size limit")
	}
	return b, nil
}

func localKey() (string, error) {
	key := os.Getenv("AUTH_ENCRYPTION_KEY")
	if path := os.Getenv("AUTH_ENCRYPTION_KEY_FILE"); path != "" {
		if key != "" {
			return "", errors.New("configure only one source for AUTH_ENCRYPTION_KEY")
		}
		b, err := readLimited(path, 128)
		return strings.TrimSpace(string(b)), err
	}
	return key, nil
}

func writeNew(path string, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}

func archiveCipher(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("expected a 32-byte key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

func (a authSnapshot) validate(origin string, backup []byte) error {
	invalid := errors.New("invalid authentication data, origin or encryption key")
	key, err := base64.RawStdEncoding.Strict().DecodeString(a.Key)
	if err != nil || bytes.Equal(key, backup) || origin != a.Origin || a.Created.IsZero() {
		return invalid
	}
	config := auth.Auth{LocalOnly: true, Origin: origin}
	if err = config.EnablePilot("", "", "", a.Key); err != nil {
		return invalid
	}
	box, err := archiveCipher(key)
	if err != nil {
		return invalid
	}
	var accounts []struct {
		Subject    string
		TOTPSecret *string `json:"totp_secret"`
	}
	if json.Unmarshal(a.Data.Accounts, &accounts) != nil || len(accounts) == 0 {
		return invalid
	}
	needPasskey := map[string]bool{}
	for _, row := range accounts {
		if row.Subject == "" {
			return invalid
		}
		if row.TOTPSecret == nil {
			needPasskey[row.Subject] = true
			continue
		}
		ct, err := hex.DecodeString(strings.TrimPrefix(*row.TOTPSecret, "\\x"))
		if err != nil {
			return invalid
		}
		seed, err := box.Open(nil, nil, ct, []byte(row.Subject))
		if err != nil || len(seed) == 0 {
			return invalid
		}
		if _, err = totp.GenerateCode(string(seed), a.Created); err != nil {
			return invalid
		}
	}
	var keys []struct {
		Subject    string
		ID         string `json:"credential_id"`
		Credential webauthn.Credential
	}
	if json.Unmarshal(a.Data.Passkeys, &keys) != nil {
		return invalid
	}
	for _, k := range keys {
		delete(needPasskey, k.Subject)
		id, err := hex.DecodeString(strings.TrimPrefix(k.ID, "\\x"))
		if err != nil || len(id) == 0 || !bytes.Equal(id, k.Credential.ID) || len(k.Credential.PublicKey) == 0 {
			return invalid
		}
	}
	if len(needPasskey) > 0 {
		return invalid
	}
	return nil
}

func authArchive(ctx context.Context, s *store.Store, mode string, args []string) error {
	flags := flag.NewFlagSet(mode, flag.ContinueOnError)
	file := flags.String("file", "", "encrypted authentication archive")
	var confirm bool
	var out string
	if mode == "auth-restore" {
		flags.BoolVar(&confirm, "confirm", false, "commit to a fresh installation")
		flags.StringVar(&out, "key-out", "", "new private encryption key file")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *file == "" || flags.NArg() != 0 || confirm != (out != "") {
		return errors.New("provide -file and use -confirm and -key-out together for restore")
	}
	raw, err := readLimited(os.Getenv("AUTH_BACKUP_KEY_FILE"), 128)
	if err != nil {
		return errors.New("cannot read AUTH_BACKUP_KEY_FILE")
	}
	backup, err := base64.RawStdEncoding.Strict().DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(backup) != 32 {
		return errors.New("use a separate random 32-byte unpadded base64 backup key")
	}
	box, err := archiveCipher(backup)
	if err != nil {
		return err
	}
	origin := os.Getenv("PUBLIC_ORIGIN")
	aad := []byte(archiveVersion)
	if mode == "auth-backup" {
		key, err := localKey()
		if err != nil {
			return err
		}
		data, err := s.ExportCredentials(ctx)
		if err != nil {
			return err
		}
		snapshot := authSnapshot{origin, key, time.Now().UTC(), data}
		if err = snapshot.validate(origin, backup); err != nil {
			return err
		}
		plain, err := json.Marshal(snapshot)
		if err != nil || len(plain) > archiveLimit-box.Overhead() {
			return errors.New("cannot encode authentication archive within 64 MiB")
		}
		return writeNew(*file, box.Seal(nil, nil, plain, aad))
	}
	encrypted, err := readLimited(*file, archiveLimit)
	if err != nil {
		return err
	}
	plain, err := box.Open(nil, nil, encrypted, aad)
	var snapshot authSnapshot
	if err != nil || json.Unmarshal(plain, &snapshot) != nil {
		return errors.New("invalid authentication archive or backup key")
	}
	if err = snapshot.validate(origin, backup); err != nil {
		return err
	}
	var publish func() error
	if confirm {
		publish = func() error { return writeNew(out, []byte(snapshot.Key+"\n")) }
	}
	if err = s.ImportCredentials(ctx, snapshot.Data, publish); err != nil {
		return err
	}
	fmt.Printf("Authentication snapshot %s validated (committed=%t)\n", snapshot.Created.Format(time.RFC3339), confirm)
	return nil
}
