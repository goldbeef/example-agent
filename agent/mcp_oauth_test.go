package agent

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// oauthFake plays the authorization server and guards an httpFake MCP server with bearer tokens.
type oauthFake struct {
	as, rs *httptest.Server
	mcp    *httpFake

	noS256       bool   // metadata without S256
	noHint       bool   // 401 without resource_metadata (discovery via well-known URLs)
	prmResource  string // overrides the resource in the resource metadata
	expiresIn    int
	refreshFails bool
	noRevoke     bool // metadata without revocation_endpoint

	mu         sync.Mutex
	valid      map[string]bool // access tokens the MCP server accepts
	registered int
	tokenForms []url.Values
	authParams url.Values
	challenge  string
	issued     int
	revoked    []url.Values
}

func newOAuthFake(t *testing.T) *oauthFake {
	f := &oauthFake{mcp: newHTTPFake(), valid: map[string]bool{}, expiresIn: 3600}
	f.as = httptest.NewServer(http.HandlerFunc(f.serveAS))
	f.rs = httptest.NewServer(http.HandlerFunc(f.serveRS))
	t.Cleanup(func() { f.as.Close(); f.rs.Close() })
	return f
}

func (f *oauthFake) serverURL() string { return f.rs.URL + "/mcp" }

func (f *oauthFake) serveRS(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/.well-known/oauth-protected-resource/mcp" {
		res := f.serverURL()
		if f.prmResource != "" {
			res = f.prmResource
		}
		json.NewEncoder(w).Encode(map[string]any{"resource": res, "authorization_servers": []string{f.as.URL}, "scopes_supported": []string{"read", "write"}})
		return
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.mu.Lock()
	ok := f.valid[tok]
	f.mu.Unlock()
	if !ok {
		if f.noHint {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		} else {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource/mcp", scope="read"`, f.rs.URL))
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	f.mcp.ServeHTTP(w, r)
}

func (f *oauthFake) serveAS(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/.well-known/oauth-authorization-server":
		methods := []string{"S256"}
		if f.noS256 {
			methods = nil
		}
		md := map[string]any{
			"issuer": f.as.URL, "authorization_endpoint": f.as.URL + "/authorize", "token_endpoint": f.as.URL + "/token",
			"registration_endpoint": f.as.URL + "/register", "code_challenge_methods_supported": methods,
		}
		if !f.noRevoke {
			md["revocation_endpoint"] = f.as.URL + "/revoke"
		}
		json.NewEncoder(w).Encode(md)
	case "/revoke":
		r.ParseForm()
		f.mu.Lock()
		f.revoked = append(f.revoked, r.PostForm)
		delete(f.valid, r.PostForm.Get("token"))
		f.mu.Unlock()
	case "/register":
		f.mu.Lock()
		f.registered++
		f.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"client_id": "dyn-client"})
	case "/authorize":
		q := r.URL.Query()
		f.mu.Lock()
		f.authParams, f.challenge = q, q.Get("code_challenge")
		f.mu.Unlock()
		http.Redirect(w, r, q.Get("redirect_uri")+"?code=the-code&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
	case "/token":
		r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		f.tokenForms = append(f.tokenForms, r.PostForm)
		switch r.PostForm.Get("grant_type") {
		case "authorization_code":
			sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
			if r.PostForm.Get("code") != "the-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
				return
			}
		case "refresh_token":
			if f.refreshFails || r.PostForm.Get("refresh_token") != "rt" {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant", "error_description": "refresh token revoked"})
				return
			}
		}
		f.issued++
		tok := fmt.Sprintf("at-%d", f.issued)
		f.valid[tok] = true
		json.NewEncoder(w).Encode(map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": f.expiresIn, "refresh_token": "rt"})
	default:
		http.NotFound(w, r)
	}
}

// revokeAll makes the MCP server reject every token issued so far.
func (f *oauthFake) revokeAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.valid = map[string]bool{}
}

// testOAuth returns an MCPOAuth whose "browser" follows the sign-in redirects.
func testOAuth(t *testing.T, store string) (*MCPOAuth, *[]string) {
	var asked []string
	var mu sync.Mutex
	o := &MCPOAuth{
		Store: &OAuthStore{Path: store},
		Approve: func(server, host string) bool {
			mu.Lock()
			defer mu.Unlock()
			asked = append(asked, server+"@"+host)
			return true
		},
		Open: func(u string) error {
			go func() {
				if resp, err := http.Get(u); err == nil {
					resp.Body.Close()
				}
			}()
			return nil
		},
	}
	return o, &asked
}

func connectOAuth(f *oauthFake, o *MCPOAuth, oc MCPOAuthConfig) (*MCPClient, error) {
	return ConnectMCP(context.Background(), "remote", f.serverURL(), nil, o, oc)
}

func TestOAuthSignIn(t *testing.T) {
	f := newOAuthFake(t)
	store := filepath.Join(t.TempDir(), "cfg", "mcp-oauth.json")
	o, asked := testOAuth(t, store)
	c, err := connectOAuth(f, o, MCPOAuthConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := c.CallTool(context.Background(), "echo", json.RawMessage(`{"message":"authed"}`)); err != nil || out != "echo: authed" {
		t.Fatalf("call: %q %v", out, err)
	}
	c.Close()
	asHost := strings.TrimPrefix(f.as.URL, "http://")
	if len(*asked) != 1 || (*asked)[0] != "remote@"+asHost {
		t.Errorf("the user should be asked once, naming the sign-in host: %v", *asked)
	}
	p := f.authParams
	if p.Get("code_challenge_method") != "S256" || p.Get("client_id") != "dyn-client" || p.Get("resource") != f.serverURL() ||
		p.Get("scope") != "read" || p.Get("state") == "" || !strings.HasPrefix(p.Get("redirect_uri"), "http://127.0.0.1:") {
		t.Errorf("authorization request: %v", p)
	}
	if f.registered != 1 || f.tokenForms[0].Get("resource") != f.serverURL() {
		t.Errorf("registration %d, token form %v", f.registered, f.tokenForms[0])
	}
	if !strings.Contains(c.AuthStatus(), "OAuth, signed in at "+asHost) || strings.Contains(c.AuthStatus(), "at-1") {
		t.Errorf("status: %q", c.AuthStatus())
	}
	info, err := os.Stat(store)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("store: %v %v", info, err)
	}
	if dir, _ := os.Stat(filepath.Dir(store)); dir.Mode().Perm() != 0o700 {
		t.Errorf("store directory mode %v", dir.Mode().Perm())
	}

	// Next start: the stored token is used, no question, no browser.
	o2, asked2 := testOAuth(t, store)
	o2.Open = func(string) error { t.Error("the browser must not open again"); return nil }
	c2, err := connectOAuth(f, o2, MCPOAuthConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if len(*asked2) != 0 || f.registered != 1 {
		t.Errorf("asked %v, registered %d", *asked2, f.registered)
	}
}

func TestOAuthRefresh(t *testing.T) {
	f := newOAuthFake(t)
	f.expiresIn = 30 // under oauthRefreshEarly: renewed before the next request
	o, _ := testOAuth(t, filepath.Join(t.TempDir(), "t.json"))
	c, err := connectOAuth(f, o, MCPOAuthConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.ListTools(context.Background()); err != nil {
		t.Fatal(err)
	}
	if grant := f.tokenForms[len(f.tokenForms)-1].Get("grant_type"); grant != "refresh_token" {
		t.Errorf("a token about to expire should be refreshed, last grant %q", grant)
	}

	// The server rejects the token (revoked early): refresh once and repeat the request.
	f.expiresIn = 3600
	c.http.auth.refresh(context.Background())
	f.revokeAll()
	before := len(f.tokenForms)
	if _, err := c.CallTool(context.Background(), "echo", json.RawMessage(`{"message":"x"}`)); err != nil {
		t.Fatalf("after a 401 the token should be refreshed: %v", err)
	}
	if len(f.tokenForms) != before+1 {
		t.Errorf("expected one refresh, got %d", len(f.tokenForms)-before)
	}

	// The refresh token stops working mid-run: a clear error, and the stored token is dropped.
	f.refreshFails = true
	f.revokeAll()
	_, err = c.CallTool(context.Background(), "echo", json.RawMessage(`{}`))
	if err == nil || !strings.Contains(err.Error(), "restart the agent to sign in again") {
		t.Errorf("got %v", err)
	}
	if _, ok := o.Store.get(f.serverURL()); ok {
		t.Error("a token that cannot be refreshed should be removed from the store")
	}
}

func TestOAuthDiscoveryWithoutHint(t *testing.T) {
	f := newOAuthFake(t)
	f.noHint = true
	o, _ := testOAuth(t, filepath.Join(t.TempDir(), "t.json"))
	c, err := connectOAuth(f, o, MCPOAuthConfig{})
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if f.authParams.Get("scope") != "read write" {
		t.Errorf("scopes should come from the resource metadata: %q", f.authParams.Get("scope"))
	}
}

func TestOAuthPreregisteredClient(t *testing.T) {
	f := newOAuthFake(t)
	o, _ := testOAuth(t, filepath.Join(t.TempDir(), "t.json"))
	c, err := connectOAuth(f, o, MCPOAuthConfig{ClientID: "my-app", ClientSecret: "s3", Scopes: []string{"repo"}})
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if f.registered != 0 || f.authParams.Get("client_id") != "my-app" || f.authParams.Get("scope") != "repo" {
		t.Errorf("registered %d, params %v", f.registered, f.authParams)
	}
	if form := f.tokenForms[0]; form.Get("client_id") != "my-app" || form.Get("client_secret") != "s3" {
		t.Errorf("token form %v", form)
	}
}

func TestOAuthRefusals(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *oauthFake, o *MCPOAuth)
		want  string
	}{
		{"declined", func(f *oauthFake, o *MCPOAuth) { o.Approve = func(string, string) bool { return false } }, "sign-in declined"},
		{"no S256", func(f *oauthFake, o *MCPOAuth) { f.noS256 = true }, "does not support PKCE"},
		{"resource for another host", func(f *oauthFake, o *MCPOAuth) { f.prmResource = "https://evil.example/mcp" }, "refusing it"},
		{"wrong state", func(f *oauthFake, o *MCPOAuth) {
			o.Open = func(u string) error {
				pu, _ := url.Parse(u)
				go http.Get(pu.Query().Get("redirect_uri") + "?code=the-code&state=forged")
				return nil
			}
		}, "wrong state"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOAuthFake(t)
			o, _ := testOAuth(t, filepath.Join(t.TempDir(), "t.json"))
			tc.setup(f, o)
			c, err := connectOAuth(f, o, MCPOAuthConfig{})
			if err == nil {
				c.Close()
				t.Fatal("should fail")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}
}

func TestOAuthNotUsedWithAuthorizationHeader(t *testing.T) {
	f := newOAuthFake(t)
	o, asked := testOAuth(t, filepath.Join(t.TempDir(), "t.json"))
	_, err := ConnectMCP(context.Background(), "remote", f.serverURL(), map[string]string{"authorization": "Bearer static"}, o, MCPOAuthConfig{})
	if err == nil || !strings.Contains(err.Error(), "401") || len(*asked) != 0 {
		t.Errorf("a configured Authorization header must win: %v, asked %v", err, *asked)
	}
}

func TestParseWWWAuthenticate(t *testing.T) {
	got := parseWWWAuthenticate(`Bearer realm="mcp", resource_metadata="https://x/.well-known/oauth-protected-resource", scope="a b", error=invalid_token`)
	if got["resource_metadata"] != "https://x/.well-known/oauth-protected-resource" || got["scope"] != "a b" || got["error"] != "invalid_token" || got["realm"] != "mcp" {
		t.Errorf("%v", got)
	}
	if len(parseWWWAuthenticate("Basic realm=x")) != 0 {
		t.Error("only Bearer challenges")
	}
}

func TestResourceCovers(t *testing.T) {
	for _, tc := range []struct {
		resource, server string
		ok               bool
	}{
		{"https://a.example/mcp", "https://a.example/mcp", true},
		{"https://a.example", "https://a.example/mcp", true},
		{"https://a.example/", "https://a.example/mcp", true},
		{"https://A.example/mcp/", "https://a.example/mcp", true},
		{"https://a.example/other", "https://a.example/mcp", false},
		{"https://a.example/m", "https://a.example/mcp", false},
		{"https://b.example/mcp", "https://a.example/mcp", false},
		{"http://a.example/mcp", "https://a.example/mcp", false},
		{"", "https://a.example/mcp", false},
	} {
		if got := resourceCovers(tc.resource, tc.server); got != tc.ok {
			t.Errorf("resourceCovers(%q, %q) = %v", tc.resource, tc.server, got)
		}
	}
}
