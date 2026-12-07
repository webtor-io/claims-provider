package services

import (
	"context"
	"testing"
	"time"
)

func TestTierAccountAllowed(t *testing.T) {
	for email, want := range map[string]bool{
		"tech-paid@webtor.invalid": true,
		"Tech@Sub.Example.INVALID": true,
		"user@example.com":         false,
		"user@invalid.example.com": false,
		"user@example.invalid.com": false,
		"invalid@example.com":      false,
		"@x.invalid":               false,
		"no-at.invalid":            false,
	} {
		if got := TierAccountAllowed(email); got != want {
			t.Errorf("TierAccountAllowed(%q) = %v, want %v", email, got, want)
		}
	}
}

// A real address is refused before the database is touched (db is nil).
func TestSetTierRefusesRealAccounts(t *testing.T) {
	if _, err := SetTier(context.Background(), nil, "user@example.com", "gold", time.Now()); err == nil {
		t.Fatal("SetTier accepted a real address")
	}
}
