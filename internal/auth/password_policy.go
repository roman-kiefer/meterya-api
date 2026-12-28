package auth

import (
	"bufio"
	"encoding/hex"
	"errors"
	"meterya.local/api/internal/store"
	"os"
	"strings"
	"unicode/utf8"
)

// LoadPasswordBlocklist runs before serving requests. No password or prefix
// is sent to a third party. Digests here are for lookup only, never storage.
func (p *Pilot) LoadPasswordBlocklist(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	blocked := make(map[string]struct{})
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var digest [32]byte
		if len(line) != 64 || len(blocked) >= 1000000 {
			return errors.New("invalid or oversized password blocklist")
		}
		if _, err = hex.Decode(digest[:], []byte(line)); err != nil {
			return errors.New("invalid password blocklist digest")
		}
		blocked[hex.EncodeToString(digest[:])] = struct{}{}
	}
	if err = scanner.Err(); err != nil {
		return err
	}
	if len(blocked) == 0 {
		return errors.New("empty password blocklist")
	}
	p.blocked = blocked
	return nil
}

func (p *Pilot) acceptPassword(password, email, username string) bool {
	n := utf8.RuneCountInString(password)
	if n < 15 || n > 128 || !utf8.ValidString(password) {
		return false
	}

	// Compare whole values only. Keep the original bytes for Argon2id.
	folded := strings.ToLower(strings.TrimSpace(password))
	if folded == "" || strings.EqualFold(folded, email) || strings.EqualFold(folded, username) {
		return false
	}
	if len(p.blocked) != 0 {
		if _, found := p.blocked[store.Hash(password)]; found {
			return false
		}
		if folded != password {
			if _, found := p.blocked[store.Hash(folded)]; found {
				return false
			}
		}
	}
	for _, base := range []string{"password", "passwort", "meterya", "1234567890", "0123456789", "qwerty", "qwertz", "letmein", "abcdefghij", "abcdefghijklmnopqrstuvwxyz", "admin", "welcome", "iloveyou"} {
		if strings.HasPrefix(strings.Repeat(base, 1+len(folded)/len(base)), folded) {
			return false
		}
		if strings.HasPrefix(folded, base) && strings.Trim(strings.TrimPrefix(folded, base), "0123456789!@#$%._- ") == "" {
			return false
		}
	}
	first, _ := utf8.DecodeRuneInString(folded)
	return strings.Trim(folded, string(first)) != ""
}
