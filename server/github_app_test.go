// Copyright (c) 2015-present Mattermost, Inc. All Rights Reserved.
// See License.txt for license information.

package server

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jarcoal/httpmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// newTestGithubApps returns Apps with a known bot identity that never call GitHub.
func newTestGithubApps(owner, botLogin string) *githubApps {
	return &githubApps{
		installations: map[string]*githubAppInstallation{
			strings.ToLower(owner): {
				owner:    owner,
				botLogin: botLogin,
				botEmail: "1+" + botLogin + "@users.noreply.github.com",
			},
		},
		defaultOwner: strings.ToLower(owner),
	}
}

// newTestGithubAppsMintingTokens returns Apps whose repository tokens come from httpmock as "test-token-<repo>".
func newTestGithubAppsMintingTokens(t *testing.T, owner, botLogin string) *githubApps {
	t.Helper()
	httpmock.Activate()
	t.Cleanup(httpmock.DeactivateAndReset)
	httpmock.RegisterRegexpResponder("POST", regexp.MustCompile(`^https://api\.github\.com/app/installations/\d+/access_tokens$`),
		func(req *http.Request) (*http.Response, error) {
			var body struct{ Repositories []string }
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil || len(body.Repositories) != 1 {
				return httpmock.NewStringResponse(http.StatusUnprocessableEntity, "expected one repository"), nil
			}
			return httpmock.NewJsonResponse(http.StatusCreated, map[string]any{"token": "test-token-" + body.Repositories[0]})
		})

	apps, err := newGithubApps([]*GithubApp{
		{Owner: owner, ClientID: "Iv1.test", InstallationID: 1, PrivateKey: pkcs1PEM(generateTestKey(t))},
	}, owner, http.DefaultTransport)
	require.NoError(t, err)
	inst, err := apps.installation(owner)
	require.NoError(t, err)
	inst.botLogin = botLogin
	inst.botEmail = "1+" + botLogin + "@users.noreply.github.com"
	return apps
}

// recordRevokedTokens answers token revocations through httpmock and records each request's Authorization header.
func recordRevokedTokens() *[]string {
	var revoked []string
	httpmock.RegisterResponder("DELETE", "https://api.github.com/installation/token",
		func(req *http.Request) (*http.Response, error) {
			revoked = append(revoked, req.Header.Get("Authorization"))
			return httpmock.NewStringResponse(http.StatusNoContent, ""), nil
		})
	return &revoked
}

func generateTestKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	return key
}

func pkcs1PEM(key *rsa.PrivateKey) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

func TestSignGithubAppJWT(t *testing.T) {
	key := generateTestKey(t)
	now := time.Unix(1_700_000_000, 0)

	jwt, err := signGithubAppJWT(key, "Iv1.test", now)
	require.NoError(t, err)

	parts := strings.Split(jwt, ".")
	require.Len(t, parts, 3)

	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	require.NoError(t, err)
	assert.JSONEq(t, `{"alg":"RS256","typ":"JWT"}`, string(header))

	rawClaims, err := base64.RawURLEncoding.DecodeString(parts[1])
	require.NoError(t, err)
	var claims map[string]any
	require.NoError(t, json.Unmarshal(rawClaims, &claims))
	assert.Equal(t, "Iv1.test", claims["iss"])
	assert.EqualValues(t, now.Add(-60*time.Second).Unix(), claims["iat"])
	assert.EqualValues(t, now.Add(9*time.Minute).Unix(), claims["exp"])
	assert.LessOrEqual(t, claims["exp"].(float64)-claims["iat"].(float64), float64(10*60), "GitHub rejects JWTs valid for more than 10 minutes")

	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	require.NoError(t, err)
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	assert.NoError(t, rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, digest[:], signature))
}

func TestParseGithubAppKey(t *testing.T) {
	key := generateTestKey(t)
	pkcs8, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	ecPKCS8, err := x509.MarshalPKCS8PrivateKey(ecKey)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		pem     string
		wantErr string
	}{
		"PKCS#1, as GitHub issues it": {pem: pkcs1PEM(key)},
		"PKCS#8":                      {pem: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))},
		"not PEM":                     {pem: "not a key", wantErr: "not PEM encoded"},
		"EC key":                      {pem: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecPKCS8})), wantErr: "not an RSA key"},
		"public key":                  {pem: string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte("x")})), wantErr: "unsupported private key type"},
		"corrupt PKCS#1":              {pem: string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: []byte("x")})), wantErr: "failed to parse PKCS#1"},
	} {
		t.Run(name, func(t *testing.T) {
			parsed, err := parseGithubAppKey(tc.pem)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.True(t, key.Equal(parsed))
		})
	}
}

func TestNewGithubAppsValidation(t *testing.T) {
	keyPEM := pkcs1PEM(generateTestKey(t))
	app := func(owner string) *GithubApp {
		return &GithubApp{Owner: owner, ClientID: "Iv1.test", InstallationID: 2, PrivateKey: keyPEM}
	}

	for name, tc := range map[string]struct {
		apps    []*GithubApp
		wantErr string
	}{
		"none":                {wantErr: "no GitHub Apps configured"},
		"Org has no App":      {apps: []*GithubApp{app("mattermost-community")}, wantErr: `no GitHub App configured for the organization "mattermost"`},
		"owner twice":         {apps: []*GithubApp{app("mattermost"), app("Mattermost")}, wantErr: "configured twice"},
		"missing client ID":   {apps: []*GithubApp{{Owner: "mattermost", InstallationID: 2, PrivateKey: keyPEM}}, wantErr: "needs Owner, ClientID and InstallationID"},
		"bad key":             {apps: []*GithubApp{{Owner: "mattermost", ClientID: "Iv1.test", InstallationID: 2, PrivateKey: "secret-but-invalid"}}, wantErr: "not PEM encoded"},
		"one App per org, ok": {apps: []*GithubApp{app("mattermost"), app("mattermost-community")}},
	} {
		t.Run(name, func(t *testing.T) {
			apps, err := newGithubApps(tc.apps, "mattermost", http.DefaultTransport)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.NotContains(t, err.Error(), "secret-but-invalid")
				return
			}
			require.NoError(t, err)
			assert.Len(t, apps.installations, 2)
		})
	}
}

func TestOwnerFromAPIPath(t *testing.T) {
	for path, want := range map[string]string{
		"/repos/mattermost/mattermost/pulls/1": "mattermost",
		"/repos/mattermost-community/repo":     "mattermost-community",
		"/orgs/mattermost/members":             "mattermost",
		"/rate_limit":                          "",
		"/users/someone":                       "",
		"/repos":                               "",
		"/":                                    "",
	} {
		assert.Equal(t, want, ownerFromAPIPath(path), path)
	}
}

func registerInstallationTokens(t *testing.T) *atomic.Int32 {
	t.Helper()
	var requests atomic.Int32
	httpmock.RegisterRegexpResponder("POST", regexp.MustCompile(`^https://api\.github\.com/app/installations/(\d+)/access_tokens$`),
		func(req *http.Request) (*http.Response, error) {
			requests.Add(1)
			auth := req.Header.Get("Authorization")
			if !strings.HasPrefix(auth, "Bearer ") || strings.Count(auth, ".") != 2 {
				return httpmock.NewStringResponse(http.StatusUnauthorized, "expected an App JWT"), nil
			}
			id := httpmock.MustGetSubmatch(req, 1)
			return httpmock.NewJsonResponse(http.StatusCreated, map[string]any{
				"token":      "installation-token-" + id,
				"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
			})
		})
	return &requests
}

func TestGithubAppsRoundTrip(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	tokenRequests := registerInstallationTokens(t)
	httpmock.RegisterRegexpResponder("GET", regexp.MustCompile(`^https://api\.github\.com/`),
		func(req *http.Request) (*http.Response, error) {
			return httpmock.NewStringResponse(http.StatusOK, req.Header.Get("Authorization")), nil
		})

	keyPEM := pkcs1PEM(generateTestKey(t))
	apps, err := newGithubApps([]*GithubApp{
		{Owner: "mattermost", ClientID: "Iv1.test", InstallationID: 10, PrivateKey: keyPEM},
		{Owner: "mattermost-community", ClientID: "Iv1.test", InstallationID: 20, PrivateKey: keyPEM},
	}, "mattermost", http.DefaultTransport)
	require.NoError(t, err)
	client := &http.Client{Transport: apps}

	get := func(path string) (string, error) {
		resp, getErr := client.Get("https://api.github.com" + path)
		if getErr != nil {
			return "", getErr
		}
		defer resp.Body.Close()
		body, readErr := io.ReadAll(resp.Body)
		return string(body), readErr
	}

	for path, want := range map[string]string{
		"/repos/mattermost/mattermost/pulls/1":     "Bearer installation-token-10",
		"/repos/Mattermost/mattermost/pulls/1":     "Bearer installation-token-10",
		"/orgs/mattermost/members":                 "Bearer installation-token-10",
		"/repos/mattermost-community/repo/pulls/1": "Bearer installation-token-20",
		"/rate_limit": "Bearer installation-token-10",
	} {
		got, getErr := get(path)
		require.NoError(t, getErr, path)
		assert.Equal(t, want, got, path)
	}

	_, err = get("/repos/someone-else/repo/pulls/1")
	require.ErrorContains(t, err, `no GitHub App configured for owner "someone-else"`)

	assert.EqualValues(t, 2, tokenRequests.Load(), "one token per installation, then reused")
}

func TestInstallationTokenCache(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	var requests atomic.Int32
	status := http.StatusCreated
	httpmock.RegisterResponder("POST", "https://api.github.com/app/installations/10/access_tokens",
		func(*http.Request) (*http.Response, error) {
			requests.Add(1)
			if status != http.StatusCreated {
				return httpmock.NewStringResponse(status, "unavailable"), nil
			}
			return httpmock.NewJsonResponse(http.StatusCreated, map[string]any{
				"token":      "new-token",
				"expires_at": time.Now().Add(time.Hour).Format(time.RFC3339),
			})
		})

	apps, err := newGithubApps([]*GithubApp{
		{Owner: "mattermost", ClientID: "Iv1.test", InstallationID: 10, PrivateKey: pkcs1PEM(generateTestKey(t))},
	}, "mattermost", http.DefaultTransport)
	require.NoError(t, err)
	inst, err := apps.installation("mattermost")
	require.NoError(t, err)

	cacheWith := func(expiresIn time.Duration) *installationTokenCache {
		return &installationTokenCache{inst: inst, token: &oauth2.Token{AccessToken: "current-token", Expiry: time.Now().Add(expiresIn)}}
	}
	tokenFrom := func(t *testing.T, c *installationTokenCache) string {
		t.Helper()
		token, tokenErr := c.Token()
		require.NoError(t, tokenErr)
		return token.AccessToken
	}

	t.Run("mints the first token", func(t *testing.T) {
		status = http.StatusCreated
		assert.Equal(t, "new-token", tokenFrom(t, &installationTokenCache{inst: inst}))
	})

	t.Run("reuses a token far from expiry", func(t *testing.T) {
		before := requests.Load()
		assert.Equal(t, "current-token", tokenFrom(t, cacheWith(30*time.Minute)))
		assert.Equal(t, before, requests.Load())
	})

	t.Run("renews a token close to expiry", func(t *testing.T) {
		status = http.StatusCreated
		assert.Equal(t, "new-token", tokenFrom(t, cacheWith(2*time.Minute)))
	})

	t.Run("keeps the current token when renewal fails, then waits before retrying", func(t *testing.T) {
		status = http.StatusBadGateway
		c := cacheWith(2 * time.Minute)
		before := requests.Load()
		assert.Equal(t, "current-token", tokenFrom(t, c))
		assert.Equal(t, "current-token", tokenFrom(t, c))
		assert.Equal(t, before+1, requests.Load(), "the second call must not retry yet")
	})

	t.Run("fails when renewal fails and the token is about to expire", func(t *testing.T) {
		status = http.StatusBadGateway
		_, tokenErr := cacheWith(30 * time.Second).Token()
		require.ErrorContains(t, tokenErr, "failed to create installation token")
	})

	t.Run("fails fast without a usable token until the back-off ends", func(t *testing.T) {
		status = http.StatusBadGateway
		c := &installationTokenCache{inst: inst}
		before := requests.Load()
		_, firstErr := c.Token()
		require.ErrorContains(t, firstErr, "failed to create installation token")

		status = http.StatusCreated
		_, secondErr := c.Token()
		require.ErrorContains(t, secondErr, "failed to create installation token")
		assert.Equal(t, before+1, requests.Load(), "requests during the back-off must not call GitHub")

		c.retryAfter = time.Now()
		assert.Equal(t, "new-token", tokenFrom(t, c), "the first request after the back-off renews")
	})
}

func TestCreateRepoContentsToken(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()

	var body map[string]any
	httpmock.RegisterResponder("POST", "https://api.github.com/app/installations/10/access_tokens",
		func(req *http.Request) (*http.Response, error) {
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				return nil, err
			}
			return httpmock.NewJsonResponse(http.StatusCreated, map[string]any{"token": "scoped-token"})
		})

	apps, err := newGithubApps([]*GithubApp{
		{Owner: "mattermost", ClientID: "Iv1.test", InstallationID: 10, PrivateKey: pkcs1PEM(generateTestKey(t))},
	}, "mattermost", http.DefaultTransport)
	require.NoError(t, err)
	inst, err := apps.installation("mattermost")
	require.NoError(t, err)

	token, err := inst.repoToken(context.Background(), "mattermost-mobile")
	require.NoError(t, err)
	assert.Equal(t, "scoped-token", token)
	assert.Equal(t, []any{"mattermost-mobile"}, body["repositories"])
	assert.Equal(t, map[string]any{"contents": "write", "workflows": "write"}, body["permissions"])
}

func TestLoadIdentities(t *testing.T) {
	httpmock.Activate()
	defer httpmock.DeactivateAndReset()
	registerInstallationTokens(t)
	httpmock.RegisterResponder("GET", "https://api.github.com/app",
		httpmock.NewJsonResponderOrPanic(http.StatusOK, map[string]any{"slug": "mattermod"}))
	httpmock.RegisterRegexpResponder("GET", regexp.MustCompile(`^https://api\.github\.com/users/mattermod(\[|%5B)bot(\]|%5D)$`),
		httpmock.NewJsonResponderOrPanic(http.StatusOK, map[string]any{"login": "mattermod[bot]", "id": 42}))

	apps, err := newGithubApps([]*GithubApp{
		{Owner: "mattermost", ClientID: "Iv1.test", InstallationID: 10, PrivateKey: pkcs1PEM(generateTestKey(t))},
	}, "mattermost", http.DefaultTransport)
	require.NoError(t, err)
	require.NoError(t, apps.loadIdentities(context.Background()))

	inst, err := apps.installation("mattermost")
	require.NoError(t, err)
	assert.Equal(t, "mattermod[bot]", inst.botLogin)
	assert.Equal(t, "42+mattermod[bot]@users.noreply.github.com", inst.botEmail)
	assert.True(t, apps.isBot("Mattermod[bot]"))
	assert.False(t, apps.isBot("mattermod"))
	assert.Equal(t, []string{"mattermod[bot]"}, apps.botLogins())
}

func TestServerTreatsAppBotLikeMattermostBuild(t *testing.T) {
	s := &Server{Config: &Config{}, githubApps: newTestGithubApps("mattermost", "mattermod[bot]")}
	assert.True(t, s.IsOrgMember("mattermod[bot]"))
	assert.True(t, s.IsBotUserFromCLAExclusionsList("mattermod[bot]"))
	assert.True(t, s.IsInBotBlockList("mattermod[bot]"), "the App's own comments must not run slash commands")
	assert.False(t, s.IsOrgMember("someone"))

	var nilApps *githubApps
	assert.False(t, nilApps.isBot("mattermod[bot]"))
	assert.Nil(t, nilApps.botLogins())
}
