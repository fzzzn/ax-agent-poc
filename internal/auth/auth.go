// Package auth provides SQL-backed user accounts, bcrypt password auth,
// HttpOnly session tokens, hashed API keys, and an ACID credit ledger.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/mail"
	"strings"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/db"
	"golang.org/x/crypto/bcrypt"
)

var (
	ErrEmailTaken          = errors.New("auth: email already registered")
	ErrInvalidCredentials  = errors.New("auth: invalid email or password")
	ErrInvalidEmail        = errors.New("auth: invalid email address")
	ErrWeakPassword        = errors.New("auth: password must be at least 8 characters")
	ErrUnauthorized        = errors.New("auth: unauthorized")
	ErrInsufficientCredits = errors.New("auth: insufficient credits")
	ErrKeyNotFound         = errors.New("auth: api key not found")
	ErrUserNotFound        = errors.New("auth: user not found")
	ErrLastAdmin           = errors.New("auth: cannot demote the last admin")
	ErrInvalidRole         = errors.New("auth: role must be user or admin")
	ErrInvalidAtespace     = errors.New("auth: invalid atespace name")
)

// Config controls signup grants, session lifetime, and default AX atespace.
type Config struct {
	SignupCredits   int
	SessionTTL      time.Duration
	DefaultAtespace string
	AdminEmails     []string
}

// User is an authenticated account.
type User struct {
	ID          string    `json:"id"`
	Email       string    `json:"email"`
	Name        string    `json:"name"`
	Atespace    string    `json:"atespace"`
	Credits     int       `json:"credits"`
	Role        string    `json:"role"`
	HasPassword bool      `json:"hasPassword"`
	HasGitHub   bool      `json:"hasGitHub"`
	CreatedAt   time.Time `json:"createdAt"`
}

// APIKeyInfo describes a user-managed API key (never includes the secret).
type APIKeyInfo struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Prefix     string     `json:"prefix"`
	LastUsedAt *time.Time `json:"lastUsedAt,omitempty"`
	RevokedAt  *time.Time `json:"revokedAt,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
}

// LedgerEntry records a single credit change for a user.
type LedgerEntry struct {
	ID           string    `json:"id"`
	JobID        string    `json:"jobId,omitempty"`
	Delta        int       `json:"delta"`
	BalanceAfter int       `json:"balanceAfter"`
	Reason       string    `json:"reason"`
	CreatedAt    time.Time `json:"createdAt"`
}

// Service manages accounts, sessions, API keys, and credits.
type Service struct {
	db          *db.DB
	cfg         Config
	adminEmails map[string]bool
}

// dummyBcryptHash prevents timing differences when logging in with an unknown email.
var dummyBcryptHash = []byte("$2a$12$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy")

// New creates a SQL-backed auth Service.
func New(database *db.DB, cfg Config) *Service {
	if cfg.SignupCredits < 0 {
		cfg.SignupCredits = 0
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = 7 * 24 * time.Hour
	}
	if cfg.DefaultAtespace == "" {
		cfg.DefaultAtespace = "default"
	}
	admins := make(map[string]bool, len(cfg.AdminEmails))
	for _, raw := range cfg.AdminEmails {
		if e := strings.TrimSpace(strings.ToLower(raw)); e != "" {
			admins[e] = true
		}
	}
	return &Service{db: database, cfg: cfg, adminEmails: admins}
}

func normalizeEmail(raw string) (string, error) {
	trimmed := strings.TrimSpace(strings.ToLower(raw))
	if trimmed == "" || len(trimmed) > 254 {
		return "", ErrInvalidEmail
	}
	addr, err := mail.ParseAddress(trimmed)
	if err != nil || strings.ToLower(addr.Address) != trimmed || !strings.Contains(trimmed, "@") {
		return "", ErrInvalidEmail
	}
	return trimmed, nil
}

// Register creates a new email/password account and grants signup credits.
func (s *Service) Register(ctx context.Context, email, password, name string) (User, error) {
	normEmail, err := normalizeEmail(email)
	if err != nil {
		return User{}, err
	}
	if len(password) < 8 || len(password) > 128 {
		return User{}, ErrWeakPassword
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), 12)
	if err != nil {
		return User{}, fmt.Errorf("auth: hash password: %w", err)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = strings.SplitN(normEmail, "@", 2)[0]
	}

	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)
	userID := "usr_" + randomHex(8)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, fmt.Errorf("auth: begin register tx: %w", err)
	}
	var exists int
	if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT COUNT(1) FROM users WHERE email = ?`), normEmail).Scan(&exists); err != nil {
		_ = tx.Rollback()
		return User{}, fmt.Errorf("auth: check email: %w", err)
	}
	if exists > 0 {
		_ = tx.Rollback()
		return User{}, ErrEmailTaken
	}

	role := s.roleForNewUser(ctx, tx, normEmail)
	if _, err := tx.ExecContext(
		ctx,
		s.db.Rebind(`INSERT INTO users (id, email, name, password_hash, atespace, credits, role, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		userID, normEmail, name, string(hash), s.cfg.DefaultAtespace, s.cfg.SignupCredits, role, nowStr, nowStr,
	); err != nil {
		_ = tx.Rollback()
		if isUniqueErr(err) {
			return User{}, ErrEmailTaken
		}
		return User{}, fmt.Errorf("auth: insert user: %w", err)
	}

	if s.cfg.SignupCredits > 0 {
		if _, err := tx.ExecContext(
			ctx,
			s.db.Rebind(`INSERT INTO credit_ledger (id, user_id, job_id, delta, balance_after, reason, created_at) VALUES (?, ?, NULL, ?, ?, 'signup_bonus', ?)`),
			"led_"+randomHex(8), userID, s.cfg.SignupCredits, s.cfg.SignupCredits, nowStr,
		); err != nil {
			_ = tx.Rollback()
			return User{}, fmt.Errorf("auth: insert signup ledger: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return User{}, fmt.Errorf("auth: commit register: %w", err)
	}

	return User{
		ID:          userID,
		Email:       normEmail,
		Name:        name,
		Atespace:    s.cfg.DefaultAtespace,
		Credits:     s.cfg.SignupCredits,
		Role:        role,
		HasPassword: true,
		CreatedAt:   now,
	}, nil
}

// AuthenticatePassword verifies email and password.
func (s *Service) AuthenticatePassword(ctx context.Context, email, password string) (User, error) {
	normEmail, err := normalizeEmail(email)
	if err != nil {
		_ = bcrypt.CompareHashAndPassword(dummyBcryptHash, []byte(password))
		return User{}, ErrInvalidCredentials
	}
	u, pwHash, err := s.scanUserRow(
		s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT id, email, name, password_hash, github_id, atespace, credits, role, created_at FROM users WHERE email = ?`), normEmail),
	)
	if errors.Is(err, sql.ErrNoRows) || pwHash == "" {
		_ = bcrypt.CompareHashAndPassword(dummyBcryptHash, []byte(password))
		return User{}, ErrInvalidCredentials
	}
	if err != nil {
		return User{}, err
	}
	if err := bcrypt.CompareHashAndPassword([]byte(pwHash), []byte(password)); err != nil {
		return User{}, ErrInvalidCredentials
	}
	return u, nil
}

// UpsertGitHubUser signs in or registers a user via GitHub OAuth.
func (s *Service) UpsertGitHubUser(ctx context.Context, githubID, email, name string) (User, error) {
	githubID = strings.TrimSpace(githubID)
	if githubID == "" {
		return User{}, errors.New("auth: empty github id")
	}
	normEmail, err := normalizeEmail(email)
	if err != nil {
		return User{}, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = strings.SplitN(normEmail, "@", 2)[0]
	}

	// 1. Existing user linked to github_id
	u, _, err := s.scanUserRow(
		s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT id, email, name, password_hash, github_id, atespace, credits, role, created_at FROM users WHERE github_id = ?`), githubID),
	)
	if err == nil {
		return u, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return User{}, err
	}

	// 2. Existing user with matching email -> link github_id
	u, _, err = s.scanUserRow(
		s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT id, email, name, password_hash, github_id, atespace, credits, role, created_at FROM users WHERE email = ?`), normEmail),
	)
	if err == nil {
		nowStr := time.Now().UTC().Format(time.RFC3339Nano)
		if _, err := s.db.ExecContext(ctx, s.db.Rebind(`UPDATE users SET github_id = ?, updated_at = ? WHERE id = ?`), githubID, nowStr, u.ID); err != nil {
			return User{}, fmt.Errorf("auth: link github id: %w", err)
		}
		u.HasGitHub = true
		return u, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return User{}, err
	}

	// 3. Create new user with signup credits
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339Nano)
	userID := "usr_" + randomHex(8)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, err
	}
	role := s.roleForNewUser(ctx, tx, normEmail)
	if _, err := tx.ExecContext(
		ctx,
		s.db.Rebind(`INSERT INTO users (id, email, name, password_hash, github_id, atespace, credits, role, created_at, updated_at) VALUES (?, ?, ?, '', ?, ?, ?, ?, ?, ?)`),
		userID, normEmail, name, githubID, s.cfg.DefaultAtespace, s.cfg.SignupCredits, role, nowStr, nowStr,
	); err != nil {
		_ = tx.Rollback()
		return User{}, fmt.Errorf("auth: insert github user: %w", err)
	}
	if s.cfg.SignupCredits > 0 {
		if _, err := tx.ExecContext(
			ctx,
			s.db.Rebind(`INSERT INTO credit_ledger (id, user_id, job_id, delta, balance_after, reason, created_at) VALUES (?, ?, NULL, ?, ?, 'signup_bonus', ?)`),
			"led_"+randomHex(8), userID, s.cfg.SignupCredits, s.cfg.SignupCredits, nowStr,
		); err != nil {
			_ = tx.Rollback()
			return User{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return User{}, err
	}

	return User{
		ID:        userID,
		Email:     normEmail,
		Name:      name,
		Atespace:  s.cfg.DefaultAtespace,
		Credits:   s.cfg.SignupCredits,
		Role:      role,
		HasGitHub: true,
		CreatedAt: now,
	}, nil
}

// CreateSession issues a new opaque session token and stores its SHA-256 hash.
func (s *Service) CreateSession(ctx context.Context, userID, userAgent, ip string) (string, time.Time, error) {
	rawToken := randomToken(32)
	hash := sha256Hex(rawToken)
	now := time.Now().UTC()
	exp := now.Add(s.cfg.SessionTTL)
	if len(userAgent) > 256 {
		userAgent = userAgent[:256]
	}

	if _, err := s.db.ExecContext(
		ctx,
		s.db.Rebind(`INSERT INTO sessions (id, user_id, token_hash, expires_at, user_agent, ip, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`),
		"ses_"+randomHex(8), userID, hash, exp.Format(time.RFC3339Nano), userAgent, ip, now.Format(time.RFC3339Nano),
	); err != nil {
		return "", time.Time{}, fmt.Errorf("auth: create session: %w", err)
	}
	return rawToken, exp, nil
}

// ValidateSession verifies a raw session cookie token and returns its User.
func (s *Service) ValidateSession(ctx context.Context, rawToken string) (User, error) {
	if rawToken == "" {
		return User{}, ErrUnauthorized
	}
	hash := sha256Hex(rawToken)
	var expStr string
	var pwHash string
	var githubID sql.NullString
	var createdStr string
	var u User
	err := s.db.QueryRowContext(
		ctx,
		s.db.Rebind(`SELECT u.id, u.email, u.name, u.password_hash, u.github_id, u.atespace, u.credits, u.role, u.created_at, s.expires_at
			FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.token_hash = ?`),
		hash,
	).Scan(&u.ID, &u.Email, &u.Name, &pwHash, &githubID, &u.Atespace, &u.Credits, &u.Role, &createdStr, &expStr)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrUnauthorized
	}
	if err != nil {
		return User{}, err
	}
	exp, err := time.Parse(time.RFC3339Nano, expStr)
	if err != nil || time.Now().UTC().After(exp) {
		_ = s.DeleteSession(ctx, rawToken)
		return User{}, ErrUnauthorized
	}
	u.HasPassword = pwHash != ""
	u.HasGitHub = githubID.Valid && githubID.String != ""
	u.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	return u, nil
}

// DeleteSession revokes a single session token.
func (s *Service) DeleteSession(ctx context.Context, rawToken string) error {
	if rawToken == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, s.db.Rebind(`DELETE FROM sessions WHERE token_hash = ?`), sha256Hex(rawToken))
	return err
}

// CleanupExpiredSessions deletes expired sessions from the database.
func (s *Service) CleanupExpiredSessions(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, s.db.Rebind(`DELETE FROM sessions WHERE expires_at <= ?`), time.Now().UTC().Format(time.RFC3339Nano))
	return err
}

// CreateAPIKey mints a new af_live_... API key for userID and stores its SHA-256 hash.
func (s *Service) CreateAPIKey(ctx context.Context, userID, name string) (string, APIKeyInfo, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Default key"
	}
	if len(name) > 80 {
		name = name[:80]
	}
	rawKey := "af_live_" + randomHex(16)
	prefix := rawKey[:16]
	hash := sha256Hex(rawKey)
	now := time.Now().UTC()
	id := "key_" + randomHex(8)

	if _, err := s.db.ExecContext(
		ctx,
		s.db.Rebind(`INSERT INTO api_keys (id, user_id, name, key_prefix, key_hash, created_at) VALUES (?, ?, ?, ?, ?, ?)`),
		id, userID, name, prefix, hash, now.Format(time.RFC3339Nano),
	); err != nil {
		return "", APIKeyInfo{}, fmt.Errorf("auth: create api key: %w", err)
	}
	return rawKey, APIKeyInfo{
		ID:        id,
		Name:      name,
		Prefix:    prefix,
		CreatedAt: now,
	}, nil
}

// ValidateAPIKey authenticates a raw API key and updates its last_used_at timestamp.
func (s *Service) ValidateAPIKey(ctx context.Context, rawKey string) (User, error) {
	if !strings.HasPrefix(rawKey, "af_") {
		return User{}, ErrUnauthorized
	}
	hash := sha256Hex(rawKey)
	var keyID string
	var pwHash string
	var githubID sql.NullString
	var createdStr string
	var u User
	err := s.db.QueryRowContext(
		ctx,
		s.db.Rebind(`SELECT k.id, u.id, u.email, u.name, u.password_hash, u.github_id, u.atespace, u.credits, u.role, u.created_at
			FROM api_keys k JOIN users u ON u.id = k.user_id
			WHERE k.key_hash = ? AND k.revoked_at IS NULL`),
		hash,
	).Scan(&keyID, &u.ID, &u.Email, &u.Name, &pwHash, &githubID, &u.Atespace, &u.Credits, &u.Role, &createdStr)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrUnauthorized
	}
	if err != nil {
		return User{}, err
	}
	u.HasPassword = pwHash != ""
	u.HasGitHub = githubID.Valid && githubID.String != ""
	u.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)

	_, _ = s.db.ExecContext(ctx, s.db.Rebind(`UPDATE api_keys SET last_used_at = ? WHERE id = ?`), time.Now().UTC().Format(time.RFC3339Nano), keyID)
	return u, nil
}

// ListAPIKeys lists all API keys owned by userID.
func (s *Service) ListAPIKeys(ctx context.Context, userID string) ([]APIKeyInfo, error) {
	rows, err := s.db.QueryContext(
		ctx,
		s.db.Rebind(`SELECT id, name, key_prefix, last_used_at, revoked_at, created_at FROM api_keys WHERE user_id = ? ORDER BY created_at DESC`),
		userID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []APIKeyInfo
	for rows.Next() {
		var k APIKeyInfo
		var lastUsed, revoked sql.NullString
		var createdStr string
		if err := rows.Scan(&k.ID, &k.Name, &k.Prefix, &lastUsed, &revoked, &createdStr); err != nil {
			return nil, err
		}
		if lastUsed.Valid && lastUsed.String != "" {
			if t, err := time.Parse(time.RFC3339Nano, lastUsed.String); err == nil {
				k.LastUsedAt = &t
			}
		}
		if revoked.Valid && revoked.String != "" {
			if t, err := time.Parse(time.RFC3339Nano, revoked.String); err == nil {
				k.RevokedAt = &t
			}
		}
		k.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
		out = append(out, k)
	}
	return out, rows.Err()
}

// RevokeAPIKey marks an API key revoked for userID.
func (s *Service) RevokeAPIKey(ctx context.Context, userID, keyID string) error {
	res, err := s.db.ExecContext(
		ctx,
		s.db.Rebind(`UPDATE api_keys SET revoked_at = ? WHERE id = ? AND user_id = ? AND revoked_at IS NULL`),
		time.Now().UTC().Format(time.RFC3339Nano), keyID, userID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrKeyNotFound
	}
	return nil
}

// GetUserByID fetches a user record.
func (s *Service) GetUserByID(ctx context.Context, userID string) (User, error) {
	u, _, err := s.scanUserRow(
		s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT id, email, name, password_hash, github_id, atespace, credits, role, created_at FROM users WHERE id = ?`), userID),
	)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrUnauthorized
	}
	return u, err
}

// DeductCredit atomically subtracts amount from userID and writes a credit_ledger entry.
func (s *Service) DeductCredit(ctx context.Context, userID, jobID string, amount int, reason string) error {
	if amount <= 0 {
		return errors.New("auth: positive deduction required")
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(
		ctx,
		s.db.Rebind(`UPDATE users SET credits = credits - ?, updated_at = ? WHERE id = ? AND credits >= ?`),
		amount, nowStr, userID, amount,
	)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		_ = tx.Rollback()
		return ErrInsufficientCredits
	}
	var balance int
	if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT credits FROM users WHERE id = ?`), userID).Scan(&balance); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		s.db.Rebind(`INSERT INTO credit_ledger (id, user_id, job_id, delta, balance_after, reason, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`),
		"led_"+randomHex(8), userID, nullIfEmpty(jobID), -amount, balance, reason, nowStr,
	); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// RefundCredit atomically adds amount back to userID and writes a credit_ledger entry.
func (s *Service) RefundCredit(ctx context.Context, userID, jobID string, amount int, reason string) error {
	if amount <= 0 {
		return errors.New("auth: positive refund required")
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(
		ctx,
		s.db.Rebind(`UPDATE users SET credits = credits + ?, updated_at = ? WHERE id = ?`),
		amount, nowStr, userID,
	)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		_ = tx.Rollback()
		return ErrUnauthorized
	}
	var balance int
	if err := tx.QueryRowContext(ctx, s.db.Rebind(`SELECT credits FROM users WHERE id = ?`), userID).Scan(&balance); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(
		ctx,
		s.db.Rebind(`INSERT INTO credit_ledger (id, user_id, job_id, delta, balance_after, reason, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`),
		"led_"+randomHex(8), userID, nullIfEmpty(jobID), amount, balance, reason, nowStr,
	); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ListLedger returns the most recent credit ledger entries for userID.
func (s *Service) ListLedger(ctx context.Context, userID string, limit int) ([]LedgerEntry, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(
		ctx,
		s.db.Rebind(`SELECT id, job_id, delta, balance_after, reason, created_at FROM credit_ledger WHERE user_id = ? ORDER BY created_at DESC LIMIT ?`),
		userID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []LedgerEntry
	for rows.Next() {
		var e LedgerEntry
		var jobID sql.NullString
		var createdStr string
		if err := rows.Scan(&e.ID, &jobID, &e.Delta, &e.BalanceAfter, &e.Reason, &createdStr); err != nil {
			return nil, err
		}
		if jobID.Valid {
			e.JobID = jobID.String
		}
		e.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
		out = append(out, e)
	}
	return out, rows.Err()
}

// AdminUser is a user record enriched with job count for the admin dashboard.
type AdminUser struct {
	User
	JobCount int `json:"jobCount"`
}

// AdminLedgerEntry is a credit ledger entry enriched with user identity.
type AdminLedgerEntry struct {
	LedgerEntry
	UserID    string `json:"userId"`
	UserEmail string `json:"userEmail"`
}

// AdminStats summarizes system-wide user, credit, session, and API key counts.
type AdminStats struct {
	TotalUsers     int `json:"totalUsers"`
	AdminUsers     int `json:"adminUsers"`
	TotalCredits   int `json:"totalCredits"`
	ActiveSessions int `json:"activeSessions"`
	ActiveAPIKeys  int `json:"activeApiKeys"`
}

func (s *Service) roleForNewUser(ctx context.Context, tx *sql.Tx, normEmail string) string {
	if len(s.adminEmails) > 0 {
		if s.adminEmails[normEmail] {
			return "admin"
		}
		return "user"
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM users`).Scan(&count); err == nil && count == 0 {
		return "admin"
	}
	return "user"
}

// EnsureAdmins promotes configured ADMIN_EMAILS or, when unset, promotes the
// earliest user if no admin exists yet.
func (s *Service) EnsureAdmins(ctx context.Context) error {
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if len(s.adminEmails) > 0 {
		for email := range s.adminEmails {
			if _, err := s.db.ExecContext(ctx, s.db.Rebind(`UPDATE users SET role = 'admin', updated_at = ? WHERE email = ? AND role != 'admin'`), nowStr, email); err != nil {
				return err
			}
		}
		return nil
	}
	var admins int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM users WHERE role = 'admin'`).Scan(&admins); err != nil {
		return err
	}
	if admins > 0 {
		return nil
	}
	var firstID string
	err := s.db.QueryRowContext(ctx, `SELECT id FROM users ORDER BY created_at ASC LIMIT 1`).Scan(&firstID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, s.db.Rebind(`UPDATE users SET role = 'admin', updated_at = ? WHERE id = ?`), nowStr, firstID)
	return err
}

// ListUsers returns all users with job counts for the admin dashboard.
func (s *Service) ListUsers(ctx context.Context, limit int) ([]AdminUser, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.db.QueryContext(
		ctx,
		s.db.Rebind(`SELECT u.id, u.email, u.name, u.password_hash, u.github_id, u.atespace, u.credits, u.role, u.created_at, COUNT(j.id)
			FROM users u LEFT JOIN jobs j ON j.user_id = u.id
			GROUP BY u.id, u.email, u.name, u.password_hash, u.github_id, u.atespace, u.credits, u.role, u.created_at
			ORDER BY u.created_at DESC LIMIT ?`),
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AdminUser
	for rows.Next() {
		var au AdminUser
		var pwHash string
		var githubID sql.NullString
		var createdStr string
		if err := rows.Scan(&au.ID, &au.Email, &au.Name, &pwHash, &githubID, &au.Atespace, &au.Credits, &au.Role, &createdStr, &au.JobCount); err != nil {
			return nil, err
		}
		au.HasPassword = pwHash != ""
		au.HasGitHub = githubID.Valid && githubID.String != ""
		au.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
		out = append(out, au)
	}
	return out, rows.Err()
}

// AdjustCredits atomically adds or subtracts credits for userID and logs it.
func (s *Service) AdjustCredits(ctx context.Context, userID string, delta int, reason string) (User, error) {
	if delta == 0 {
		return User{}, errors.New("auth: delta must be non-zero")
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "admin_adjustment"
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, err
	}
	if delta < 0 {
		res, err := tx.ExecContext(
			ctx,
			s.db.Rebind(`UPDATE users SET credits = credits + ?, updated_at = ? WHERE id = ? AND credits >= ?`),
			delta, nowStr, userID, -delta,
		)
		if err != nil {
			_ = tx.Rollback()
			return User{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			_ = tx.Rollback()
			var exists int
			_ = s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT COUNT(1) FROM users WHERE id = ?`), userID).Scan(&exists)
			if exists == 0 {
				return User{}, ErrUserNotFound
			}
			return User{}, ErrInsufficientCredits
		}
	} else {
		res, err := tx.ExecContext(
			ctx,
			s.db.Rebind(`UPDATE users SET credits = credits + ?, updated_at = ? WHERE id = ?`),
			delta, nowStr, userID,
		)
		if err != nil {
			_ = tx.Rollback()
			return User{}, err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			_ = tx.Rollback()
			return User{}, ErrUserNotFound
		}
	}

	u, _, err := s.scanUserRow(
		tx.QueryRowContext(ctx, s.db.Rebind(`SELECT id, email, name, password_hash, github_id, atespace, credits, role, created_at FROM users WHERE id = ?`), userID),
	)
	if err != nil {
		_ = tx.Rollback()
		return User{}, err
	}
	if _, err := tx.ExecContext(
		ctx,
		s.db.Rebind(`INSERT INTO credit_ledger (id, user_id, job_id, delta, balance_after, reason, created_at) VALUES (?, ?, NULL, ?, ?, ?, ?)`),
		"led_"+randomHex(8), userID, delta, u.Credits, reason, nowStr,
	); err != nil {
		_ = tx.Rollback()
		return User{}, err
	}
	if err := tx.Commit(); err != nil {
		return User{}, err
	}
	return u, nil
}

// UpdateUserAdmin updates a user's role and/or AX atespace, guarding against demoting the last admin.
func (s *Service) UpdateUserAdmin(ctx context.Context, userID string, role *string, atespace *string) (User, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return User{}, err
	}
	u, _, err := s.scanUserRow(
		tx.QueryRowContext(ctx, s.db.Rebind(`SELECT id, email, name, password_hash, github_id, atespace, credits, role, created_at FROM users WHERE id = ?`), userID),
	)
	if errors.Is(err, sql.ErrNoRows) {
		_ = tx.Rollback()
		return User{}, ErrUserNotFound
	}
	if err != nil {
		_ = tx.Rollback()
		return User{}, err
	}

	newRole := u.Role
	if role != nil {
		r := strings.TrimSpace(strings.ToLower(*role))
		if r != "user" && r != "admin" {
			_ = tx.Rollback()
			return User{}, ErrInvalidRole
		}
		if u.Role == "admin" && r != "admin" {
			var admins int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM users WHERE role = 'admin'`).Scan(&admins); err != nil {
				_ = tx.Rollback()
				return User{}, err
			}
			if admins <= 1 {
				_ = tx.Rollback()
				return User{}, ErrLastAdmin
			}
		}
		newRole = r
	}

	newAtespace := u.Atespace
	if atespace != nil {
		a := strings.TrimSpace(*atespace)
		if !isValidAtespace(a) {
			_ = tx.Rollback()
			return User{}, ErrInvalidAtespace
		}
		newAtespace = a
	}

	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(
		ctx,
		s.db.Rebind(`UPDATE users SET role = ?, atespace = ?, updated_at = ? WHERE id = ?`),
		newRole, newAtespace, nowStr, userID,
	); err != nil {
		_ = tx.Rollback()
		return User{}, err
	}
	if err := tx.Commit(); err != nil {
		return User{}, err
	}
	u.Role = newRole
	u.Atespace = newAtespace
	return u, nil
}

// ListAllLedger returns recent credit ledger entries across all users.
func (s *Service) ListAllLedger(ctx context.Context, limit int) ([]AdminLedgerEntry, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.db.QueryContext(
		ctx,
		s.db.Rebind(`SELECT l.id, l.user_id, u.email, l.job_id, l.delta, l.balance_after, l.reason, l.created_at
			FROM credit_ledger l JOIN users u ON u.id = l.user_id
			ORDER BY l.created_at DESC LIMIT ?`),
		limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []AdminLedgerEntry
	for rows.Next() {
		var e AdminLedgerEntry
		var jobID sql.NullString
		var createdStr string
		if err := rows.Scan(&e.ID, &e.UserID, &e.UserEmail, &jobID, &e.Delta, &e.BalanceAfter, &e.Reason, &createdStr); err != nil {
			return nil, err
		}
		if jobID.Valid {
			e.JobID = jobID.String
		}
		e.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
		out = append(out, e)
	}
	return out, rows.Err()
}

// GetAdminStats returns aggregate user, credit, session, and API key counts.
func (s *Service) GetAdminStats(ctx context.Context) (AdminStats, error) {
	var st AdminStats
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1), COALESCE(SUM(CASE WHEN role = 'admin' THEN 1 ELSE 0 END), 0), COALESCE(SUM(credits), 0) FROM users`).Scan(&st.TotalUsers, &st.AdminUsers, &st.TotalCredits); err != nil {
		return st, err
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if err := s.db.QueryRowContext(ctx, s.db.Rebind(`SELECT COUNT(1) FROM sessions WHERE expires_at > ?`), nowStr).Scan(&st.ActiveSessions); err != nil {
		return st, err
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM api_keys WHERE revoked_at IS NULL`).Scan(&st.ActiveAPIKeys); err != nil {
		return st, err
	}
	return st, nil
}

func isValidAtespace(s string) bool {
	if len(s) == 0 || len(s) > 63 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

func (s *Service) scanUserRow(row *sql.Row) (User, string, error) {
	var u User
	var pwHash string
	var githubID sql.NullString
	var createdStr string
	if err := row.Scan(&u.ID, &u.Email, &u.Name, &pwHash, &githubID, &u.Atespace, &u.Credits, &u.Role, &createdStr); err != nil {
		return User{}, "", err
	}
	u.HasPassword = pwHash != ""
	u.HasGitHub = githubID.Valid && githubID.String != ""
	u.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdStr)
	return u, pwHash, nil
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randomToken(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func nullIfEmpty(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func isUniqueErr(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique") || strings.Contains(msg, "duplicate")
}
