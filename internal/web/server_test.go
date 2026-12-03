package web

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/auth"
	"github.com/fzzzn/ax-agent-poc/internal/axclient"
	"github.com/fzzzn/ax-agent-poc/internal/db"
	"github.com/fzzzn/ax-agent-poc/internal/jobs"
	"github.com/fzzzn/ax-agent-poc/internal/storage"
)

type stubRunner struct {
	artifact string
}

func (r *stubRunner) RunTask(ctx context.Context, spec axclient.TaskSpec) error { return nil }
func (r *stubRunner) CheckDone(ctx context.Context, atespace, name string) (bool, int, error) {
	return true, 0, nil
}
func (r *stubRunner) ReadLogs(ctx context.Context, atespace, name string) ([]string, error) {
	return []string{"ok"}, nil
}
func (r *stubRunner) ExportArtifacts(ctx context.Context, atespace, name, destDir string) ([]string, error) {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return nil, err
	}
	if r.artifact == "" {
		return nil, nil
	}
	dst := filepath.Join(destDir, r.artifact)
	if err := os.WriteFile(dst, []byte("hello"), 0o644); err != nil {
		return nil, err
	}
	return []string{r.artifact}, nil
}
func (r *stubRunner) DeleteTask(ctx context.Context, atespace, name string) error { return nil }

func setupTestServer(t *testing.T, artifact string) (*Server, *auth.Service, *jobs.Manager) {
	t.Helper()
	dir := t.TempDir()
	database, err := db.Open("", dir)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(context.Background()); err != nil {
		t.Fatalf("db.Migrate: %v", err)
	}
	store, err := storage.NewLocal(dir)
	if err != nil {
		t.Fatalf("storage.NewLocal: %v", err)
	}
	authSvc := auth.New(database, auth.Config{
		SignupCredits:   10,
		SessionTTL:      time.Hour,
		DefaultAtespace: "default",
	})
	mgr, err := jobs.New(jobs.Config{
		DB:            database,
		Storage:       store,
		MaxConcurrent: 1,
		Timeout:       5 * time.Second,
		PollInterval:  5 * time.Millisecond,
		Workspace:     "omp-9router",
		Gateway:       "nine-router",
		Model:         "test-model",
		Runner:        &stubRunner{artifact: artifact},
		Credits:       authSvc,
	})
	if err != nil {
		t.Fatalf("jobs.New: %v", err)
	}
	t.Cleanup(mgr.Close)

	srv := New(authSvc, nil, mgr, store, database, ServerConfig{
		PublicURL:      "http://example.test",
		StorageBackend: "volume",
	})
	return srv, authSvc, mgr
}

func registerUserCookie(t *testing.T, h http.Handler, email string) *http.Cookie {
	t.Helper()
	body, _ := json.Marshal(map[string]string{
		"email":    email,
		"password": "password123",
		"name":     "Tester",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/auth/register", bytes.NewReader(body))
	req.Host = "example.test"
	req.Header.Set("Origin", "http://example.test")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("register %s = %d (%s)", email, rec.Code, rec.Body.String())
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}
	t.Fatal("missing session cookie")
	return nil
}

func TestAuthAPIKeysCSRFAndJobFlow(t *testing.T) {
	srv, _, mgr := setupTestServer(t, "index.html")
	h := srv.Handler()

	// Unauthenticated /api/me -> 401; /readyz -> 200.
	readyRec := httptest.NewRecorder()
	h.ServeHTTP(readyRec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if readyRec.Code != http.StatusOK {
		t.Fatalf("/readyz = %d, want 200", readyRec.Code)
	}

	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/api/me", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth /api/me = %d, want 401", unauthRec.Code)
	}

	aliceCookie := registerUserCookie(t, h, "alice@example.com")
	bobCookie := registerUserCookie(t, h, "bob@example.com")

	// CSRF rejection on forged Origin with session cookie.
	forgedReq := httptest.NewRequest(http.MethodPost, "/api/keys", strings.NewReader(`{"name":"bad"}`))
	forgedReq.Host = "example.test"
	forgedReq.Header.Set("Origin", "https://evil.attacker")
	forgedReq.AddCookie(aliceCookie)
	forgedRec := httptest.NewRecorder()
	h.ServeHTTP(forgedRec, forgedReq)
	if forgedRec.Code != http.StatusForbidden {
		t.Fatalf("forged origin = %d, want 403", forgedRec.Code)
	}

	// Create API key via session cookie.
	keyReq := httptest.NewRequest(http.MethodPost, "/api/keys", strings.NewReader(`{"name":"ci"}`))
	keyReq.Host = "example.test"
	keyReq.Header.Set("Origin", "http://example.test")
	keyReq.AddCookie(aliceCookie)
	keyRec := httptest.NewRecorder()
	h.ServeHTTP(keyRec, keyReq)
	if keyRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/keys = %d (%s)", keyRec.Code, keyRec.Body.String())
	}
	var keyResp struct {
		Key  string          `json:"key"`
		Info auth.APIKeyInfo `json:"info"`
	}
	_ = json.Unmarshal(keyRec.Body.Bytes(), &keyResp)
	if !strings.HasPrefix(keyResp.Key, "af_live_") {
		t.Fatalf("unexpected raw key %q", keyResp.Key)
	}

	// Authenticate with Bearer API key and submit job.
	jobReq := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(`{"templateId":"landing-page","prompt":"hello"}`))
	jobReq.Header.Set("Authorization", "Bearer "+keyResp.Key)
	jobRec := httptest.NewRecorder()
	h.ServeHTTP(jobRec, jobReq)
	if jobRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/jobs = %d (%s)", jobRec.Code, jobRec.Body.String())
	}
	var created jobs.Job
	_ = json.Unmarshal(jobRec.Body.Bytes(), &created)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, ok := mgr.Get(context.Background(), created.ID)
		if ok && got.Status == jobs.StatusCompleted {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Bob cannot access Alice's job files.
	bobReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+created.ID+"/files/index.html", nil)
	bobReq.AddCookie(bobCookie)
	bobRec := httptest.NewRecorder()
	h.ServeHTTP(bobRec, bobReq)
	if bobRec.Code != http.StatusNotFound {
		t.Fatalf("bob GET alice file = %d, want 404", bobRec.Code)
	}

	// Alice can PUT index.html, preview serves updated content with CSP + no-store, download serves tar.gz.
	putReq := httptest.NewRequest(http.MethodPut, "/api/jobs/"+created.ID+"/files/index.html", strings.NewReader(`{"content":"<h1>edited</h1>"}`))
	putReq.Host = "example.test"
	putReq.Header.Set("Origin", "http://example.test")
	putReq.AddCookie(aliceCookie)
	putRec := httptest.NewRecorder()
	h.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusOK {
		t.Fatalf("PUT file = %d (%s)", putRec.Code, putRec.Body.String())
	}

	prevReq := httptest.NewRequest(http.MethodGet, "/jobs/"+created.ID+"/preview/index.html", nil)
	prevReq.AddCookie(aliceCookie)
	prevRec := httptest.NewRecorder()
	h.ServeHTTP(prevRec, prevReq)
	if prevRec.Code != http.StatusFound {
		t.Fatalf("preview redirect = %d, want 302", prevRec.Code)
	}
	loc := prevRec.Header().Get("Location")
	if !strings.HasPrefix(loc, "/p/") || !strings.HasSuffix(loc, "/"+created.ID+"/index.html") {
		t.Fatalf("unexpected preview redirect location: %q", loc)
	}
	signedReq := httptest.NewRequest(http.MethodGet, loc, nil)
	signedRec := httptest.NewRecorder()
	h.ServeHTTP(signedRec, signedReq)
	if signedRec.Code != http.StatusOK || signedRec.Body.String() != "<h1>edited</h1>" {
		t.Fatalf("signed preview = %d %q", signedRec.Code, signedRec.Body.String())
	}
	if signedRec.Header().Get("Content-Security-Policy") != "sandbox allow-scripts allow-forms" ||
		signedRec.Header().Get("Cache-Control") != "no-store" ||
		signedRec.Header().Get("X-Frame-Options") != "SAMEORIGIN" ||
		signedRec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("unexpected preview headers: %+v", signedRec.Header())
	}

	dlReq := httptest.NewRequest(http.MethodGet, "/jobs/"+created.ID+"/download", nil)
	dlReq.AddCookie(aliceCookie)
	dlRec := httptest.NewRecorder()
	h.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK {
		t.Fatalf("download = %d", dlRec.Code)
	}
	gz, err := gzip.NewReader(dlRec.Body)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil || hdr.Name != "index.html" {
		t.Fatalf("tar header = %v, %v", hdr, err)
	}

	// Revoke key -> Bearer key stops working.
	delReq := httptest.NewRequest(http.MethodDelete, "/api/keys/"+keyResp.Info.ID, nil)
	delReq.Host = "example.test"
	delReq.Header.Set("Origin", "http://example.test")
	delReq.AddCookie(aliceCookie)
	delRec := httptest.NewRecorder()
	h.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE key = %d", delRec.Code)
	}
	revokedReq := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	revokedReq.Header.Set("Authorization", "Bearer "+keyResp.Key)
	revokedRec := httptest.NewRecorder()
	h.ServeHTTP(revokedRec, revokedReq)
	if revokedRec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked key /api/me = %d, want 401", revokedRec.Code)
	}

	// Follow-up job + ledger check.
	followReq := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(`{"parentJobId":"`+created.ID+`","prompt":"v2"}`))
	followReq.Host = "example.test"
	followReq.Header.Set("Origin", "http://example.test")
	followReq.AddCookie(aliceCookie)
	followRec := httptest.NewRecorder()
	h.ServeHTTP(followRec, followReq)
	if followRec.Code != http.StatusCreated {
		t.Fatalf("follow-up = %d (%s)", followRec.Code, followRec.Body.String())
	}

	ledReq := httptest.NewRequest(http.MethodGet, "/api/ledger", nil)
	ledReq.AddCookie(aliceCookie)
	ledRec := httptest.NewRecorder()
	h.ServeHTTP(ledRec, ledReq)
	if ledRec.Code != http.StatusOK || !strings.Contains(ledRec.Body.String(), "signup_bonus") {
		t.Fatalf("ledger = %d %s", ledRec.Code, ledRec.Body.String())
	}

	// Logout invalidates session.
	outReq := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
	outReq.Host = "example.test"
	outReq.Header.Set("Origin", "http://example.test")
	outReq.AddCookie(aliceCookie)
	outRec := httptest.NewRecorder()
	h.ServeHTTP(outRec, outReq)
	if outRec.Code != http.StatusOK {
		t.Fatalf("logout = %d", outRec.Code)
	}
	afterOutReq := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	afterOutReq.AddCookie(aliceCookie)
	afterOutRec := httptest.NewRecorder()
	h.ServeHTTP(afterOutRec, afterOutReq)
	if afterOutRec.Code != http.StatusUnauthorized {
		t.Fatalf("after logout /api/me = %d, want 401", afterOutRec.Code)
	}
}

func TestDownloadEmptyArtifactsReturns404(t *testing.T) {
	srv, _, mgr := setupTestServer(t, "")
	h := srv.Handler()
	cookie := registerUserCookie(t, h, "empty@example.com")

	jobReq := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(`{"templateId":"landing-page","prompt":"hello"}`))
	jobReq.Host = "example.test"
	jobReq.Header.Set("Origin", "http://example.test")
	jobReq.AddCookie(cookie)
	jobRec := httptest.NewRecorder()
	h.ServeHTTP(jobRec, jobReq)
	var created jobs.Job
	_ = json.Unmarshal(jobRec.Body.Bytes(), &created)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, ok := mgr.Get(context.Background(), created.ID)
		if ok && got.Status == jobs.StatusCompleted {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	dlReq := httptest.NewRequest(http.MethodGet, "/jobs/"+created.ID+"/download", nil)
	dlReq.AddCookie(cookie)
	dlRec := httptest.NewRecorder()
	h.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusNotFound {
		t.Fatalf("empty download = %d, want 404 (%s)", dlRec.Code, dlRec.Body.String())
	}
	var body map[string]string
	_ = json.Unmarshal(dlRec.Body.Bytes(), &body)
	if !strings.Contains(body["error"], "no exported files") {
		t.Fatalf("unexpected error body: %v", body)
	}
	_ = io.Discard
}

func TestAdminEndpointsAndGuards(t *testing.T) {
	srv, _, _ := setupTestServer(t, "index.html")
	h := srv.Handler()

	// First user becomes admin; second user is normal user.
	adminCookie := registerUserCookie(t, h, "admin@example.com")
	userCookie := registerUserCookie(t, h, "user@example.com")

	// Normal user gets 403 on admin endpoints.
	for _, path := range []string{"/api/admin/stats", "/api/admin/users"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.AddCookie(userCookie)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("non-admin GET %s = %d, want 403", path, rec.Code)
		}
	}

	// Admin can read stats and users.
	statsReq := httptest.NewRequest(http.MethodGet, "/api/admin/stats", nil)
	statsReq.AddCookie(adminCookie)
	statsRec := httptest.NewRecorder()
	h.ServeHTTP(statsRec, statsReq)
	if statsRec.Code != http.StatusOK || !strings.Contains(statsRec.Body.String(), `"totalUsers":2`) {
		t.Fatalf("GET /api/admin/stats = %d %s", statsRec.Code, statsRec.Body.String())
	}

	usersReq := httptest.NewRequest(http.MethodGet, "/api/admin/users", nil)
	usersReq.AddCookie(adminCookie)
	usersRec := httptest.NewRecorder()
	h.ServeHTTP(usersRec, usersReq)
	if usersRec.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/users = %d", usersRec.Code)
	}
	var users []auth.AdminUser
	_ = json.Unmarshal(usersRec.Body.Bytes(), &users)
	var adminID, bobID string
	for _, u := range users {
		if u.Email == "admin@example.com" {
			adminID = u.ID
		} else if u.Email == "user@example.com" {
			bobID = u.ID
		}
	}
	if adminID == "" || bobID == "" {
		t.Fatalf("missing users in %+v", users)
	}

	// Sole admin cannot demote self.
	demoteReq := httptest.NewRequest(http.MethodPatch, "/api/admin/users/"+adminID, strings.NewReader(`{"role":"user"}`))
	demoteReq.Host = "example.test"
	demoteReq.Header.Set("Origin", "http://example.test")
	demoteReq.AddCookie(adminCookie)
	demoteRec := httptest.NewRecorder()
	h.ServeHTTP(demoteRec, demoteReq)
	if demoteRec.Code != http.StatusBadRequest {
		t.Fatalf("sole admin self-demote = %d, want 400", demoteRec.Code)
	}

	// Admin adjusts Bob's credits (+25) and promotes Bob.
	adjReq := httptest.NewRequest(http.MethodPost, "/api/admin/users/"+bobID+"/credits", strings.NewReader(`{"delta":25,"reason":"bonus"}`))
	adjReq.Host = "example.test"
	adjReq.Header.Set("Origin", "http://example.test")
	adjReq.AddCookie(adminCookie)
	adjRec := httptest.NewRecorder()
	h.ServeHTTP(adjRec, adjReq)
	if adjRec.Code != http.StatusOK || !strings.Contains(adjRec.Body.String(), `"credits":35`) {
		t.Fatalf("adjust credits = %d %s", adjRec.Code, adjRec.Body.String())
	}

	promReq := httptest.NewRequest(http.MethodPatch, "/api/admin/users/"+bobID, strings.NewReader(`{"role":"admin","atespace":"vip"}`))
	promReq.Host = "example.test"
	promReq.Header.Set("Origin", "http://example.test")
	promReq.AddCookie(adminCookie)
	promRec := httptest.NewRecorder()
	h.ServeHTTP(promRec, promReq)
	if promRec.Code != http.StatusOK || !strings.Contains(promRec.Body.String(), `"atespace":"vip"`) {
		t.Fatalf("promote = %d %s", promRec.Code, promRec.Body.String())
	}

	// Admin can read global jobs & global ledger.
	jobsReq := httptest.NewRequest(http.MethodGet, "/api/admin/jobs", nil)
	jobsReq.AddCookie(adminCookie)
	jobsRec := httptest.NewRecorder()
	h.ServeHTTP(jobsRec, jobsReq)
	if jobsRec.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/jobs = %d", jobsRec.Code)
	}

	ledReq := httptest.NewRequest(http.MethodGet, "/api/admin/ledger", nil)
	ledReq.AddCookie(adminCookie)
	ledRec := httptest.NewRecorder()
	h.ServeHTTP(ledRec, ledReq)
	if ledRec.Code != http.StatusOK || !strings.Contains(ledRec.Body.String(), "bonus") {
		t.Fatalf("GET /api/admin/ledger = %d %s", ledRec.Code, ledRec.Body.String())
	}
}

func TestSignedPreviewMultiFileAndSecurity(t *testing.T) {
	srv, _, mgr := setupTestServer(t, "index.html")
	h := srv.Handler()

	aliceCookie := registerUserCookie(t, h, "alice@example.com")
	bobCookie := registerUserCookie(t, h, "bob@example.com")

	jobReq := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(`{"templateId":"landing-page","prompt":"multi-file"}`))
	jobReq.Host = "example.test"
	jobReq.Header.Set("Origin", "http://example.test")
	jobReq.AddCookie(aliceCookie)
	jobRec := httptest.NewRecorder()
	h.ServeHTTP(jobRec, jobReq)
	if jobRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/jobs = %d (%s)", jobRec.Code, jobRec.Body.String())
	}
	var created jobs.Job
	_ = json.Unmarshal(jobRec.Body.Bytes(), &created)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, ok := mgr.Get(context.Background(), created.ID)
		if ok && got.Status == jobs.StatusCompleted {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if err := srv.storage.WriteFile(context.Background(), created.ID, "assets/site.css", []byte("body{color:#111}")); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	// Alice gets signed redirect from /jobs/{id}/preview/index.html.
	prevReq := httptest.NewRequest(http.MethodGet, "/jobs/"+created.ID+"/preview/index.html", nil)
	prevReq.AddCookie(aliceCookie)
	prevRec := httptest.NewRecorder()
	h.ServeHTTP(prevRec, prevReq)
	if prevRec.Code != http.StatusFound {
		t.Fatalf("preview redirect = %d, want 302", prevRec.Code)
	}
	loc := prevRec.Header().Get("Location")
	prefix := strings.TrimSuffix(loc, "index.html")

	// Subresource under /p/{token}/{id}/assets/site.css succeeds without any cookie.
	cssReq := httptest.NewRequest(http.MethodGet, prefix+"assets/site.css", nil)
	cssRec := httptest.NewRecorder()
	h.ServeHTTP(cssRec, cssReq)
	if cssRec.Code != http.StatusOK || cssRec.Body.String() != "body{color:#111}" {
		t.Fatalf("signed css = %d %q", cssRec.Code, cssRec.Body.String())
	}
	if !strings.Contains(cssRec.Header().Get("Content-Type"), "text/css") {
		t.Fatalf("css Content-Type = %q, want text/css", cssRec.Header().Get("Content-Type"))
	}

	// Bob cannot mint a preview token for Alice's job.
	bobReq := httptest.NewRequest(http.MethodGet, "/jobs/"+created.ID+"/preview/index.html", nil)
	bobReq.AddCookie(bobCookie)
	bobRec := httptest.NewRecorder()
	h.ServeHTTP(bobRec, bobReq)
	if bobRec.Code != http.StatusNotFound {
		t.Fatalf("bob preview = %d, want 404", bobRec.Code)
	}

	// Tampered token -> 401.
	badReq := httptest.NewRequest(http.MethodGet, "/p/bad.token/"+created.ID+"/index.html", nil)
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered token = %d, want 401", badRec.Code)
	}

	// Token scoped to Alice's job cannot be reused for another job ID -> 401.
	tok := strings.Split(strings.TrimPrefix(loc, "/p/"), "/")[0]
	crossReq := httptest.NewRequest(http.MethodGet, "/p/"+tok+"/af-other/index.html", nil)
	crossRec := httptest.NewRecorder()
	h.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusUnauthorized {
		t.Fatalf("cross-job token = %d, want 401", crossRec.Code)
	}

	// Expired token -> 401.
	expiredTok := srv.signPreviewToken(created.ID, time.Now().Add(-time.Minute))
	expReq := httptest.NewRequest(http.MethodGet, "/p/"+expiredTok+"/"+created.ID+"/index.html", nil)
	expRec := httptest.NewRecorder()
	h.ServeHTTP(expRec, expReq)
	if expRec.Code != http.StatusUnauthorized {
		t.Fatalf("expired token = %d, want 401", expRec.Code)
	}
}

func TestCrossOriginPreviewIsolation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	database, err := db.Open("", dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := storage.NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	authSvc := auth.New(database, auth.Config{SignupCredits: 10, SessionTTL: time.Hour})
	mgr, err := jobs.New(jobs.Config{
		DB: database, Storage: store, MaxConcurrent: 1, Timeout: 5 * time.Second,
		PollInterval: 5 * time.Millisecond, Runner: &stubRunner{artifact: "index.html"}, Credits: authSvc,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mgr.Close)

	srv := New(authSvc, nil, mgr, store, database, ServerConfig{
		PublicURL:      "https://app.example.test",
		PreviewOrigin:  "https://preview.example.test",
		StorageBackend: "volume",
	})
	h := srv.Handler()
	cookie := registerUserCookie(t, h, "alice@example.com")

	if err := store.WriteFile(ctx, "job-x", "index.html", []byte("<h1>isolated</h1>")); err != nil {
		t.Fatal(err)
	}
	// Create job row owned by alice.
	jobReq := httptest.NewRequest(http.MethodPost, "/api/jobs", strings.NewReader(`{"templateId":"landing-page","prompt":"hi"}`))
	jobReq.Host = "app.example.test"
	jobReq.Header.Set("Origin", "https://app.example.test")
	jobReq.AddCookie(cookie)
	jobRec := httptest.NewRecorder()
	h.ServeHTTP(jobRec, jobReq)
	var created jobs.Job
	_ = json.Unmarshal(jobRec.Body.Bytes(), &created)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if g, ok := mgr.Get(ctx, created.ID); ok && g.Status == jobs.StatusCompleted {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// /api/me exposes previewOrigin.
	meReq := httptest.NewRequest(http.MethodGet, "/api/me", nil)
	meReq.AddCookie(cookie)
	meRec := httptest.NewRecorder()
	h.ServeHTTP(meRec, meReq)
	if !strings.Contains(meRec.Body.String(), `"previewOrigin":"https://preview.example.test"`) {
		t.Fatalf("/api/me missing previewOrigin: %s", meRec.Body.String())
	}

	// /jobs/{id}/preview/index.html redirects to cross-origin PREVIEW_ORIGIN.
	prevReq := httptest.NewRequest(http.MethodGet, "/jobs/"+created.ID+"/preview/index.html", nil)
	prevReq.Host = "app.example.test"
	prevReq.AddCookie(cookie)
	prevRec := httptest.NewRecorder()
	h.ServeHTTP(prevRec, prevReq)
	if prevRec.Code != http.StatusFound {
		t.Fatalf("redirect = %d, want 302", prevRec.Code)
	}
	loc := prevRec.Header().Get("Location")
	if !strings.HasPrefix(loc, "https://preview.example.test/p/") {
		t.Fatalf("Location = %q, want prefix https://preview.example.test/p/", loc)
	}

	// Signed preview on preview host sets allow-same-origin + frame-ancestors and omits X-Frame-Options.
	signedPath := strings.TrimPrefix(loc, "https://preview.example.test")
	sReq := httptest.NewRequest(http.MethodGet, signedPath, nil)
	sReq.Host = "preview.example.test"
	sRec := httptest.NewRecorder()
	h.ServeHTTP(sRec, sReq)
	if sRec.Code != http.StatusOK {
		t.Fatalf("signed cross-origin preview = %d (%s)", sRec.Code, sRec.Body.String())
	}
	csp := sRec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "allow-same-origin") || !strings.Contains(csp, "frame-ancestors https://app.example.test") {
		t.Fatalf("unexpected CSP = %q", csp)
	}
	if xfo := sRec.Header().Get("X-Frame-Options"); xfo != "" {
		t.Fatalf("expected empty X-Frame-Options on cross-origin preview, got %q", xfo)
	}

	// Preview host must block /api/me and / with 404.
	for _, blocked := range []string{"/", "/api/me"} {
		bReq := httptest.NewRequest(http.MethodGet, blocked, nil)
		bReq.Host = "preview.example.test"
		bRec := httptest.NewRecorder()
		h.ServeHTTP(bRec, bReq)
		if bRec.Code != http.StatusNotFound {
			t.Fatalf("preview host %s = %d, want 404", blocked, bRec.Code)
		}
	}
}
