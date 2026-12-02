// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See License.txt for license information.

package server

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/mattermost/mattermost/server/public/shared/mlog"
	"golang.org/x/oauth2"
)

const (
	// GitHub rejects an App JWT that expires more than 10 minutes after it was issued.
	githubAppJWTLifetime = 9 * time.Minute
	// Backdating iat covers clock drift between this host and GitHub.
	githubAppJWTClockSkew = 60 * time.Second
	// Installation tokens last one hour. Renewal starts this long before expiry, so a failed renewal
	// leaves time to retry while the current token keeps working.
	githubAppTokenEarlyExpiry = 3 * time.Minute
	// A token closer than this to expiry is not handed out, so it cannot expire in flight.
	githubAppTokenMinValidity = time.Minute
	// Renewal holds a lock, so after a failure nothing retries for this long: requests keep the current
	// token while it is usable and fail at once otherwise, instead of queueing behind a request to GitHub.
	githubAppTokenRetryInterval = 30 * time.Second
	githubAppTokenTimeout       = 10 * time.Second
)

// GithubApp is the GitHub App installation that mattermod uses for the repositories and organization of Owner.
type GithubApp struct {
	Owner          string
	ClientID       string // the App's Client ID, which GitHub recommends over the App ID for JWTs
	InstallationID int64
	PrivateKey     string // PEM, as downloaded from the App settings
}

// githubAppInstallation authenticates as one installation of a GitHub App.
type githubAppInstallation struct {
	owner          string
	installationID int64
	appClient      *github.Client    // authenticated with the App JWT
	transport      http.RoundTripper // adds the installation token to each request

	botLogin string
	botEmail string
}

// githubApps routes each GitHub API request to the installation of the owner in its path.
type githubApps struct {
	installations map[string]*githubAppInstallation // keyed by lower-case owner
	defaultOwner  string
}

func newGithubApps(apps []*GithubApp, defaultOwner string, base http.RoundTripper) (*githubApps, error) {
	if len(apps) == 0 {
		return nil, errors.New("no GitHub Apps configured")
	}

	a := &githubApps{
		installations: make(map[string]*githubAppInstallation, len(apps)),
		defaultOwner:  strings.ToLower(defaultOwner),
	}
	for _, app := range apps {
		owner := strings.ToLower(app.Owner)
		if _, ok := a.installations[owner]; ok {
			return nil, fmt.Errorf("GitHub App for owner %q is configured twice", app.Owner)
		}
		inst, err := newGithubAppInstallation(app, base)
		if err != nil {
			return nil, err
		}
		a.installations[owner] = inst
	}

	if _, ok := a.installations[a.defaultOwner]; !ok {
		return nil, fmt.Errorf("no GitHub App configured for the organization %q", defaultOwner)
	}
	return a, nil
}

func newGithubAppInstallation(app *GithubApp, base http.RoundTripper) (*githubAppInstallation, error) {
	if app.Owner == "" || app.ClientID == "" || app.InstallationID <= 0 {
		return nil, fmt.Errorf("GitHub App for owner %q needs Owner, ClientID and InstallationID", app.Owner)
	}
	key, err := parseGithubAppKey(app.PrivateKey)
	if err != nil {
		return nil, fmt.Errorf("GitHub App for owner %q: %w", app.Owner, err)
	}

	// The JWT is only used to mint installation tokens, so it is signed per request rather than cached.
	appClient, err := github.NewClient(github.WithHTTPClient(&http.Client{
		Transport: &oauth2.Transport{Source: &githubAppJWTSource{clientID: app.ClientID, key: key}, Base: base},
	}))
	if err != nil {
		return nil, fmt.Errorf("failed to create GitHub App client: %w", err)
	}

	inst := &githubAppInstallation{
		owner:          app.Owner,
		installationID: app.InstallationID,
		appClient:      appClient,
	}
	inst.transport = &oauth2.Transport{Source: &installationTokenCache{inst: inst}, Base: base}
	return inst, nil
}

func parseGithubAppKey(pemKey string) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode([]byte(pemKey))
	if block == nil {
		return nil, errors.New("private key is not PEM encoded")
	}

	switch block.Type {
	case "RSA PRIVATE KEY":
		key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("failed to parse PKCS#1 private key")
		}
		return key, nil
	case "PRIVATE KEY":
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("failed to parse PKCS#8 private key")
		}
		key, ok := parsed.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("private key is not an RSA key")
		}
		return key, nil
	default:
		return nil, fmt.Errorf("unsupported private key type %q", block.Type)
	}
}

// signGithubAppJWT builds the RS256 JWT that authenticates as the App itself:
// https://docs.github.com/en/apps/creating-github-apps/authenticating-with-a-github-app/generating-a-json-web-token-jwt-for-a-github-app
func signGithubAppJWT(key *rsa.PrivateKey, clientID string, now time.Time) (string, error) {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, err := json.Marshal(struct {
		IssuedAt  int64  `json:"iat"`
		ExpiresAt int64  `json:"exp"`
		Issuer    string `json:"iss"`
	}{
		IssuedAt:  now.Add(-githubAppJWTClockSkew).Unix(),
		ExpiresAt: now.Add(githubAppJWTLifetime).Unix(),
		Issuer:    clientID,
	})
	if err != nil {
		return "", err
	}

	signingInput := header + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", fmt.Errorf("failed to sign GitHub App JWT: %w", err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

type githubAppJWTSource struct {
	clientID string
	key      *rsa.PrivateKey
}

func (s *githubAppJWTSource) Token() (*oauth2.Token, error) {
	now := time.Now()
	jwt, err := signGithubAppJWT(s.key, s.clientID, now)
	if err != nil {
		return nil, err
	}
	return &oauth2.Token{AccessToken: jwt, Expiry: now.Add(githubAppJWTLifetime)}, nil
}

// installationTokenCache serves the installation token for API requests and renews it before it expires.
// Unlike oauth2.ReuseTokenSource, a failed renewal does not fail requests while the current token is still valid.
type installationTokenCache struct {
	inst *githubAppInstallation

	mu         sync.Mutex
	token      *oauth2.Token
	retryAfter time.Time
	lastErr    error
}

func (c *installationTokenCache) Token() (*oauth2.Token, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	usable := c.token != nil && now.Before(c.token.Expiry.Add(-githubAppTokenMinValidity))
	if usable && now.Before(c.token.Expiry.Add(-githubAppTokenEarlyExpiry)) {
		return c.token, nil
	}
	if now.Before(c.retryAfter) {
		if usable {
			return c.token, nil
		}
		return nil, c.lastErr
	}

	token, err := c.inst.createInstallationToken()
	if err != nil {
		c.retryAfter = now.Add(githubAppTokenRetryInterval)
		c.lastErr = err
		if usable {
			mlog.Warn("Failed to renew the GitHub App token, using the current one", mlog.String("owner", c.inst.owner), mlog.Err(err))
			return c.token, nil
		}
		return nil, err
	}
	c.token = token
	c.retryAfter = time.Time{}
	c.lastErr = nil
	return token, nil
}

func (i *githubAppInstallation) createInstallationToken() (*oauth2.Token, error) {
	ctx, cancel := context.WithTimeout(context.Background(), githubAppTokenTimeout)
	defer cancel()

	token, _, err := i.appClient.Apps.CreateInstallationToken(ctx, i.installationID, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create installation token for %q: %w", i.owner, err)
	}
	return &oauth2.Token{AccessToken: token.GetToken(), Expiry: token.GetExpiresAt().Time}, nil
}

// repoToken mints a token for git that can only push to repo. Workflows write is needed
// because cherry-picked commits can change .github/workflows.
func (i *githubAppInstallation) repoToken(ctx context.Context, repo string) (string, error) {
	token, _, err := i.appClient.Apps.CreateInstallationToken(ctx, i.installationID, &github.InstallationTokenOptions{
		Repositories: []string{repo},
		Permissions: &github.InstallationPermissions{
			Contents:  new("write"),
			Workflows: new("write"),
		},
	})
	if err != nil {
		return "", fmt.Errorf("failed to create a contents token for %s/%s: %w", i.owner, repo, err)
	}
	return token.GetToken(), nil
}

// revokeToken invalidates a token from repoToken once its run is over. If revoking fails,
// the token still expires within the hour, so the failure is only logged.
func (i *githubAppInstallation) revokeToken(token string) {
	ctx, cancel := context.WithTimeout(context.Background(), githubAppTokenTimeout)
	defer cancel()

	client, err := github.NewClient(github.WithAuthToken(token))
	if err == nil {
		_, err = client.Apps.RevokeInstallationToken(ctx)
	}
	if err != nil {
		mlog.Warn("Failed to revoke a GitHub App repository token", mlog.String("owner", i.owner), mlog.Err(err))
	}
}

// loadIdentity looks up the App's bot account, which authors its comments, pull requests and commits.
func (i *githubAppInstallation) loadIdentity(ctx context.Context) error {
	app, _, err := i.appClient.Apps.Get(ctx, "")
	if err != nil {
		return fmt.Errorf("failed to get the GitHub App for %q: %w", i.owner, err)
	}
	login := app.GetSlug() + "[bot]"

	client, err := github.NewClient(github.WithHTTPClient(&http.Client{Transport: i.transport}))
	if err != nil {
		return fmt.Errorf("failed to create GitHub client: %w", err)
	}
	user, _, err := client.Users.Get(ctx, login)
	if err != nil {
		return fmt.Errorf("failed to get the GitHub App user %q: %w", login, err)
	}

	i.botLogin = login
	i.botEmail = fmt.Sprintf("%d+%s@users.noreply.github.com", user.GetID(), login)
	mlog.Info("Using GitHub App", mlog.String("owner", i.owner), mlog.String("login", login), mlog.Int("installation_id", i.installationID))
	return nil
}

func (a *githubApps) loadIdentities(ctx context.Context) error {
	for _, inst := range a.installations {
		if err := inst.loadIdentity(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (a *githubApps) installation(owner string) (*githubAppInstallation, error) {
	inst, ok := a.installations[strings.ToLower(owner)]
	if !ok {
		return nil, fmt.Errorf("no GitHub App configured for owner %q", owner)
	}
	return inst, nil
}

func (a *githubApps) RoundTrip(req *http.Request) (*http.Response, error) {
	owner := ownerFromAPIPath(req.URL.Path)
	if owner == "" {
		owner = a.defaultOwner
	}
	inst, err := a.installation(owner)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return inst.transport.RoundTrip(req)
}

// ownerFromAPIPath returns the owner in /repos/{owner}/... and /orgs/{org}/... paths, or "" for any other path.
func ownerFromAPIPath(path string) string {
	parts := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 3)
	if len(parts) < 2 || (parts[0] != "repos" && parts[0] != "orgs") {
		return ""
	}
	return parts[1]
}

// isBot reports whether login is the bot account of one of the configured Apps.
func (a *githubApps) isBot(login string) bool {
	if a == nil {
		return false
	}
	for _, inst := range a.installations {
		if inst.botLogin != "" && strings.EqualFold(inst.botLogin, login) {
			return true
		}
	}
	return false
}

func (a *githubApps) botLogins() []string {
	if a == nil {
		return nil
	}
	logins := make([]string, 0, len(a.installations))
	for _, inst := range a.installations {
		if inst.botLogin != "" {
			logins = append(logins, inst.botLogin)
		}
	}
	return logins
}
