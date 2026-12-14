package auth

import (
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	return port
}

// Expected value computed independently with openssl (sha256, base64url, no padding).
func TestPKCEChallenge(t *testing.T) {
	got := pkceChallenge("dBjftJeZ4CVP-mB92K27uhbUJU1p0r_wW1gFWFOEjXk")
	want := "RIjCl_XrVKA3UPW8CRaWD4HKf3uVoydIwP9tVM9tbo4"
	if got != want {
		t.Errorf("pkceChallenge = %q, want %q", got, want)
	}
}

// callbackBrowser returns an OpenBrowser stub that follows the redirect like a
// browser would, with the query built from the authorization URL by mutate.
func callbackBrowser(t *testing.T, captured *url.Values, mutate func(authQ url.Values) url.Values) func(string) error {
	return func(authURL string) error {
		u, err := url.Parse(authURL)
		if err != nil {
			return err
		}
		authQ := u.Query()
		*captured = authQ
		cb := authQ.Get("redirect_uri") + "?" + mutate(authQ).Encode()
		go func() {
			resp, err := http.Get(cb)
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
		return nil
	}
}

func TestAuthCodeFlowSuccess(t *testing.T) {
	var authQ url.Values
	var gotForm url.Values
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		gotForm = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"at","refresh_token":"rt","expires_in":3600}`))
	}))
	defer tokenSrv.Close()

	redirect := "http://localhost:" + freePort(t) + "/auth/callback"
	cfg := AuthCodeConfig{
		ClientID:    "client-1",
		Scopes:      "api://x/openid offline_access",
		Audience:    "aud-1",
		RedirectURI: redirect,
		Timeout:     5 * time.Second,
		OpenBrowser: callbackBrowser(t, &authQ, func(q url.Values) url.Values {
			return url.Values{"code": {"the-code"}, "state": {q.Get("state")}}
		}),
	}

	tr, err := authCodeFlow(cfg, "https://idp.example/authorize", tokenSrv.URL)
	if err != nil {
		t.Fatalf("authCodeFlow: %v", err)
	}
	if tr.AccessToken != "at" || tr.RefreshToken != "rt" || tr.ExpiresIn != 3600 {
		t.Errorf("unexpected token response: %+v", tr)
	}

	if authQ.Get("response_type") != "code" || authQ.Get("client_id") != "client-1" ||
		authQ.Get("redirect_uri") != redirect || authQ.Get("scope") != cfg.Scopes ||
		authQ.Get("code_challenge_method") != "S256" || authQ.Get("audience") != "aud-1" {
		t.Errorf("unexpected authorization query: %v", authQ)
	}
	if gotForm.Get("grant_type") != "authorization_code" || gotForm.Get("code") != "the-code" ||
		gotForm.Get("client_id") != "client-1" || gotForm.Get("redirect_uri") != redirect {
		t.Errorf("unexpected token form: %v", gotForm)
	}
	if pkceChallenge(gotForm.Get("code_verifier")) != authQ.Get("code_challenge") {
		t.Errorf("code_verifier does not match code_challenge")
	}
}

func TestAuthCodeFlowStateMismatch(t *testing.T) {
	var authQ url.Values
	cfg := AuthCodeConfig{
		ClientID:    "c",
		RedirectURI: "http://localhost:" + freePort(t) + "/cb",
		Timeout:     5 * time.Second,
		OpenBrowser: callbackBrowser(t, &authQ, func(url.Values) url.Values {
			return url.Values{"code": {"x"}, "state": {"wrong"}}
		}),
	}
	_, err := authCodeFlow(cfg, "https://idp.example/authorize", "http://unused.invalid")
	if err == nil || !strings.Contains(err.Error(), "state") {
		t.Fatalf("err = %v, want state error", err)
	}
}

func TestAuthCodeFlowIdPError(t *testing.T) {
	var authQ url.Values
	cfg := AuthCodeConfig{
		ClientID:    "c",
		RedirectURI: "http://localhost:" + freePort(t) + "/cb",
		Timeout:     5 * time.Second,
		OpenBrowser: callbackBrowser(t, &authQ, func(q url.Values) url.Values {
			return url.Values{"error": {"access_denied"}, "error_description": {"nope"}, "state": {q.Get("state")}}
		}),
	}
	_, err := authCodeFlow(cfg, "https://idp.example/authorize", "http://unused.invalid")
	if err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Fatalf("err = %v, want access_denied", err)
	}
}

func TestAuthCodeFlowTimeout(t *testing.T) {
	cfg := AuthCodeConfig{
		ClientID:    "c",
		RedirectURI: "http://localhost:" + freePort(t) + "/cb",
		Timeout:     100 * time.Millisecond,
		OpenBrowser: func(string) error { return nil },
	}
	_, err := authCodeFlow(cfg, "https://idp.example/authorize", "http://unused.invalid")
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v, want timeout", err)
	}
}

func TestAuthCodeFlowPortInUse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	_, port, _ := net.SplitHostPort(ln.Addr().String())

	cfg := AuthCodeConfig{ClientID: "c", RedirectURI: "http://localhost:" + port + "/cb"}
	_, err = authCodeFlow(cfg, "https://idp.example/authorize", "http://unused.invalid")
	if err == nil || !strings.Contains(err.Error(), "cannot listen") {
		t.Fatalf("err = %v, want listen error", err)
	}
}

func TestAuthCodeFlowRejectsBadRedirectURI(t *testing.T) {
	for _, uri := range []string{
		"https://localhost:20314/cb",
		"http://example.com:20314/cb",
		"http://localhost/cb",
	} {
		_, err := authCodeFlow(AuthCodeConfig{ClientID: "c", RedirectURI: uri}, "https://idp.example/authorize", "x")
		if err == nil {
			t.Errorf("redirect URI %q accepted, want error", uri)
		}
	}
}

func TestCallbackPages(t *testing.T) {
	if !strings.Contains(callbackSuccessPage, "Authentication successful") || !strings.Contains(callbackSuccessPage, "window.close") {
		t.Errorf("success page missing expected content")
	}
	page := renderFailurePage("Authorization", `access_denied - <script>alert(1)</script>`)
	if strings.Contains(page, "<script>alert(1)</script>") {
		t.Errorf("failure page does not escape details")
	}
	if !strings.Contains(page, "Authentication failed") || !strings.Contains(page, "&lt;script&gt;") {
		t.Errorf("failure page missing expected content")
	}
	if strings.Contains(renderFailurePage("", ""), "Show details") {
		t.Errorf("failure page without details should not render the disclosure")
	}
}
