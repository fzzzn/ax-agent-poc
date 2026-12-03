package agents

import (
	"context"
	"errors"
	"testing"

	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/db"
)

func TestAgentsSeedAndCRUD(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open("", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	for _, uid := range []string{"u-alice", "u-bob"} {
		if _, err := d.ExecContext(ctx, d.Rebind(`INSERT INTO users (id, email, name, created_at, updated_at) VALUES (?, ?, ?, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`), uid, uid+"@example.com", uid); err != nil {
			t.Fatal(err)
		}
	}

	mgr := NewManager(d)
	if err := mgr.EnsureDefaults(ctx, "omp-9router", "nine-router", "openai/deepseek-v4.1-flash-1017"); err != nil {
		t.Fatalf("EnsureDefaults: %v", err)
	}
	// Idempotent re-seed.
	if err := mgr.EnsureDefaults(ctx, "omp-9router", "nine-router", "openai/deepseek-v4.1-flash-1017"); err != nil {
		t.Fatalf("EnsureDefaults second call: %v", err)
	}

	alice := auth.User{ID: "u-alice", Role: "user"}
	bob := auth.User{ID: "u-bob", Role: "user"}

	list, err := mgr.List(ctx, alice.ID)
	if err != nil || len(list) != 4 {
		t.Fatalf("expected 4 seeded agents, got %d (%v)", len(list), err)
	}

	// Non-admin cannot delete system agent.
	if err := mgr.Delete(ctx, alice, "ag-sys-auditor"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden deleting system agent, got %v", err)
	}

	// Create custom read-only agent.
	created, err := mgr.Create(ctx, alice, CreateInput{
		Name:        "Repo Reviewer",
		Description: "Checks PRs",
		Engine:      "builtin",
		AXWorkspace: "omp-9router",
		AXGateway:   "nine-router",
		Tools:       []string{"read_file", "grep"},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.Slug != "repo-reviewer" || len(created.Tools) != 2 {
		t.Fatalf("unexpected created agent: %+v", created)
	}

	// Bob cannot see Alice's private agent.
	if _, err := mgr.Get(ctx, bob.ID, created.ID); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("expected ErrAgentNotFound for bob, got %v", err)
	}

	newName := "Strict Reviewer"
	updated, err := mgr.Update(ctx, alice, created.ID, PatchInput{Name: &newName})
	if err != nil || updated.Name != newName || updated.Slug != "strict-reviewer" {
		t.Fatalf("Update = %+v, %v", updated, err)
	}

	if err := mgr.Delete(ctx, alice, created.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
}
