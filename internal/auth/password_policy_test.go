package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"meterya.local/api/internal/store"
)

func TestLocalPasswordPolicy(t *testing.T) {
	p := new(Pilot)
	file := filepath.Join(t.TempDir(), "blocked")
	const blocked = "a listed sample passphrase"
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"", "invalid", strings.Repeat("x", 64)} {
		write(bad)
		if p.LoadPasswordBlocklist(file) == nil {
			t.Fatal("accepted invalid list")
		}
	}
	write(strings.ToUpper(store.Hash(blocked)) + "\n")
	if err := p.LoadPasswordBlocklist(file); err != nil {
		t.Fatal(err)
	}
	const email = "person@example.test"
	const name = "long-account-name"
	for _, value := range []string{"too short", strings.Repeat("ab", 65), strings.Repeat(" ", 16), "password123456789", "123456789012345", strings.Repeat("a", 18), email, strings.ToUpper(name), blocked, strings.ToUpper(blocked), "a long passphrase\xff"} {
		if p.acceptPassword(value, email, name) {
			t.Error("accepted a disallowed password")
		}
	}
	for _, value := range []string{"café moon river", strings.Repeat("🗝火", 64), "a very long sentence with spaces"} {
		if !p.acceptPassword(value, email, name) {
			t.Error("rejected a valid passphrase")
		}
	}
}
