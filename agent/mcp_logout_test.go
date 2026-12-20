package agent

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestOAuthLogout(t *testing.T) {
	f := newOAuthFake(t)
	o, _ := testOAuth(t, filepath.Join(t.TempDir(), "t.json"))
	c, err := connectOAuth(f, o, MCPOAuthConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if in, ok := c.SignedIn(); !in || !ok {
		t.Fatalf("SignedIn = %v %v", in, ok)
	}

	note, err := c.Logout(context.Background())
	if err != nil || !strings.HasPrefix(note, "revoked at ") {
		t.Fatalf("logout: %q %v", note, err)
	}
	if strings.Contains(note, "at-1") {
		t.Errorf("the note must not show a token: %q", note)
	}
	// The refresh token first, then the access token, each with the client id.
	if len(f.revoked) != 2 || f.revoked[0].Get("token") != "rt" || f.revoked[0].Get("token_type_hint") != "refresh_token" ||
		f.revoked[1].Get("token") != "at-1" || f.revoked[1].Get("client_id") != "dyn-client" {
		t.Errorf("revocation requests: %v", f.revoked)
	}
	if _, ok := o.Store.get(f.serverURL()); ok {
		t.Error("the token should be gone from the store")
	}
	if in, ok := c.SignedIn(); in || !ok {
		t.Errorf("after logout SignedIn = %v %v", in, ok)
	}
	// The tools stop working with a clear message, and no sign-in starts mid-run.
	o.Approve = func(string, string) bool { t.Error("no sign-in after /logout"); return false }
	_, err = c.CallTool(context.Background(), "echo", json.RawMessage(`{"message":"x"}`))
	if err == nil || !strings.Contains(err.Error(), "signed out of MCP server remote with /logout") {
		t.Errorf("call after logout: %v", err)
	}
	if _, err := c.Logout(context.Background()); err == nil || !strings.Contains(err.Error(), "not signed in") {
		t.Errorf("second logout: %v", err)
	}
}

func TestOAuthLogoutWithoutRevocation(t *testing.T) {
	f := newOAuthFake(t)
	f.noRevoke = true
	o, _ := testOAuth(t, filepath.Join(t.TempDir(), "t.json"))
	c, err := connectOAuth(f, o, MCPOAuthConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	note, err := c.Logout(context.Background())
	if err != nil || !strings.Contains(note, "offers no way to revoke tokens; the token stays valid there until it expires (") {
		t.Errorf("logout: %q %v", note, err)
	}
	if _, ok := o.Store.get(f.serverURL()); ok {
		t.Error("the token should be removed locally anyway")
	}
}

func TestLogoutNoOAuth(t *testing.T) {
	srv := httptest.NewServer(newHTTPFake()) // accepts any header; only the client side matters here
	defer srv.Close()
	c, err := ConnectMCP(context.Background(), "hdr", srv.URL+"/mcp", map[string]string{"Authorization": "Bearer secret"}, &MCPOAuth{}, MCPOAuthConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, ok := c.SignedIn(); ok {
		t.Error("a header-configured server does not use OAuth")
	}
	if _, err := c.Logout(context.Background()); err == nil || !strings.Contains(err.Error(), "Authorization header") {
		t.Errorf("got %v", err)
	}
}
