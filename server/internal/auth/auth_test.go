package auth

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"mysync-server/internal/config"
	"mysync-server/internal/storage"
)

// The last-seen throttle map must stay bounded no matter how many distinct
// device ids authenticate.
func TestLastSeenMapBounded(t *testing.T) {
	db, err := storage.NewDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := storage.Migrate(db); err != nil {
		t.Fatal(err)
	}
	svc := NewService(db, &config.Config{JWTSecret: "test-secret-key-for-testing-only", TokenTTL: time.Hour})

	for i := 0; i < maxLastSeenEntries*3; i++ {
		if err := svc.UpdateDeviceLastSeen(fmt.Sprintf("device-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	svc.lastSeenMu.Lock()
	n := len(svc.lastSeenAt)
	svc.lastSeenMu.Unlock()
	if n > maxLastSeenEntries {
		t.Fatalf("lastSeenAt entries=%d, want <= %d", n, maxLastSeenEntries)
	}
}

func TestInviteOnlyRegistration(t *testing.T) {
	db, err := storage.NewDB(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := storage.Migrate(db); err != nil {
		t.Fatal(err)
	}
	svc := NewService(db, &config.Config{
		JWTSecret: "test-secret-key-for-testing-only", TokenTTL: time.Hour,
		RegistrationMode: "invite",
	})
	if _, err := svc.GenerateMagicLink("new@example.com", ""); !errors.Is(err, ErrRegistrationClosed) {
		t.Fatalf("magic link for new email: err=%v, want ErrRegistrationClosed", err)
	}
	if _, err := svc.GenerateWebLoginToken("new@example.com"); !errors.Is(err, ErrRegistrationClosed) {
		t.Fatalf("web login for new email: err=%v, want ErrRegistrationClosed", err)
	}
	// Admin invite still creates the account; then magic link works.
	if _, err := svc.GenerateInviteToken("new@example.com", time.Hour); err != nil {
		t.Fatalf("invite: %v", err)
	}
	if _, err := svc.GenerateMagicLink("new@example.com", ""); err != nil {
		t.Fatalf("magic link for existing account: %v", err)
	}
}
