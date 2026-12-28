package auth

import (
	"encoding/base64"
	"testing"
)

func TestMigrationCohort(t *testing.T) {
	a := Auth{Origin: "https://example.test"}
	key := base64.RawStdEncoding.EncodeToString(make([]byte, 32))
	for _, ids := range []string{"", "*,a", "a,,b"} {
		if a.EnableBridge(ids, "", "migration", "secret", key, LocalMail{Mailpit: true}) == nil {
			t.Fatal("invalid migration cohort")
		}
	}
	if err := a.EnableBridge("a, b", "", "migration", "secret", key, LocalMail{Mailpit: true}); err != nil {
		t.Fatal(err)
	}
	if !a.Pilot.cohort["a"] || !a.Pilot.cohort["b"] || a.Pilot.canMigrate(t.Context(), "c") || !a.Pilot.acceptsLocalSubject(t.Context(), "c") {
		t.Fatal("cohort must restrict migration only")
	}
}
