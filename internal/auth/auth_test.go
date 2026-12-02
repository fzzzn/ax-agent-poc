package auth

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestSeedPersistAndCredits(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	demo, ok := store.GetByKey("af_demo_key_001")
	if !ok {
		t.Fatal("demo tenant missing")
	}
	if demo.Tenant != "demo" || demo.Atespace != "default" || demo.Credits != 10 {
		t.Fatalf("demo tenant = %+v", demo)
	}
	pro, ok := store.GetByKey("af_pro_key_002")
	if !ok {
		t.Fatal("pro tenant missing")
	}
	if pro.Tenant != "acme" || pro.Credits != 25 {
		t.Fatalf("pro tenant = %+v", pro)
	}
	if _, ok := store.GetByKey("nope"); ok {
		t.Fatal("unknown key resolved")
	}

	if err := store.DeductCredit("af_demo_key_001", 3); err != nil {
		t.Fatalf("DeductCredit: %v", err)
	}
	if err := store.RefundCredit("af_demo_key_001", 2); err != nil {
		t.Fatalf("RefundCredit: %v", err)
	}
	if got, _ := store.GetByKey("af_demo_key_001"); got.Credits != 9 {
		t.Fatalf("credits after deduct/refund = %d, want 9", got.Credits)
	}

	reloaded, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got, _ := reloaded.GetByKey("af_demo_key_001"); got.Credits != 9 {
		t.Fatalf("persisted credits = %d, want 9", got.Credits)
	}
	if err := reloaded.DeductCredit("af_demo_key_001", 9); err != nil {
		t.Fatalf("drain credits: %v", err)
	}
	if err := reloaded.DeductCredit("af_demo_key_001", 1); !errors.Is(err, ErrInsufficientCredits) {
		t.Fatalf("overdraft error = %v, want ErrInsufficientCredits", err)
	}
	if err := reloaded.DeductCredit("missing", 1); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("unknown key error = %v, want ErrUnknownKey", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tenants.json")); err != nil {
		t.Fatalf("tenants.json missing: %v", err)
	}
}

func TestConcurrentDeductions(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	const attempts = 20
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		successes int
	)
	wg.Add(attempts)
	for range attempts {
		go func() {
			defer wg.Done()
			if err := store.DeductCredit("af_demo_key_001", 1); err == nil {
				mu.Lock()
				successes++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if successes != 10 {
		t.Fatalf("successful deductions = %d, want 10", successes)
	}
	if got, _ := store.GetByKey("af_demo_key_001"); got.Credits != 0 {
		t.Fatalf("remaining credits = %d, want 0", got.Credits)
	}
}
