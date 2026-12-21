package httpx

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// oidcTestIssuer is a fake IdP: a discovery document, a JWKS and RS256 signing.
type oidcTestIssuer struct {
	ts  *httptest.Server
	key *rsa.PrivateKey
	kid string
}

func newOIDCTestIssuer(t *testing.T) *oidcTestIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa key: %v", err)
	}
	iss := &oidcTestIssuer{key: key, kid: "test-key-1"}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                                iss.ts.URL,
			"jwks_uri":                              iss.ts.URL + "/keys",
			"authorization_endpoint":                iss.ts.URL + "/authorize",
			"token_endpoint":                        iss.ts.URL + "/token",
			"response_types_supported":              []string{"code"},
			"subject_types_supported":               []string{"public"},
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, _ *http.Request) {
		pub := key.PublicKey
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]any{{
			"kty": "RSA",
			"use": "sig",
			"alg": "RS256",
			"kid": iss.kid,
			"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
		}}})
	})
	iss.ts = httptest.NewServer(mux)
	t.Cleanup(iss.ts.Close)
	return iss
}

// sign returns an RS256 JWT with the given claims.
func (iss *oidcTestIssuer) sign(t *testing.T, claims map[string]any) string {
	t.Helper()
	return iss.signWithType(t, claims, "at+jwt")
}

// signWithType builds a JWT with an explicit typ header.
func (iss *oidcTestIssuer) signWithType(t *testing.T, claims map[string]any, typ string) string {
	t.Helper()
	header, err := json.Marshal(map[string]any{"alg": "RS256", "typ": typ, "kid": iss.kid})
	if err != nil {
		t.Fatalf("header: %v", err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("claims: %v", err)
	}
	signing := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, iss.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func (iss *oidcTestIssuer) claims() map[string]any {
	return map[string]any{
		"iss": iss.ts.URL,
		"sub": "user-123",
		"aud": []string{iss.ts.URL + "/mcp"},
		"exp": time.Now().Add(time.Hour).Unix(),
		"iat": time.Now().Unix(),
	}
}

func newTestVerifier(t *testing.T, iss *oidcTestIssuer) *OIDCVerifier {
	t.Helper()
	v, err := NewOIDCVerifier(context.Background(), iss.ts.URL, []string{iss.ts.URL + "/mcp"})
	if err != nil {
		t.Fatalf("NewOIDCVerifier: %v", err)
	}
	return v
}

func TestOIDCValidToken(t *testing.T) {
	iss := newOIDCTestIssuer(t)
	v := newTestVerifier(t, iss)
	sub, err := v.verify(context.Background(), iss.sign(t, iss.claims()))
	if err != nil || sub != "user-123" {
		t.Fatalf("verify = %q, %v", sub, err)
	}
}

func TestOIDCRejectsWrongAudience(t *testing.T) {
	iss := newOIDCTestIssuer(t)
	v := newTestVerifier(t, iss)
	c := iss.claims()
	c["aud"] = []string{"https://other.example/mcp"}
	if _, err := v.verify(context.Background(), iss.sign(t, c)); err == nil {
		t.Fatal("token for another audience accepted")
	}
}

func TestOIDCRejectsExpired(t *testing.T) {
	iss := newOIDCTestIssuer(t)
	v := newTestVerifier(t, iss)
	c := iss.claims()
	c["exp"] = time.Now().Add(-time.Minute).Unix()
	if _, err := v.verify(context.Background(), iss.sign(t, c)); err == nil {
		t.Fatal("expired token accepted")
	}
}

func TestOIDCRejectsWrongIssuer(t *testing.T) {
	iss := newOIDCTestIssuer(t)
	v := newTestVerifier(t, iss)
	c := iss.claims()
	c["iss"] = "https://evil.example"
	if _, err := v.verify(context.Background(), iss.sign(t, c)); err == nil {
		t.Fatal("token from another issuer accepted")
	}
}

func TestOIDCRejectsUnsigned(t *testing.T) {
	iss := newOIDCTestIssuer(t)
	v := newTestVerifier(t, iss)
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"at+jwt"}`))
	payload, err := json.Marshal(iss.claims())
	if err != nil {
		t.Fatalf("claims: %v", err)
	}
	raw := header + "." + base64.RawURLEncoding.EncodeToString(payload) + "."
	if _, err := v.verify(context.Background(), raw); err == nil {
		t.Fatal("unsigned token accepted")
	}
}

func TestOIDCRejectsMissingSubject(t *testing.T) {
	iss := newOIDCTestIssuer(t)
	v := newTestVerifier(t, iss)
	c := iss.claims()
	delete(c, "sub")
	if _, err := v.verify(context.Background(), iss.sign(t, c)); err == nil {
		t.Fatal("token without sub accepted")
	}
}

func TestOIDCRejectsDeadIssuer(t *testing.T) {
	start := time.Now()
	if _, err := NewOIDCVerifier(context.Background(), "http://127.0.0.1:1", []string{"x"}); err == nil {
		t.Fatal("verifier built against a dead issuer")
	}
	if d := time.Since(start); d > 6*time.Second {
		t.Fatalf("discovery took %v, want under the 5s timeout", d)
	}
}

func TestOIDCRejectsIDToken(t *testing.T) {
	iss := newOIDCTestIssuer(t)
	v := newTestVerifier(t, iss)
	if _, err := v.verify(context.Background(), iss.signWithType(t, iss.claims(), "JWT")); err == nil {
		t.Fatal("an ID token (typ=JWT) was accepted as an access token")
	}
}
