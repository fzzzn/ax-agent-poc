package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// GitHubProfile is the authenticated user profile fetched from GitHub.
type GitHubProfile struct {
	ID    string
	Email string
	Name  string
}

// GitHubOAuth handles GitHub OAuth 2.0 web login.
type GitHubOAuth struct {
	ClientID     string
	ClientSecret string
	RedirectURL  string
	AuthURL      string
	TokenURL     string
	APIBaseURL   string
	HTTPClient   *http.Client
}

// NewGitHubOAuth constructs a GitHubOAuth client with production defaults.
func NewGitHubOAuth(clientID, clientSecret, redirectURL string) *GitHubOAuth {
	return &GitHubOAuth{
		ClientID:     strings.TrimSpace(clientID),
		ClientSecret: strings.TrimSpace(clientSecret),
		RedirectURL:  strings.TrimSpace(redirectURL),
		AuthURL:      "https://github.com/login/oauth/authorize",
		TokenURL:     "https://github.com/login/oauth/access_token",
		APIBaseURL:   "https://api.github.com",
		HTTPClient:   &http.Client{Timeout: 15 * time.Second},
	}
}

// Enabled reports whether GitHub OAuth credentials are configured.
func (g *GitHubOAuth) Enabled() bool {
	return g != nil && g.ClientID != "" && g.ClientSecret != ""
}

// AuthorizeURL builds the GitHub OAuth consent URL with CSRF state.
func (g *GitHubOAuth) AuthorizeURL(state string) string {
	v := url.Values{
		"client_id": {g.ClientID},
		"scope":     {"read:user user:email"},
		"state":     {state},
	}
	if g.RedirectURL != "" {
		v.Set("redirect_uri", g.RedirectURL)
	}
	return g.AuthURL + "?" + v.Encode()
}

// ExchangeAndFetchUser exchanges an authorization code for a GitHub profile.
func (g *GitHubOAuth) ExchangeAndFetchUser(ctx context.Context, code string) (GitHubProfile, error) {
	if !g.Enabled() {
		return GitHubProfile{}, errors.New("auth: github oauth not configured")
	}
	client := g.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}

	form := url.Values{
		"client_id":     {g.ClientID},
		"client_secret": {g.ClientSecret},
		"code":          {code},
	}
	if g.RedirectURL != "" {
		form.Set("redirect_uri", g.RedirectURL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return GitHubProfile{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	res, err := client.Do(req)
	if err != nil {
		return GitHubProfile{}, fmt.Errorf("auth: github token exchange: %w", err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		return GitHubProfile{}, fmt.Errorf("auth: github token status %d", res.StatusCode)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return GitHubProfile{}, fmt.Errorf("auth: github token error: %s", tok.Error)
	}

	var ghUser struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	if err := g.getJSON(ctx, client, tok.AccessToken, g.APIBaseURL+"/user", &ghUser); err != nil {
		return GitHubProfile{}, err
	}
	if ghUser.ID == 0 {
		return GitHubProfile{}, errors.New("auth: github returned empty user id")
	}
	email := strings.TrimSpace(ghUser.Email)
	if email == "" {
		var emails []struct {
			Email    string `json:"email"`
			Primary  bool   `json:"primary"`
			Verified bool   `json:"verified"`
		}
		if err := g.getJSON(ctx, client, tok.AccessToken, g.APIBaseURL+"/user/emails", &emails); err == nil {
			for _, e := range emails {
				if e.Primary && e.Verified {
					email = e.Email
					break
				}
			}
			if email == "" {
				for _, e := range emails {
					if e.Verified {
						email = e.Email
						break
					}
				}
			}
		}
	}
	if email == "" {
		return GitHubProfile{}, errors.New("auth: github account has no verified email")
	}
	name := strings.TrimSpace(ghUser.Name)
	if name == "" {
		name = ghUser.Login
	}
	return GitHubProfile{
		ID:    strconv.FormatInt(ghUser.ID, 10),
		Email: email,
		Name:  name,
	}, nil
}

func (g *GitHubOAuth) getJSON(ctx context.Context, client *http.Client, token, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "AgentForge")

	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("auth: github api %s returned %d", endpoint, res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out)
}
