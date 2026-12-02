package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/db"
)

func openTestService(t *testing.T) *Service {
	t.Helper()
	database, err := db.Open("", t.TempDir())
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(context.Background()); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	return New(database, Config{
		SignupCredits:   10,
		SessionTTL:      time.Hour,
		DefaultAtespace: "default",
	})
}

func TestRegisterLoginSessionsAndAPIKeys(t *testing.T) {
	ctx := context.Background()
	svc := openTestService(t)

	if _, err := svc.Register(ctx, "bad-email", "password123", "Bad"); !errors.Is(err, ErrInvalidEmail) {
		t.Fatalf("Register invalid email = %v, want ErrInvalidEmail", err)
	}
	if _, err := svc.Register(ctx, "alice@example.com", "short", "Alice"); !errors.Is(err, ErrWeakPassword) {
		t.Fatalf("Register weak pw = %v, want ErrWeakPassword", err)
	}

	u, err := svc.Register(ctx, "Alice@Example.com", "supersecret9", "Alice")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if u.Email != "alice@example.com" || u.Credits != 10 {
		t.Fatalf("unexpected user: %+v", u)
	}
	if _, err := svc.Register(ctx, "alice@example.com", "supersecret9", "Alice"); !errors.Is(err, ErrEmailTaken) {
		t.Fatalf("duplicate Register = %v, want ErrEmailTaken", err)
	}

	if _, err := svc.AuthenticatePassword(ctx, "alice@example.com", "wrongpass"); !errors.Is(err, ErrInvalidCredentials) {
		t.Fatalf("wrong password = %v, want ErrInvalidCredentials", err)
	}
	authed, err := svc.AuthenticatePassword(ctx, "alice@example.com", "supersecret9")
	if err != nil || authed.ID != u.ID {
		t.Fatalf("AuthenticatePassword = %+v, %v", authed, err)
	}

	// Sessions
	tok, _, err := svc.CreateSession(ctx, u.ID, "test-agent", "127.0.0.1")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	sessUser, err := svc.ValidateSession(ctx, tok)
	if err != nil || sessUser.ID != u.ID {
		t.Fatalf("ValidateSession = %+v, %v", sessUser, err)
	}
	if err := svc.DeleteSession(ctx, tok); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := svc.ValidateSession(ctx, tok); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("ValidateSession after delete = %v, want ErrUnauthorized", err)
	}

	// API Keys
	rawKey, info, err := svc.CreateAPIKey(ctx, u.ID, "CI key")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	keyUser, err := svc.ValidateAPIKey(ctx, rawKey)
	if err != nil || keyUser.ID != u.ID {
		t.Fatalf("ValidateAPIKey = %+v, %v", keyUser, err)
	}
	keys, err := svc.ListAPIKeys(ctx, u.ID)
	if err != nil || len(keys) != 1 || keys[0].ID != info.ID {
		t.Fatalf("ListAPIKeys = %+v, %v", keys, err)
	}
	if err := svc.RevokeAPIKey(ctx, u.ID, info.ID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	if _, err := svc.ValidateAPIKey(ctx, rawKey); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("ValidateAPIKey after revoke = %v, want ErrUnauthorized", err)
	}
}

func TestConcurrentCreditsAndLedger(t *testing.T) {
	ctx := context.Background()
	svc := openTestService(t)

	u, err := svc.Register(ctx, "bob@example.com", "password123", "Bob")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- svc.DeductCredit(ctx, u.ID, "af-job", 1, "job_submit")
		}()
	}
	wg.Wait()
	close(errs)

	var okCount, insufficient int
	for err := range errs {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, ErrInsufficientCredits):
			insufficient++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if okCount != 10 || insufficient != 6 {
		t.Fatalf("ok=%d insufficient=%d, want 10 and 6", okCount, insufficient)
	}

	if err := svc.RefundCredit(ctx, u.ID, "af-job", 2, "job_failed"); err != nil {
		t.Fatalf("RefundCredit: %v", err)
	}
	got, err := svc.GetUserByID(ctx, u.ID)
	if err != nil || got.Credits != 2 {
		t.Fatalf("Credits = %d, %v (want 2)", got.Credits, err)
	}
	ledger, err := svc.ListLedger(ctx, u.ID, 50)
	if err != nil || len(ledger) != 12 {
		t.Fatalf("Ledger len = %d, %v (want 12)", len(ledger), err)
	}
}

func TestGitHubOAuthAndUpsert(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "gho_test_token"})
		case "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 4242, "login": "octocat", "name": "The Octocat", "email": ""})
		case "/user/emails":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"email": "octo@github.com", "primary": true, "verified": true},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	gh := &GitHubOAuth{
		ClientID:     "cid",
		ClientSecret: "csec",
		RedirectURL:  "http://127.0.0.1/cb",
		AuthURL:      srv.URL + "/login/oauth/authorize",
		TokenURL:     srv.URL + "/login/oauth/access_token",
		APIBaseURL:   srv.URL,
		HTTPClient:   srv.Client(),
	}
	ctx := context.Background()
	prof, err := gh.ExchangeAndFetchUser(ctx, "code-123")
	if err != nil {
		t.Fatalf("ExchangeAndFetchUser: %v", err)
	}
	if prof.ID != "4242" || prof.Email != "octo@github.com" {
		t.Fatalf("profile = %+v", prof)
	}

	svc := openTestService(t)
	u1, err := svc.UpsertGitHubUser(ctx, prof.ID, prof.Email, prof.Name)
	if err != nil || u1.Credits != 10 || !u1.HasGitHub {
		t.Fatalf("UpsertGitHubUser 1 = %+v, %v", u1, err)
	}
	u2, err := svc.UpsertGitHubUser(ctx, prof.ID, prof.Email, prof.Name)
	if err != nil || u2.ID != u1.ID {
		t.Fatalf("UpsertGitHubUser 2 = %+v, %v", u2, err)
	}
}

func TestAdminBootstrapCreditsAndRoles(t *testing.T) {
	ctx := context.Background()
	svc := openTestService(t)

	// First registered user becomes admin automatically.
	first, err := svc.Register(ctx, "first@example.com", "password123", "First")
	if err != nil || first.Role != "admin" {
		t.Fatalf("first user = %+v, %v (want role=admin)", first, err)
	}
	second, err := svc.Register(ctx, "second@example.com", "password123", "Second")
	if err != nil || second.Role != "user" {
		t.Fatalf("second user = %+v, %v (want role=user)", second, err)
	}

	// Cannot demote the last admin.
	userRole := "user"
	if _, err := svc.UpdateUserAdmin(ctx, first.ID, &userRole, nil); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("demote last admin = %v, want ErrLastAdmin", err)
	}

	// Adjust credits (+15, -5, and underflow check).
	updated, err := svc.AdjustCredits(ctx, second.ID, 15, "promo")
	if err != nil || updated.Credits != 25 {
		t.Fatalf("AdjustCredits(+15) = %+v, %v", updated, err)
	}
	if _, err := svc.AdjustCredits(ctx, second.ID, -100, "too_much"); !errors.Is(err, ErrInsufficientCredits) {
		t.Fatalf("AdjustCredits(-100) = %v, want ErrInsufficientCredits", err)
	}

	// Promote second to admin and change atespace, then demote first.
	adminRole := "admin"
	space := "pro-tier"
	promoted, err := svc.UpdateUserAdmin(ctx, second.ID, &adminRole, &space)
	if err != nil || promoted.Role != "admin" || promoted.Atespace != "pro-tier" {
		t.Fatalf("UpdateUserAdmin = %+v, %v", promoted, err)
	}
	if _, err := svc.UpdateUserAdmin(ctx, first.ID, &userRole, nil); err != nil {
		t.Fatalf("demote first after second promoted: %v", err)
	}

	users, err := svc.ListUsers(ctx, 50)
	if err != nil || len(users) != 2 {
		t.Fatalf("ListUsers = %+v, %v", users, err)
	}
	ledger, err := svc.ListAllLedger(ctx, 50)
	if err != nil || len(ledger) < 3 {
		t.Fatalf("ListAllLedger = %d, %v", len(ledger), err)
	}
	stats, err := svc.GetAdminStats(ctx)
	if err != nil || stats.TotalUsers != 2 || stats.AdminUsers != 1 || stats.TotalCredits != 35 {
		t.Fatalf("GetAdminStats = %+v, %v", stats, err)
	}
}
