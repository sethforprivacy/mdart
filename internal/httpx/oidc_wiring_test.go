package httpx

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const mcpInitBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`

func mcpReq(h http.Handler, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/mcp", strings.NewReader(mcpInitBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func newOIDCTestServer(t *testing.T) (*oidcTestIssuer, http.Handler) {
	t.Helper()
	iss := newOIDCTestIssuer(t)
	v := newTestVerifier(t, iss)
	_, h := newTestServerWithConfig(t, time.Now, func(c *Config) { c.OIDC = v })
	return iss, h
}

func TestMCPAcceptsOIDCToken(t *testing.T) {
	iss, h := newOIDCTestServer(t)
	if w := mcpReq(h, iss.sign(t, iss.claims())); w.Code != http.StatusOK {
		t.Fatalf("OIDC token rejected: %d %s", w.Code, w.Body.String())
	}
}

func TestMCPRejectsWrongAudience(t *testing.T) {
	iss, h := newOIDCTestServer(t)
	c := iss.claims()
	c["aud"] = []string{"https://other.example/mcp"}
	if w := mcpReq(h, iss.sign(t, c)); w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

func TestMCPChallengeWithoutOIDC(t *testing.T) {
	_, h := newTestServer(t, time.Now)
	w := mcpReq(h, "")
	challenge := w.Header().Get("WWW-Authenticate")
	if w.Code != http.StatusUnauthorized || !strings.Contains(challenge, "Bearer") {
		t.Fatalf("challenge = %q, status = %d", challenge, w.Code)
	}
	if strings.Contains(challenge, "resource_metadata") {
		t.Fatalf("challenge names metadata without OIDC: %q", challenge)
	}
}

func TestMCPChallengeWithOIDC(t *testing.T) {
	_, h := newOIDCTestServer(t)
	w := mcpReq(h, "")
	want := `resource_metadata="https://md.example.com/.well-known/oauth-protected-resource/mcp"`
	if got := w.Header().Get("WWW-Authenticate"); !strings.Contains(got, want) {
		t.Fatalf("challenge = %q, want %s", got, want)
	}
}

func TestProtectedResourceMetadata(t *testing.T) {
	iss, h := newOIDCTestServer(t)
	for _, path := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"} {
		w := apiReq(h, "GET", path, "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("%s status = %d", path, w.Code)
		}
		var md struct {
			Resource             string   `json:"resource"`
			AuthorizationServers []string `json:"authorization_servers"`
			BearerMethods        []string `json:"bearer_methods_supported"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &md); err != nil {
			t.Fatalf("%s decode: %v", path, err)
		}
		if md.Resource != "https://md.example.com/mcp" {
			t.Errorf("%s resource = %q", path, md.Resource)
		}
		if len(md.AuthorizationServers) != 1 || md.AuthorizationServers[0] != iss.ts.URL {
			t.Errorf("%s authorization_servers = %v", path, md.AuthorizationServers)
		}
		if len(md.BearerMethods) != 1 || md.BearerMethods[0] != "header" {
			t.Errorf("%s bearer_methods_supported = %v", path, md.BearerMethods)
		}
	}

	_, plain := newTestServer(t, time.Now)
	for _, path := range []string{"/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource"} {
		if w := apiReq(plain, "GET", path, "", ""); w.Code != http.StatusNotFound {
			t.Errorf("%s without OIDC = %d, want 404", path, w.Code)
		}
	}
}

func TestMCPStaticTokenStillWorks(t *testing.T) {
	_, h := newOIDCTestServer(t)
	if w := mcpReq(h, testToken); w.Code != http.StatusOK {
		t.Fatalf("static token rejected: %d", w.Code)
	}
}

func TestOIDCErrorDoesNotEchoToken(t *testing.T) {
	iss, h := newOIDCTestServer(t)
	c := iss.claims()
	c["aud"] = []string{"https://other.example/mcp"}
	bad := iss.sign(t, c)
	w := mcpReq(h, bad)
	body := w.Body.String()
	headers := ""
	for k, v := range w.Header() {
		headers += k + ": " + strings.Join(v, ",") + "\n"
	}
	if strings.Contains(body, bad) || strings.Contains(headers, bad) {
		t.Fatal("response echoes the rejected token")
	}
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", w.Code)
	}
}

// OIDC-only: no static token, so /mcp must work on the JWT alone.
func TestMCPOIDCOnlyWithoutStaticToken(t *testing.T) {
	iss := newOIDCTestIssuer(t)
	v := newTestVerifier(t, iss)
	_, h := newTestServerWithConfig(t, time.Now, func(c *Config) {
		c.APIToken = ""
		c.OIDC = v
	})
	if w := mcpReq(h, iss.sign(t, iss.claims())); w.Code != http.StatusOK {
		t.Fatalf("OIDC-only status = %d", w.Code)
	}
	if w := mcpReq(h, "not-a-token"); w.Code != http.StatusUnauthorized {
		t.Fatalf("garbage token status = %d, want 401", w.Code)
	}
}
