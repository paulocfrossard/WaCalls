package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// bootstrapFixture builds a minimal server around a real auth store so the
// bootstrap invariant can be checked without starting the HTTP server.
func bootstrapFixture(t *testing.T) (*server, *authStore) {
	t.Helper()
	ctx := context.Background()
	db, err := openDB(filepath.Join(t.TempDir(), "bootstrap_admin.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	auth, err := newAuthStore(ctx, db, testLogger())
	if err != nil {
		t.Fatal(err)
	}
	return &server{auth: auth, log: testLogger(), adminUser: "admin"}, auth
}

func assertAdminPassword(t *testing.T, auth *authStore, username, password string) {
	t.Helper()
	_, hash, role, err := auth.getUserByUsername(context.Background(), username)
	if err != nil {
		t.Fatalf("lookup %q: %v", username, err)
	}
	if role != "admin" {
		t.Fatalf("role of %q = %q, want admin", username, role)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)); err != nil {
		t.Fatalf("%q does not authenticate with WACALLS_ADMIN_PASSWORD: %v", username, err)
	}
}

// A legacy operator must not suppress bootstrap: admins, not users, are the
// provisioning invariant.
func TestBootstrapAdminWithLegacyOperator(t *testing.T) {
	s, auth := bootstrapFixture(t)
	ctx := context.Background()
	const bootstrapSecret = "bootstrap-secret-not-a-real-password"
	s.adminPass = bootstrapSecret

	if _, err := auth.insertUserIfAbsent(ctx, "legacy-op", "operator1", []byte("operator-password"), "operator", time.Now().UnixMilli()); err != nil {
		t.Fatalf("seed operator: %v", err)
	}
	if n, err := auth.countAdmins(ctx); err != nil || n != 0 {
		t.Fatalf("precondition admins = %d, %v; want 0", n, err)
	}

	if err := s.bootstrapAdmin(ctx); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if n, err := auth.countAdmins(ctx); err != nil || n != 1 {
		t.Fatalf("admins after bootstrap = %d, %v; want 1", n, err)
	}
	assertAdminPassword(t, auth, "admin", bootstrapSecret)

	// The legacy operator is untouched.
	_, _, role, err := auth.getUserByUsername(ctx, "operator1")
	if err != nil || role != "operator" {
		t.Fatalf("legacy operator role = %q, %v; want operator", role, err)
	}
}

// When the configured username is already held by a non-admin, bootstrap
// promotes that row and applies the environment secret to it.
func TestBootstrapAdminPromotesLegacyUserWithSameUsername(t *testing.T) {
	s, auth := bootstrapFixture(t)
	ctx := context.Background()
	const bootstrapSecret = "promotion-secret-not-a-real-password"
	s.adminPass = bootstrapSecret

	if _, err := auth.insertUserIfAbsent(ctx, "legacy-admin-name", "admin", []byte("old-password"), "operator", time.Now().UnixMilli()); err != nil {
		t.Fatalf("seed legacy user: %v", err)
	}

	if err := s.bootstrapAdmin(ctx); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	assertAdminPassword(t, auth, "admin", bootstrapSecret)
	if n, err := auth.countAdmins(ctx); err != nil || n != 1 {
		t.Fatalf("admins after promotion = %d, %v; want 1", n, err)
	}
}

// An existing admin is reused verbatim: bootstrap must not rotate its secret.
func TestBootstrapAdminDoesNotOverwriteExistingAdmin(t *testing.T) {
	s, auth := bootstrapFixture(t)
	ctx := context.Background()
	s.adminPass = "different-secret"

	if _, err := auth.insertUserIfAbsent(ctx, "real-admin", "admin", []byte("original-secret"), "admin", time.Now().UnixMilli()); err != nil {
		t.Fatalf("seed admin: %v", err)
	}
	if err := s.bootstrapAdmin(ctx); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	_, hash, _, err := auth.getUserByUsername(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte("original-secret")); err != nil {
		t.Fatalf("existing admin password was replaced: %v", err)
	}
}

func TestBootstrapAdminRequiresPasswordWithoutAdmins(t *testing.T) {
	s, auth := bootstrapFixture(t)
	ctx := context.Background()
	s.adminPass = ""
	if _, err := auth.insertUserIfAbsent(ctx, "op-only", "operator1", []byte("pw"), "operator", time.Now().UnixMilli()); err != nil {
		t.Fatalf("seed operator: %v", err)
	}
	if err := s.bootstrapAdmin(ctx); !errors.Is(err, errEmptyDatabaseNoAdminPassword) {
		t.Fatalf("bootstrap error = %v, want errEmptyDatabaseNoAdminPassword", err)
	}
}
