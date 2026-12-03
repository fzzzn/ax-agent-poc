package llm

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/fzzzn/ax-agent-poc/internal/crypto"
	"github.com/fzzzn/ax-agent-poc/internal/db"
)

var (
	ErrProviderNotFound  = errors.New("llm: provider not found")
	ErrInvalidProvider   = errors.New("llm: invalid provider configuration")
	ErrModelNotFound     = errors.New("llm: model not found")
	ErrNoProviderEnabled = errors.New("llm: no enabled LLM providers configured")
)

// Registry merges environment-configured providers with encrypted SQL providers.
type Registry struct {
	db           *db.DB
	box          *crypto.Box
	envProviders []ProviderConfig
	defaultModel string
}

// RegistryConfig wires env defaults and optional SQL persistence.
type RegistryConfig struct {
	DB           *db.DB
	Box          *crypto.Box
	EnvProviders []ProviderConfig
	DefaultModel string
}

// NewRegistry constructs a Registry.
func NewRegistry(cfg RegistryConfig) *Registry {
	return &Registry{
		db:           cfg.DB,
		box:          cfg.Box,
		envProviders: slices.Clone(cfg.EnvProviders),
		defaultModel: strings.TrimSpace(cfg.DefaultModel),
	}
}

// LoadEnvProviders reads vendor-neutral OpenAI-compatible, Anthropic, and
// LLM_PROVIDERS_JSON configuration from the process environment.
func LoadEnvProviders() ([]ProviderConfig, string, error) {
	var list []ProviderConfig

	openAIKey := strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	openAIBase := strings.TrimRight(strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")), "/")
	openAIModels := parseCSV(os.Getenv("OPENAI_MODELS"))
	if openAIKey != "" || openAIBase != "" || len(openAIModels) > 0 {
		if openAIBase == "" {
			openAIBase = "https://api.openai.com/v1"
		}
		if len(openAIModels) == 0 {
			openAIModels = []string{"gpt-4.1", "gpt-4.1-mini"}
		}
		list = append(list, ProviderConfig{
			ID:      "openai",
			Name:    "OpenAI Compatible",
			Kind:    KindOpenAI,
			BaseURL: openAIBase,
			APIKey:  openAIKey,
			Models:  openAIModels,
			Enabled: true,
			Source:  "env",
		})
	}

	anthKey := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY"))
	anthBase := strings.TrimRight(strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL")), "/")
	anthModels := parseCSV(os.Getenv("ANTHROPIC_MODELS"))
	if anthKey != "" || len(anthModels) > 0 {
		if anthBase == "" {
			anthBase = "https://api.anthropic.com"
		}
		if len(anthModels) == 0 {
			anthModels = []string{"claude-sonnet-4-20250514", "claude-3-5-haiku-20241022"}
		}
		list = append(list, ProviderConfig{
			ID:      "anthropic",
			Name:    "Anthropic",
			Kind:    KindAnthropic,
			BaseURL: anthBase,
			APIKey:  anthKey,
			Models:  anthModels,
			Enabled: true,
			Source:  "env",
		})
	}

	if raw := strings.TrimSpace(os.Getenv("LLM_PROVIDERS_JSON")); raw != "" {
		var extra []ProviderConfig
		if err := json.Unmarshal([]byte(raw), &extra); err != nil {
			return nil, "", fmt.Errorf("llm: parse LLM_PROVIDERS_JSON: %w", err)
		}
		for _, p := range extra {
			p.ID = strings.TrimSpace(p.ID)
			p.Name = strings.TrimSpace(p.Name)
			p.BaseURL = strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
			p.Source = "env"
			if p.ID == "" || p.BaseURL == "" {
				return nil, "", fmt.Errorf("llm: LLM_PROVIDERS_JSON entry missing id or baseUrl")
			}
			if p.Kind == "" {
				p.Kind = KindOpenAI
			}
			if p.Name == "" {
				p.Name = p.ID
			}
			if !p.Enabled && len(p.Models) > 0 {
				p.Enabled = true
			}
			list = append(list, p)
		}
	}

	return list, strings.TrimSpace(os.Getenv("DEFAULT_MODEL")), nil
}

// ListProviders returns redacted provider views (DB providers override env IDs).
func (r *Registry) ListProviders(ctx context.Context) ([]ProviderView, error) {
	all, err := r.loadAll(ctx)
	if err != nil {
		return nil, err
	}
	views := make([]ProviderView, 0, len(all))
	for _, p := range all {
		views = append(views, ProviderView{
			ID:        p.ID,
			Name:      p.Name,
			Kind:      p.Kind,
			BaseURL:   p.BaseURL,
			HasAPIKey: p.APIKey != "",
			Models:    slices.Clone(p.Models),
			Enabled:   p.Enabled,
			Source:    p.Source,
			ReadOnly:  p.Source == "env",
		})
	}
	return views, nil
}

// ListModels returns all enabled "<providerID>/<modelName>" entries.
func (r *Registry) ListModels(ctx context.Context) ([]ModelInfo, error) {
	all, err := r.loadAll(ctx)
	if err != nil {
		return nil, err
	}
	var models []ModelInfo
	for _, p := range all {
		if !p.Enabled {
			continue
		}
		for _, m := range p.Models {
			m = strings.TrimSpace(m)
			if m == "" {
				continue
			}
			models = append(models, ModelInfo{
				ID:           p.ID + "/" + m,
				Name:         m,
				ProviderID:   p.ID,
				ProviderName: p.Name,
				Kind:         p.Kind,
			})
		}
	}
	return models, nil
}

// DefaultModel returns DEFAULT_MODEL if still enabled, or the first enabled model.
func (r *Registry) DefaultModel(ctx context.Context) (string, error) {
	models, err := r.ListModels(ctx)
	if err != nil {
		return "", err
	}
	if len(models) == 0 {
		return "", ErrNoProviderEnabled
	}
	if r.defaultModel != "" {
		for _, m := range models {
			if m.ID == r.defaultModel {
				return m.ID, nil
			}
		}
	}
	return models[0].ID, nil
}

// Resolve maps "<providerID>/<modelName>" (or empty -> DefaultModel) to a Client.
func (r *Registry) Resolve(ctx context.Context, modelSpec string) (Client, string, ProviderConfig, error) {
	spec := strings.TrimSpace(modelSpec)
	if spec == "" {
		def, err := r.DefaultModel(ctx)
		if err != nil {
			return nil, "", ProviderConfig{}, err
		}
		spec = def
	}

	all, err := r.loadAll(ctx)
	if err != nil {
		return nil, "", ProviderConfig{}, err
	}

	providerID, modelName, hasSlash := strings.Cut(spec, "/")
	for _, p := range all {
		if !p.Enabled {
			continue
		}
		if hasSlash {
			if p.ID != providerID {
				continue
			}
			if modelName != "" && (len(p.Models) == 0 || slices.Contains(p.Models, modelName)) {
				return clientFor(p), modelName, p, nil
			}
		} else if slices.Contains(p.Models, spec) {
			return clientFor(p), spec, p, nil
		}
	}
	return nil, "", ProviderConfig{}, fmt.Errorf("%w: %s", ErrModelNotFound, spec)
}

// CreateProvider validates, encrypts, and stores a DB-managed provider.
func (r *Registry) CreateProvider(ctx context.Context, in ProviderConfig) (ProviderView, error) {
	if r.db == nil {
		return ProviderView{}, errors.New("llm: db not configured")
	}
	in.Name = strings.TrimSpace(in.Name)
	in.BaseURL = strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
	if in.Kind == "" {
		in.Kind = KindOpenAI
	}
	if in.Kind != KindOpenAI && in.Kind != KindAnthropic {
		return ProviderView{}, fmt.Errorf("%w: kind must be openai or anthropic", ErrInvalidProvider)
	}
	if in.Name == "" || in.BaseURL == "" {
		return ProviderView{}, fmt.Errorf("%w: name and baseUrl are required", ErrInvalidProvider)
	}
	if in.ID == "" {
		in.ID = slugID(in.Name)
	}
	encKey := ""
	if in.APIKey != "" {
		var err error
		encKey, err = r.box.Encrypt(in.APIKey)
		if err != nil {
			return ProviderView{}, err
		}
	}
	models := cleanModels(in.Models)
	modelsJSON, _ := json.Marshal(models)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	enabledInt := 0
	if in.Enabled {
		enabledInt = 1
	}

	if _, err := r.db.ExecContext(
		ctx,
		r.db.Rebind(`INSERT INTO llm_providers (id, name, kind, base_url, api_key_enc, models_json, enabled, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		in.ID, in.Name, string(in.Kind), in.BaseURL, encKey, string(modelsJSON), enabledInt, now, now,
	); err != nil {
		return ProviderView{}, fmt.Errorf("llm: insert provider: %w", err)
	}
	return ProviderView{
		ID:        in.ID,
		Name:      in.Name,
		Kind:      in.Kind,
		BaseURL:   in.BaseURL,
		HasAPIKey: in.APIKey != "",
		Models:    models,
		Enabled:   in.Enabled,
		Source:    "db",
	}, nil
}

// ProviderPatch holds partial updates to an existing DB provider.
type ProviderPatch struct {
	Name    *string   `json:"name"`
	Kind    *string   `json:"kind"`
	BaseURL *string   `json:"baseUrl"`
	APIKey  *string   `json:"apiKey"`
	Models  *[]string `json:"models"`
	Enabled *bool     `json:"enabled"`
}

// UpdateProvider updates a DB-managed provider.
func (r *Registry) UpdateProvider(ctx context.Context, id string, patch ProviderPatch) (ProviderView, error) {
	if r.db == nil {
		return ProviderView{}, errors.New("llm: db not configured")
	}
	cur, err := r.getDBProvider(ctx, id)
	if err != nil {
		return ProviderView{}, err
	}
	if patch.Name != nil {
		cur.Name = strings.TrimSpace(*patch.Name)
	}
	if patch.Kind != nil {
		k := ProviderKind(strings.TrimSpace(*patch.Kind))
		if k != KindOpenAI && k != KindAnthropic {
			return ProviderView{}, fmt.Errorf("%w: kind must be openai or anthropic", ErrInvalidProvider)
		}
		cur.Kind = k
	}
	if patch.BaseURL != nil {
		cur.BaseURL = strings.TrimRight(strings.TrimSpace(*patch.BaseURL), "/")
	}
	if patch.APIKey != nil {
		cur.APIKey = strings.TrimSpace(*patch.APIKey)
	}
	if patch.Models != nil {
		cur.Models = cleanModels(*patch.Models)
	}
	if patch.Enabled != nil {
		cur.Enabled = *patch.Enabled
	}
	if cur.Name == "" || cur.BaseURL == "" {
		return ProviderView{}, fmt.Errorf("%w: name and baseUrl are required", ErrInvalidProvider)
	}

	encKey := ""
	if cur.APIKey != "" {
		encKey, err = r.box.Encrypt(cur.APIKey)
		if err != nil {
			return ProviderView{}, err
		}
	}
	modelsJSON, _ := json.Marshal(cur.Models)
	enabledInt := 0
	if cur.Enabled {
		enabledInt = 1
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := r.db.ExecContext(
		ctx,
		r.db.Rebind(`UPDATE llm_providers SET name = ?, kind = ?, base_url = ?, api_key_enc = ?, models_json = ?, enabled = ?, updated_at = ? WHERE id = ?`),
		cur.Name, string(cur.Kind), cur.BaseURL, encKey, string(modelsJSON), enabledInt, now, id,
	); err != nil {
		return ProviderView{}, fmt.Errorf("llm: update provider: %w", err)
	}
	return ProviderView{
		ID:        cur.ID,
		Name:      cur.Name,
		Kind:      cur.Kind,
		BaseURL:   cur.BaseURL,
		HasAPIKey: cur.APIKey != "",
		Models:    cur.Models,
		Enabled:   cur.Enabled,
		Source:    "db",
	}, nil
}

// DeleteProvider removes a DB-managed provider.
func (r *Registry) DeleteProvider(ctx context.Context, id string) error {
	if r.db == nil {
		return errors.New("llm: db not configured")
	}
	res, err := r.db.ExecContext(ctx, r.db.Rebind(`DELETE FROM llm_providers WHERE id = ?`), id)
	if err != nil {
		return fmt.Errorf("llm: delete provider: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrProviderNotFound
	}
	return nil
}

// TestProvider runs a minimal 1-token completion against the provider's first model.
func (r *Registry) TestProvider(ctx context.Context, id string) (string, error) {
	all, err := r.loadAll(ctx)
	if err != nil {
		return "", err
	}
	for _, p := range all {
		if p.ID != id {
			continue
		}
		if len(p.Models) == 0 {
			return "", fmt.Errorf("%w: provider has no models configured", ErrInvalidProvider)
		}
		var out strings.Builder
		_, err := clientFor(p).Stream(ctx, ChatRequest{
			Model:     p.Models[0],
			Messages:  []Message{{Role: "user", Content: "Reply with OK."}},
			MaxTokens: 16,
		}, func(ev StreamEvent) {
			if ev.Type == "text_delta" {
				out.WriteString(ev.Delta)
			}
		})
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(out.String()), nil
	}
	return "", ErrProviderNotFound
}

func clientFor(p ProviderConfig) Client {
	if p.Kind == KindAnthropic {
		return NewAnthropicClient(p.BaseURL, p.APIKey)
	}
	return NewOpenAIClient(p.BaseURL, p.APIKey)
}

func (r *Registry) getDBProvider(ctx context.Context, id string) (ProviderConfig, error) {
	var p ProviderConfig
	var kindStr, encKey, modelsJSON string
	var enabledInt int
	err := r.db.QueryRowContext(
		ctx,
		r.db.Rebind(`SELECT id, name, kind, base_url, api_key_enc, models_json, enabled FROM llm_providers WHERE id = ?`),
		id,
	).Scan(&p.ID, &p.Name, &kindStr, &p.BaseURL, &encKey, &modelsJSON, &enabledInt)
	if errors.Is(err, sql.ErrNoRows) {
		return ProviderConfig{}, ErrProviderNotFound
	}
	if err != nil {
		return ProviderConfig{}, err
	}
	p.Kind = ProviderKind(kindStr)
	p.Enabled = enabledInt != 0
	p.Source = "db"
	_ = json.Unmarshal([]byte(modelsJSON), &p.Models)
	if encKey != "" {
		p.APIKey, err = r.box.Decrypt(encKey)
		if err != nil {
			return ProviderConfig{}, err
		}
	}
	return p, nil
}

func (r *Registry) loadAll(ctx context.Context) ([]ProviderConfig, error) {
	byID := map[string]ProviderConfig{}
	var order []string
	for _, p := range r.envProviders {
		p.Source = "env"
		byID[p.ID] = p
		order = append(order, p.ID)
	}
	if r.db != nil {
		rows, err := r.db.QueryContext(ctx, `SELECT id, name, kind, base_url, api_key_enc, models_json, enabled FROM llm_providers ORDER BY created_at ASC`)
		if err != nil {
			return nil, fmt.Errorf("llm: list db providers: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var p ProviderConfig
			var kindStr, encKey, modelsJSON string
			var enabledInt int
			if err := rows.Scan(&p.ID, &p.Name, &kindStr, &p.BaseURL, &encKey, &modelsJSON, &enabledInt); err != nil {
				return nil, err
			}
			p.Kind = ProviderKind(kindStr)
			p.Enabled = enabledInt != 0
			p.Source = "db"
			_ = json.Unmarshal([]byte(modelsJSON), &p.Models)
			if encKey != "" && r.box != nil {
				if key, err := r.box.Decrypt(encKey); err == nil {
					p.APIKey = key
				}
			}
			if _, exists := byID[p.ID]; !exists {
				order = append(order, p.ID)
			}
			byID[p.ID] = p
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	out := make([]ProviderConfig, 0, len(order))
	for _, id := range order {
		out = append(out, byID[id])
	}
	return out, nil
}

func parseCSV(raw string) []string {
	var out []string
	for _, item := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(item); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func cleanModels(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, raw := range in {
		if m := strings.TrimSpace(raw); m != "" && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

func slugID(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
		case r == '-' || r == '_' || r == ' ':
			if b.Len() > 0 && b.String()[b.Len()-1] != '-' {
				b.WriteByte('-')
			}
		}
	}
	s := strings.Trim(b.String(), "-")
	var suf [3]byte
	_, _ = rand.Read(suf[:])
	if s == "" {
		return "provider-" + hex.EncodeToString(suf[:])
	}
	return s + "-" + hex.EncodeToString(suf[:])
}
