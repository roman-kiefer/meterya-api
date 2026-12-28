package auth

import "testing"

func TestMigrationProof(t *testing.T) {
	const pwd, key = "meterya-password", "meterya-passkey"
	for _, methods := range [][]string{nil, {}, {pwd}, {key}, {pwd, pwd}, {key, key}, {pwd, "otp"}, {"sso", key}, {pwd, "recovery"}, {pwd, key, "otp"}, {"pwd", "webauthn"}} {
		if migrationProof(methods) {
			t.Errorf("accepted %v", methods)
		}
	}
	if !migrationProof([]string{pwd, key}) || !migrationProof([]string{key, pwd}) {
		t.Fatal("missing valid proof")
	}
}
