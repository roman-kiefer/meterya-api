package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"meterya.local/api/internal/store"
)

func TestLocalArchiveValidation(t *testing.T) {
	key := bytes.Repeat([]byte{1}, 32)
	backup := bytes.Repeat([]byte{2}, 32)
	box, err := archiveCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	secret := box.Seal(nil, nil, []byte("JBSWY3DPEHPK3PXP"), []byte("id"))
	origin := "https://example.test"
	a := authSnapshot{origin, base64.RawStdEncoding.EncodeToString(key), time.Now(), store.LocalCredentials{
		Accounts: json.RawMessage(fmt.Sprintf(`[{"subject":"id","totp_secret":"\\x%x"}]`, secret)), Passkeys: json.RawMessage("[]"), Codes: json.RawMessage("[]")}}
	if err = a.validate(origin, backup); err != nil {
		t.Fatal(err)
	}
	if a.validate(origin, key) == nil || a.validate("https://other.test", backup) == nil {
		t.Fatal("accepted reused key or changed origin")
	}
	only := a
	only.Data.Accounts = json.RawMessage(`[{"subject":"id","totp_secret":null}]`)
	if only.validate(origin, backup) == nil {
		t.Fatal("accepted missing factor")
	}
	only.Data.Passkeys = json.RawMessage(`[{"subject":"id","credential_id":"\\x01","credential":{"id":"AQ==","publicKey":"Ag=="}}]`)
	if err := only.validate(origin, backup); err != nil {
		t.Fatal(err)
	}
	a.Key = base64.RawStdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32))
	if a.validate(origin, backup) == nil {
		t.Fatal("accepted wrong TOTP key")
	}
}

func TestLocalArchiveRejectsInvalidInput(t *testing.T) {
	dir := t.TempDir()
	keyFile, file := filepath.Join(dir, "backup.key"), filepath.Join(dir, "archive")
	t.Setenv("AUTH_BACKUP_KEY_FILE", keyFile)
	key := bytes.Repeat([]byte{4}, 32)
	if err := writeNew(keyFile, []byte(base64.RawStdEncoding.EncodeToString(key))); err != nil {
		t.Fatal(err)
	}
	if writeNew(keyFile, []byte("replacement")) == nil {
		t.Fatal("overwrote key")
	}
	box, err := archiveCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	encrypted := box.Seal(nil, nil, []byte("{}"), []byte(archiveVersion))
	encrypted[0] ^= 1
	for _, input := range [][]byte{encrypted, encrypted[:8]} {
		if err = os.WriteFile(file, input, 0600); err != nil {
			t.Fatal(err)
		}
		err = authArchive(t.Context(), nil, "auth-restore", []string{"-file", file})
		if err == nil || err.Error() != "invalid authentication archive or backup key" {
			t.Fatal("expected authentication failure", err)
		}
	}
}
