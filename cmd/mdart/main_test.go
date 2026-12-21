package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestExtractID(t *testing.T) {
	cases := map[string]string{
		"abc123":                              "abc123",
		"https://md.example.com/p/abc123":     "abc123",
		"https://md.example.com/p/abc123/":    "abc123",
		"https://md.example.com/p/abc123/raw": "abc123",
		"/p/abc123?foo=1":                     "abc123",
	}
	for in, want := range cases {
		if got := extractID(in); got != want {
			t.Errorf("extractID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseEnvIntoProcess(t *testing.T) {
	t.Setenv("MDART_TEST_EXISTING", "from-env")
	t.Setenv("MDART_TEST_LOADED", "")
	// Ensure unset key is genuinely absent.
	input := `
# comment
export MDART_TEST_EXISTING="from-file"
MDART_TEST_NEW='https://md.example.com'
`
	parseEnvIntoProcess(strings.NewReader(input))
	if got := env("MDART_TEST_EXISTING", ""); got != "from-env" {
		t.Errorf("existing env overwritten: got %q", got)
	}
	if got := env("MDART_TEST_NEW", ""); got != "https://md.example.com" {
		t.Errorf("new env not loaded: got %q", got)
	}
}

func TestDefaultHealthURL(t *testing.T) {
	cases := map[string]string{
		":8080":          "http://127.0.0.1:8080/healthz",
		"0.0.0.0:9090":   "http://127.0.0.1:9090/healthz",
		"127.0.0.1:8081": "http://127.0.0.1:8081/healthz",
		"[::]:8080":      "http://127.0.0.1:8080/healthz",
	}
	for in, want := range cases {
		if got := defaultHealthURL(in, false); got != want {
			t.Errorf("defaultHealthURL(%q) = %q, want %q", in, got, want)
		}
	}
	if got, want := defaultHealthURL(":8080", true), "http://127.0.0.1:8080/readyz"; got != want {
		t.Errorf("ready URL = %q, want %q", got, want)
	}
}

func TestProbe(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer ok.Close()
	if err := probe(ok.URL); err != nil {
		t.Fatalf("probe ok server: %v", err)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer bad.Close()
	if err := probe(bad.URL); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("probe 503 = %v, want an error naming 503", err)
	}

	if err := probe("http://127.0.0.1:1/x"); err == nil {
		t.Fatal("probe unreachable = nil, want error")
	}
}

func TestResolveVersion(t *testing.T) {
	if got := resolveVersion("0.1.0"); got != "0.1.0" {
		t.Fatalf("resolveVersion(0.1.0) = %q", got)
	}
	if got := resolveVersion("dev"); got != "dev" {
		t.Fatalf("resolveVersion(dev) = %q", got)
	}
}

func TestOIDCAudiences(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		baseURL string
		want    []string
	}{
		{"default", "", "https://md.example.com/", []string{"https://md.example.com/mcp"}},
		{"explicit list", " a , b ", "https://md.example.com", []string{"a", "b"}},
		{"separators only", " , ", "https://md.example.com", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := oidcAudiences(tc.raw, tc.baseURL)
			if len(got) != len(tc.want) {
				t.Fatalf("oidcAudiences(%q) = %v, want %v", tc.raw, got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("oidcAudiences(%q) = %v, want %v", tc.raw, got, tc.want)
				}
			}
		})
	}
}

func TestValidateTokenConfig(t *testing.T) {
	valid := strings.Repeat("a", minSecretLen)
	cases := []struct {
		name      string
		token     string
		issuer    string
		wantError bool
	}{
		{"missing token and oidc", "", "", true},
		{"short token without oidc", "abc", "", true},
		{"short token with oidc", "abc", "https://idp.example.com", true},
		{"whitespace oidc is not enabled", "", "  ", true},
		{"empty token with oidc", "", "https://idp.example.com", false},
		{"valid token without oidc", valid, "", false},
		{"valid token with oidc", valid, "https://idp.example.com", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateTokenConfig(tc.token, tc.issuer)
			if tc.wantError && (err == nil || !strings.Contains(err.Error(), "MDART_API_TOKEN must be at least")) {
				t.Fatalf("validateTokenConfig(%q, %q) = %v, want minimum-length error", tc.token, tc.issuer, err)
			}
			if !tc.wantError && err != nil {
				t.Fatalf("validateTokenConfig(%q, %q) = %v, want nil", tc.token, tc.issuer, err)
			}
		})
	}
}
