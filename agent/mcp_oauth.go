package agent

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Signing in to remote MCP servers with OAuth (authorization code + PKCE, dynamic client registration).
// See "Signing in to remote servers (OAuth)" in docs/implementation.md.

const (
	oauthSignInTimeout = 5 * time.Minute  // how long to wait for the browser
	oauthRefreshEarly  = 60 * time.Second // refresh this long before the token expires
	oauthMaxDoc        = 1 << 20          // largest metadata or token response we read
)

// MCPOAuthConfig is the optional "oauth" entry of a remote server in mcp.json, for an app you
// registered yourself (servers without dynamic registration).
type MCPOAuthConfig struct {
	ClientID     string   `json:"client_id"`
	ClientSecret string   `json:"client_secret"` // ${VAR} allowed
	Scopes       []string `json:"scopes"`
	CallbackPort int      `json:"callback_port"` // 0: any free port
}

// MCPOAuth is what signing in needs from the outside world: where tokens are kept, and how to ask
// the user and open a browser. One value is shared by all servers, so sign-ins happen one at a time.
type MCPOAuth struct {
	Store *OAuthStore
	// Approve asks the user whether to sign in to server at signInHost. false leaves the server out.
	Approve func(server, signInHost string) bool
	// Open opens url in a browser. An error is not fatal: the URL is also shown by Notify.
	Open func(url string) error
	// Notify shows a message to the user (the sign-in URL, waiting, done).
	Notify func(msg string)

	client *http.Client // for tests; nil means a client that does not follow redirects
	mu     sync.Mutex   // one sign-in at a time
}

func (o *MCPOAuth) httpClient() *http.Client {
	if o.client != nil {
		return o.client
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	return &http.Client{Transport: tr, Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (o *MCPOAuth) notify(format string, args ...any) {
	if o.Notify != nil {
		o.Notify(fmt.Sprintf(format, args...))
	}
}

// oauthEntry is what is stored per server URL.
type oauthEntry struct {
	Issuer        string    `json:"issuer"`
	TokenEndpoint string    `json:"token_endpoint"`
	ClientID      string    `json:"client_id"`
	ClientSecret  string    `json:"client_secret,omitempty"`
	AuthMethod    string    `json:"token_endpoint_auth_method,omitempty"`
	Resource      string    `json:"resource"`
	AccessToken   string    `json:"access_token"`
	RefreshToken  string    `json:"refresh_token,omitempty"`
	Expiry        time.Time `json:"expiry,omitzero"`
	Scope         string    `json:"scope,omitempty"`
}

// OAuthStore keeps tokens in a JSON file outside the workspace (0600 in a 0700 directory).
type OAuthStore struct {
	Path string
	mu   sync.Mutex
}

// DefaultOAuthStorePath is example-agent/mcp-oauth.json in the user's config directory.
func DefaultOAuthStorePath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "example-agent", "mcp-oauth.json"), nil
}

func (s *OAuthStore) load() (map[string]oauthEntry, error) {
	m := map[string]oauthEntry{}
	data, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", s.Path, err)
	}
	return m, nil
}

func (s *OAuthStore) get(server string) (oauthEntry, bool) {
	if s == nil {
		return oauthEntry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load()
	if err != nil {
		return oauthEntry{}, false
	}
	e, ok := m[server]
	return e, ok && e.AccessToken != ""
}

// put saves (or, with an empty entry, removes) a server's entry. The file is replaced atomically.
func (s *OAuthStore) put(server string, e oauthEntry) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load()
	if err != nil {
		m = map[string]oauthEntry{} // a broken file is replaced rather than blocking sign-in
	}
	if e.AccessToken == "" {
		delete(m, server)
	} else {
		m[server] = e
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.Path), ".mcp-oauth-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.Path)
}

// oauthSession is the sign-in state of one remote server.
type oauthSession struct {
	o      *MCPOAuth
	name   string // the server's name in mcp.json
	server string // its URL, the key in the store
	conf   MCPOAuthConfig

	mu        sync.Mutex
	entry     oauthEntry
	has       bool
	loggedOut bool // signed out with /logout: no new sign-in until the agent restarts
}

func newOAuthSession(o *MCPOAuth, name, server string, conf MCPOAuthConfig) *oauthSession {
	s := &oauthSession{o: o, name: name, server: server, conf: conf}
	s.entry, s.has = o.Store.get(server)
	return s
}

// status describes the sign-in for -mcp, without the token.
func (s *oauthSession) status() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.has {
		return "OAuth, not signed in"
	}
	out := "OAuth, signed in at " + hostOf(s.entry.Issuer)
	if !s.entry.Expiry.IsZero() {
		if d := time.Until(s.entry.Expiry).Round(time.Minute); d > 0 {
			out += fmt.Sprintf(" (token valid for %v", d)
		} else {
			out += " (token expired"
		}
		if s.entry.RefreshToken != "" {
			out += ", renewed automatically"
		}
		out += ")"
	}
	return out
}

// logout forgets the token here and in the store, and revokes it at the authorization server when
// that is possible. The result says what happened, for the user; it never contains a token.
func (s *oauthSession) logout(ctx context.Context) (string, error) {
	s.mu.Lock()
	e, has := s.entry, s.has
	s.has, s.loggedOut = false, true
	s.entry = oauthEntry{}
	s.mu.Unlock()
	if !has {
		return "", fmt.Errorf("not signed in to %s", s.name)
	}
	if err := s.o.Store.put(s.server, oauthEntry{}); err != nil {
		return "", fmt.Errorf("removing the token from %s: %w", s.o.Store.Path, err)
	}
	return s.o.revoke(ctx, e), nil
}

// revoke revokes the refresh token, then the access token (RFC 7009). It returns a note for the
// user: revoked, or why the token stays valid at the server.
func (o *MCPOAuth) revoke(ctx context.Context, e oauthEntry) string {
	host := hostOf(e.Issuer)
	until := "until it expires"
	if !e.Expiry.IsZero() {
		until = "until it expires (" + e.Expiry.Local().Format("2006-01-02 15:04") + ")"
	}
	as, err := o.serverMetadata(ctx, e.Issuer)
	if err != nil {
		return fmt.Sprintf("could not revoke it at %s (%v); the token stays valid there %s", host, err, until)
	}
	if as.RevocationEndpoint == "" {
		return fmt.Sprintf("%s offers no way to revoke tokens; the token stays valid there %s", host, until)
	}
	if err := checkMCPURL(as.RevocationEndpoint); err != nil {
		return fmt.Sprintf("not revoked: revocation endpoint: %v; the token stays valid at %s %s", err, host, until)
	}
	tokens := []struct{ value, hint string }{{e.RefreshToken, "refresh_token"}, {e.AccessToken, "access_token"}}
	for _, t := range tokens {
		if t.value == "" {
			continue
		}
		if err := o.revokeOne(ctx, as.RevocationEndpoint, e, t.value, t.hint); err != nil {
			return fmt.Sprintf("revoking it at %s failed (%v); the token may stay valid there %s", host, err, until)
		}
	}
	return "revoked at " + host
}

func (o *MCPOAuth) revokeOne(ctx context.Context, endpoint string, e oauthEntry, token, hint string) error {
	form := url.Values{"token": {token}, "token_type_hint": {hint}, "client_id": {e.ClientID}}
	if e.ClientSecret != "" && e.AuthMethod != "client_secret_basic" {
		form.Set("client_secret", e.ClientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if e.ClientSecret != "" && e.AuthMethod == "client_secret_basic" {
		req.SetBasicAuth(url.QueryEscape(e.ClientID), url.QueryEscape(e.ClientSecret))
	}
	resp, err := o.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK { // RFC 7009: 200 also for tokens that were already invalid
		return errors.New(resp.Status)
	}
	return nil
}

// token returns the access token to send, refreshing it first when it is about to expire.
func (s *oauthSession) token(ctx context.Context) string {
	s.mu.Lock()
	e, has := s.entry, s.has
	s.mu.Unlock()
	if !has {
		return ""
	}
	if !e.Expiry.IsZero() && time.Until(e.Expiry) < oauthRefreshEarly && e.RefreshToken != "" {
		if err := s.refresh(ctx); err == nil {
			s.mu.Lock()
			e = s.entry
			s.mu.Unlock()
		}
	}
	return e.AccessToken
}

// refresh uses the refresh token. On failure the stored token is dropped, so the next start signs in again.
func (s *oauthSession) refresh(ctx context.Context) error {
	s.mu.Lock()
	e, has := s.entry, s.has
	s.mu.Unlock()
	if !has || e.RefreshToken == "" {
		return errors.New("no refresh token")
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {e.RefreshToken}, "resource": {e.Resource}}
	tok, err := s.o.tokenRequest(ctx, e, form)
	if err != nil {
		s.mu.Lock()
		s.has = false
		s.entry.AccessToken = ""
		s.mu.Unlock()
		_ = s.o.Store.put(s.server, oauthEntry{})
		return err
	}
	e.AccessToken, e.Expiry = tok.AccessToken, tok.expiry()
	if tok.RefreshToken != "" { // rotated
		e.RefreshToken = tok.RefreshToken
	}
	s.mu.Lock()
	s.entry, s.has = e, true
	s.mu.Unlock()
	return s.o.Store.put(s.server, e)
}

// errSignIn means the server wants a token we don't have (or that no longer works).
type errSignIn struct{ wwwAuth string }

func (e *errSignIn) Error() string { return "the server requires signing in" }

// signIn runs the whole flow: discovery, registration, browser, token. wwwAuth is the 401's
// WWW-Authenticate header.
func (s *oauthSession) signIn(ctx context.Context, wwwAuth string) error {
	o := s.o
	o.mu.Lock()
	defer o.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, oauthSignInTimeout)
	defer cancel()

	challenge := parseWWWAuthenticate(wwwAuth)
	prm, err := o.resourceMetadata(ctx, s.server, challenge["resource_metadata"])
	if err != nil {
		return err
	}
	resource := canonicalResource(s.server)
	issuer := originOf(s.server) // servers written for 2025-03-26 have no resource metadata
	var scopes []string
	if prm != nil {
		resource = prm.Resource
		if len(prm.AuthorizationServers) == 0 {
			return errors.New("the server's resource metadata names no authorization server")
		}
		issuer = prm.AuthorizationServers[0]
		scopes = prm.ScopesSupported
	}
	if sc := challenge["scope"]; sc != "" {
		scopes = strings.Fields(sc)
	}
	if len(s.conf.Scopes) > 0 {
		scopes = s.conf.Scopes
	}
	as, err := o.serverMetadata(ctx, issuer)
	if err != nil {
		return err
	}

	if o.Approve == nil || !o.Approve(s.name, hostOf(as.AuthorizationEndpoint)) {
		return errors.New("sign-in declined")
	}

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s.conf.CallbackPort))
	if err != nil {
		return fmt.Errorf("cannot listen for the sign-in callback: %w", err)
	}
	defer ln.Close()
	redirect := fmt.Sprintf("http://127.0.0.1:%d/callback", ln.Addr().(*net.TCPAddr).Port)

	e := oauthEntry{Issuer: as.Issuer, TokenEndpoint: as.TokenEndpoint, Resource: resource}
	switch {
	case s.conf.ClientID != "":
		e.ClientID, e.ClientSecret = s.conf.ClientID, s.conf.ClientSecret
		if e.ClientSecret != "" && slices.Equal(as.TokenAuthMethods, []string{"client_secret_basic"}) {
			e.AuthMethod = "client_secret_basic"
		}
	case as.RegistrationEndpoint != "":
		if e.ClientID, e.ClientSecret, e.AuthMethod, err = o.register(ctx, as.RegistrationEndpoint, redirect); err != nil {
			return err
		}
	default:
		return fmt.Errorf("the authorization server %s does not allow automatic registration; register an OAuth app there and put its client_id in \"oauth\" in %s", hostOf(as.Issuer), MCPConfigFile)
	}

	verifier := randomString(32)
	state := randomString(16)
	sum := sha256.Sum256([]byte(verifier))
	authURL, err := url.Parse(as.AuthorizationEndpoint)
	if err != nil {
		return err
	}
	q := authURL.Query()
	q.Set("response_type", "code")
	q.Set("client_id", e.ClientID)
	q.Set("redirect_uri", redirect)
	q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	q.Set("resource", resource)
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	authURL.RawQuery = q.Encode()

	o.notify("Opening the browser to sign in to %s. If it does not open, visit:\n    %s\n  Waiting for the sign-in (up to %v)…", s.name, authURL, oauthSignInTimeout)
	if o.Open != nil {
		_ = o.Open(authURL.String())
	}
	code, err := waitForCallback(ctx, ln, state)
	if err != nil {
		return err
	}
	tok, err := o.tokenRequest(ctx, e, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect},
		"code_verifier": {verifier}, "resource": {resource},
	})
	if err != nil {
		return err
	}
	e.AccessToken, e.RefreshToken, e.Expiry, e.Scope = tok.AccessToken, tok.RefreshToken, tok.expiry(), tok.Scope
	s.mu.Lock()
	s.entry, s.has = e, true
	s.mu.Unlock()
	if err := o.Store.put(s.server, e); err != nil {
		o.notify("Signed in to %s, but the token could not be saved (%v); you will be asked again next time", s.name, err)
		return nil
	}
	o.notify("Signed in to %s", s.name)
	return nil
}

// waitForCallback serves one request on /callback and returns the code.
func waitForCallback(ctx context.Context, ln net.Listener, state string) (string, error) {
	type result struct {
		code string
		err  error
	}
	done := make(chan result, 1)
	var once sync.Once
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		var res result
		switch {
		case q.Get("state") != state:
			res.err = errors.New("the sign-in callback had the wrong state; ignoring it")
		case q.Get("error") != "":
			res.err = fmt.Errorf("sign-in failed: %s %s", q.Get("error"), q.Get("error_description"))
		case q.Get("code") == "":
			res.err = errors.New("the sign-in callback had no code")
		default:
			res.code = q.Get("code")
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if res.err != nil {
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, "<html><body><h3>Sign-in failed.</h3><p>See the terminal.</p></body></html>")
		} else {
			fmt.Fprint(w, "<html><body><h3>Signed in.</h3><p>You can close this tab and go back to example-agent.</p></body></html>")
		}
		once.Do(func() { done <- res })
	})}
	go srv.Serve(ln)
	defer srv.Close()
	select {
	case res := <-done:
		return res.code, res.err
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "", errors.New("no sign-in within " + oauthSignInTimeout.String())
		}
		return "", ctx.Err()
	}
}

// protectedResource is RFC 9728 metadata.
type protectedResource struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
}

// resourceMetadata finds the server's protected resource metadata: from the 401's hint, else from
// the well-known URLs. nil (no error) means the server has none.
func (o *MCPOAuth) resourceMetadata(ctx context.Context, server, hint string) (*protectedResource, error) {
	u, err := url.Parse(server)
	if err != nil {
		return nil, err
	}
	var candidates []string
	if hint != "" {
		candidates = append(candidates, hint)
	}
	if p := strings.TrimSuffix(u.EscapedPath(), "/"); p != "" {
		candidates = append(candidates, originOf(server)+"/.well-known/oauth-protected-resource"+p)
	}
	candidates = append(candidates, originOf(server)+"/.well-known/oauth-protected-resource")
	for _, c := range candidates {
		var prm protectedResource
		found, err := o.getJSON(ctx, c, &prm)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		if !resourceCovers(prm.Resource, server) {
			return nil, fmt.Errorf("the resource metadata at %s is for %q, not for %s; refusing it", c, prm.Resource, server)
		}
		return &prm, nil
	}
	return nil, nil
}

// asMetadata is RFC 8414 (or OpenID Connect discovery) metadata.
type asMetadata struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	RegistrationEndpoint  string   `json:"registration_endpoint"`
	RevocationEndpoint    string   `json:"revocation_endpoint"`
	CodeChallengeMethods  []string `json:"code_challenge_methods_supported"`
	TokenAuthMethods      []string `json:"token_endpoint_auth_methods_supported"`
}

// serverMetadata finds and checks the authorization server's metadata.
func (o *MCPOAuth) serverMetadata(ctx context.Context, issuer string) (*asMetadata, error) {
	if err := checkMCPURL(issuer); err != nil {
		return nil, fmt.Errorf("authorization server: %w", err)
	}
	u, _ := url.Parse(issuer)
	origin := originOf(issuer)
	var candidates []string
	if p := strings.TrimSuffix(u.EscapedPath(), "/"); p != "" {
		candidates = []string{
			origin + "/.well-known/oauth-authorization-server" + p,
			origin + "/.well-known/openid-configuration" + p,
			origin + p + "/.well-known/openid-configuration",
		}
	} else {
		candidates = []string{origin + "/.well-known/oauth-authorization-server", origin + "/.well-known/openid-configuration"}
	}
	for _, c := range candidates {
		var as asMetadata
		found, err := o.getJSON(ctx, c, &as)
		if err != nil {
			return nil, err
		}
		if !found {
			continue
		}
		if strings.TrimSuffix(as.Issuer, "/") != strings.TrimSuffix(issuer, "/") {
			return nil, fmt.Errorf("the authorization server metadata at %s names issuer %q, not %s; refusing it", c, as.Issuer, issuer)
		}
		if !slices.Contains(as.CodeChallengeMethods, "S256") {
			return nil, fmt.Errorf("the authorization server %s does not support PKCE (S256), which is required", hostOf(issuer))
		}
		if as.AuthorizationEndpoint == "" || as.TokenEndpoint == "" {
			return nil, fmt.Errorf("the authorization server metadata at %s lacks the authorization or token endpoint", c)
		}
		for _, ep := range []string{as.AuthorizationEndpoint, as.TokenEndpoint, as.RegistrationEndpoint} {
			if ep == "" {
				continue // registration is optional
			}
			if err := checkMCPURL(ep); err != nil {
				return nil, fmt.Errorf("authorization server endpoint: %w", err)
			}
		}
		return &as, nil
	}
	return nil, fmt.Errorf("the server requires authorization, but no OAuth metadata was found for %s; if it takes a token instead, put it in \"headers\" in %s", issuer, MCPConfigFile)
}

// getJSON fetches a metadata document. found is false for 404 (try the next candidate).
func (o *MCPOAuth) getJSON(ctx context.Context, u string, v any) (found bool, err error) {
	if err := checkMCPURL(u); err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("MCP-Protocol-Version", mcpProtocolVersion)
	resp, err := o.httpClient().Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusUnauthorized {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, oauthMaxDoc))
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return false, fmt.Errorf("GET %s: %w", u, err)
	}
	return true, nil
}

// register does dynamic client registration (RFC 7591) as a public client.
func (o *MCPOAuth) register(ctx context.Context, endpoint, redirect string) (id, secret, method string, err error) {
	body, _ := json.Marshal(map[string]any{
		"client_name":                "example-agent",
		"redirect_uris":              []string{redirect},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(body)))
	if err != nil {
		return "", "", "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := o.httpClient().Do(req)
	if err != nil {
		return "", "", "", fmt.Errorf("client registration: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, oauthMaxDoc))
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return "", "", "", fmt.Errorf("client registration: %s: %s", resp.Status, clip(strings.TrimSpace(string(data))))
	}
	var res struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		AuthMethod   string `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(data, &res); err != nil || res.ClientID == "" {
		return "", "", "", fmt.Errorf("client registration: bad response %s", clip(string(data)))
	}
	return res.ClientID, res.ClientSecret, res.AuthMethod, nil
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope"`
	Error        string `json:"error"`
	ErrorDesc    string `json:"error_description"`
}

func (t tokenResponse) expiry() time.Time {
	if t.ExpiresIn <= 0 {
		return time.Time{}
	}
	return time.Now().Add(time.Duration(t.ExpiresIn) * time.Second)
}

// tokenRequest posts to the token endpoint, with the client's credentials.
func (o *MCPOAuth) tokenRequest(ctx context.Context, e oauthEntry, form url.Values) (tokenResponse, error) {
	var tok tokenResponse
	form.Set("client_id", e.ClientID)
	if e.ClientSecret != "" && e.AuthMethod != "client_secret_basic" {
		form.Set("client_secret", e.ClientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return tok, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if e.ClientSecret != "" && e.AuthMethod == "client_secret_basic" {
		req.SetBasicAuth(url.QueryEscape(e.ClientID), url.QueryEscape(e.ClientSecret))
	}
	resp, err := o.httpClient().Do(req)
	if err != nil {
		return tok, fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, oauthMaxDoc))
	_ = json.Unmarshal(data, &tok)
	switch {
	case tok.Error != "":
		return tok, fmt.Errorf("token request: %s %s", tok.Error, tok.ErrorDesc)
	case resp.StatusCode != http.StatusOK:
		return tok, fmt.Errorf("token request: %s", resp.Status)
	case tok.AccessToken == "":
		return tok, errors.New("token request: no access_token in the response")
	case tok.TokenType != "" && !strings.EqualFold(tok.TokenType, "bearer"):
		return tok, fmt.Errorf("token request: unsupported token type %q", tok.TokenType)
	}
	return tok, nil
}

// parseWWWAuthenticate reads the parameters of a Bearer challenge: key="value" or key=value.
func parseWWWAuthenticate(h string) map[string]string {
	out := map[string]string{}
	i := strings.Index(strings.ToLower(h), "bearer")
	if i < 0 {
		return out
	}
	rest := h[i+len("bearer"):]
	for rest != "" {
		rest = strings.TrimLeft(rest, " ,")
		eq := strings.Index(rest, "=")
		if eq <= 0 {
			break
		}
		key := strings.ToLower(strings.TrimSpace(rest[:eq]))
		rest = rest[eq+1:]
		var val string
		if strings.HasPrefix(rest, `"`) {
			end := strings.Index(rest[1:], `"`)
			if end < 0 {
				break
			}
			val, rest = rest[1:end+1], rest[end+2:]
		} else {
			end := strings.IndexAny(rest, ", ")
			if end < 0 {
				end = len(rest)
			}
			val, rest = rest[:end], rest[end:]
		}
		out[key] = val
	}
	return out
}

// resourceCovers reports whether the resource identifier is the server URL or a parent of it, on the same origin.
func resourceCovers(resource, server string) bool {
	r, err1 := url.Parse(resource)
	s, err2 := url.Parse(server)
	if err1 != nil || err2 != nil || resource == "" {
		return false
	}
	if !strings.EqualFold(r.Scheme, s.Scheme) || !strings.EqualFold(r.Host, s.Host) {
		return false
	}
	rp := strings.TrimSuffix(r.Path, "/")
	sp := strings.TrimSuffix(s.Path, "/")
	return rp == "" || sp == rp || strings.HasPrefix(sp, rp+"/")
}

// canonicalResource is the server URL with lower-case scheme and host and no fragment (RFC 8707).
func canonicalResource(server string) string {
	u, err := url.Parse(server)
	if err != nil {
		return server
	}
	u.Scheme, u.Host, u.Fragment = strings.ToLower(u.Scheme), strings.ToLower(u.Host), ""
	return u.String()
}

func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	return u.Scheme + "://" + u.Host
}

func hostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	return u.Host
}

// randomString returns n random bytes, base64url-encoded (PKCE verifier, state).
func randomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand does not fail on supported platforms
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// hasAuthorization reports whether the configured headers already authenticate.
func hasAuthorization(headers map[string]string) bool {
	for k := range headers {
		if strings.EqualFold(k, "Authorization") {
			return true
		}
	}
	return false
}

func (s *oauthSession) signedOut() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loggedOut
}
