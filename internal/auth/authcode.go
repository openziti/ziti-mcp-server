package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/pkg/browser"

	"github.com/openziti/ziti-mcp-server/internal/store"
	"github.com/openziti/ziti-mcp-server/internal/terminal"
)

// DefaultAuthCodeRedirectURI is the loopback callback used by the ziti CLI for
// external JWT signer logins. It is the URI most likely to be registered on the
// IdP application already.
const DefaultAuthCodeRedirectURI = "http://localhost:20314/auth/callback"

const defaultAuthCodeTimeout = 5 * time.Minute

// AuthCodeConfig holds parameters for the authorization code flow with PKCE.
type AuthCodeConfig struct {
	IDPDomain   string
	ClientID    string
	Audience    string
	Scopes      string
	RedirectURI string

	// OpenBrowser opens the authorization URL. Defaults to the system browser.
	OpenBrowser func(url string) error
	// Timeout bounds the wait for the browser callback. Defaults to 5 minutes.
	Timeout time.Duration
}

// RequestAuthCodeAuthorization runs the OAuth 2.0 authorization code flow with
// PKCE (RFC 7636): it opens the browser, waits for the redirect on a loopback
// listener, exchanges the code and stores the tokens. Unlike the device flow,
// the sign-in happens in a single browser session, so Conditional Access
// policies that need a managed device can be satisfied.
func RequestAuthCodeAuthorization(s *store.Store, cfg AuthCodeConfig) error {
	slog.Debug("discovering OIDC endpoints for authorization code flow", "domain", cfg.IDPDomain)
	doc, err := FetchOIDCDiscoveryDocument(cfg.IDPDomain)
	if err != nil {
		return fmt.Errorf("OIDC discovery failed: %w", err)
	}
	if doc.AuthorizationEndpoint == "" {
		return fmt.Errorf("IdP %s does not publish an authorization endpoint", cfg.IDPDomain)
	}

	tr, err := authCodeFlow(cfg, doc.AuthorizationEndpoint, doc.TokenEndpoint)
	if err != nil {
		return err
	}
	if err := storeTokens(s, tr); err != nil {
		return fmt.Errorf("storing tokens: %w", err)
	}
	terminal.Success("Successfully authenticated!")
	return nil
}

type authCodeResult struct {
	code string
	err  error
}

func authCodeFlow(cfg AuthCodeConfig, authEndpoint, tokenEndpoint string) (*tokenResponse, error) {
	redirectURI := cfg.RedirectURI
	if redirectURI == "" {
		redirectURI = DefaultAuthCodeRedirectURI
	}
	redirect, err := url.Parse(redirectURI)
	if err != nil {
		return nil, fmt.Errorf("invalid redirect URI %q: %w", redirectURI, err)
	}
	if redirect.Scheme != "http" {
		return nil, fmt.Errorf("redirect URI %q must use http on a loopback address", redirectURI)
	}
	switch redirect.Hostname() {
	case "localhost", "127.0.0.1", "::1":
	default:
		return nil, fmt.Errorf("redirect URI %q must point to localhost, 127.0.0.1 or ::1", redirectURI)
	}
	port := redirect.Port()
	if port == "" {
		return nil, fmt.Errorf("redirect URI %q must include a port", redirectURI)
	}
	path := redirect.Path
	if path == "" {
		path = "/"
	}

	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		return nil, fmt.Errorf("cannot listen on port %s for the login callback (is another login, such as 'ziti edge login', still waiting?): %w", port, err)
	}

	verifier, err := randomURLString(32)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	state, err := randomURLString(16)
	if err != nil {
		_ = ln.Close()
		return nil, err
	}

	results := make(chan authCodeResult, 1)
	send := func(r authCodeResult) {
		select {
		case results <- r:
		default:
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			writeCallbackPage(w, http.StatusBadRequest, renderFailurePage("Authorization response", "invalid state parameter"))
			send(authCodeResult{err: fmt.Errorf("authorization response has an invalid state parameter")})
			return
		}
		if e := q.Get("error"); e != "" {
			detail := strings.TrimSpace(e + " - " + q.Get("error_description"))
			writeCallbackPage(w, http.StatusBadRequest, renderFailurePage("Authorization", detail))
			send(authCodeResult{err: fmt.Errorf("authorization failed: %s - %s", e, q.Get("error_description"))})
			return
		}
		code := q.Get("code")
		if code == "" {
			writeCallbackPage(w, http.StatusBadRequest, renderFailurePage("Authorization response", "no authorization code received"))
			send(authCodeResult{err: fmt.Errorf("authorization response has no code")})
			return
		}
		writeCallbackPage(w, http.StatusOK, callbackSuccessPage)
		send(authCodeResult{code: code})
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = server.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}()

	authURL, err := buildAuthURL(authEndpoint, cfg, redirectURI, state, pkceChallenge(verifier))
	if err != nil {
		return nil, err
	}

	terminal.Info("")
	terminal.Info("Open this URL to sign in: %s", authURL)
	terminal.Info("")

	open := cfg.OpenBrowser
	if open == nil {
		open = browser.OpenURL
	}
	if err := open(authURL); err != nil {
		slog.Debug("failed to open browser", "error", err)
	}

	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = defaultAuthCodeTimeout
	}
	terminal.Info("Waiting for authorization...")

	select {
	case res := <-results:
		if res.err != nil {
			return nil, res.err
		}
		return exchangeAuthCode(tokenEndpoint, cfg.ClientID, res.code, verifier, redirectURI)
	case <-time.After(timeout):
		return nil, fmt.Errorf("timed out after %s waiting for the browser sign-in", timeout)
	}
}

func buildAuthURL(authEndpoint string, cfg AuthCodeConfig, redirectURI, state, challenge string) (string, error) {
	u, err := url.Parse(authEndpoint)
	if err != nil {
		return "", fmt.Errorf("invalid authorization endpoint %q: %w", authEndpoint, err)
	}
	scope := cfg.Scopes
	if scope == "" {
		scope = "openid"
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", cfg.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", scope)
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	if cfg.Audience != "" {
		q.Set("audience", cfg.Audience)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func exchangeAuthCode(tokenEndpoint, clientID, code, verifier, redirectURI string) (*tokenResponse, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {redirectURI},
	}
	resp, err := http.PostForm(tokenEndpoint, form)
	if err != nil {
		return nil, fmt.Errorf("exchanging authorization code: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	var tr tokenResponse
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
		return nil, fmt.Errorf("decoding token response: %w", err)
	}
	if tr.Error != "" {
		return nil, fmt.Errorf("token error: %s - %s", tr.Error, tr.ErrorDescription)
	}
	if tr.AccessToken == "" {
		return nil, fmt.Errorf("token response has no access token")
	}
	return &tr, nil
}

// pkceChallenge returns the S256 code challenge for a verifier (RFC 7636 4.2).
func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func randomURLString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generating random value: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func writeCallbackPage(w http.ResponseWriter, status int, page string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(page))
}
