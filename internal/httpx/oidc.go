package httpx

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// OIDCVerifier checks JWT access tokens minted by an OIDC issuer.
type OIDCVerifier struct {
	verifier *oidc.IDTokenVerifier
	audience []string
	issuer   string
}

// NewOIDCVerifier discovers the issuer and returns a verifier accepting the
// configured audiences. Callers build it at startup so a bad issuer fails fast.
func NewOIDCVerifier(ctx context.Context, issuer string, audience []string) (*OIDCVerifier, error) {
	// Bound JWKS fetches too; go-oidc reuses this client for the whole provider.
	ctx = oidc.ClientContext(ctx, &http.Client{Timeout: 5 * time.Second})
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	provider, err := oidc.NewProvider(ctx, issuer)
	if err != nil {
		return nil, fmt.Errorf("discover OIDC issuer %s: %w", issuer, err)
	}
	// Audience is checked below so that several accepted values can be listed.
	return &OIDCVerifier{
		verifier: provider.Verifier(&oidc.Config{SkipClientIDCheck: true}),
		audience: audience,
		issuer:   issuer,
	}, nil
}

// verify returns the token subject. Errors never carry the token itself.
func (v *OIDCVerifier) verify(ctx context.Context, raw string) (string, error) {
	// RFC 9068 access tokens carry typ=at+jwt; without this an ID token would pass.
	if err := checkAccessTokenType(raw); err != nil {
		return "", err
	}
	idToken, err := v.verifier.Verify(ctx, raw)
	if err != nil {
		return "", fmt.Errorf("oidc: %w", err)
	}
	if idToken.Subject == "" {
		return "", errors.New("oidc: token has no subject")
	}
	for _, want := range v.audience {
		if oauthex.MatchesResource(idToken.Audience, want) {
			return idToken.Subject, nil
		}
	}
	return "", errors.New("oidc: token audience does not match this server")
}

// checkAccessTokenType enforces RFC 9068 s2.1 so an ordinary ID token is never
// accepted as a management access token.
func checkAccessTokenType(raw string) error {
	header, _, ok := strings.Cut(raw, ".")
	if !ok {
		return errors.New("oidc: malformed token")
	}
	b, err := base64.RawURLEncoding.DecodeString(header)
	if err != nil {
		return errors.New("oidc: malformed token header")
	}
	var h struct {
		Typ string `json:"typ"`
	}
	if err := json.Unmarshal(b, &h); err != nil {
		return errors.New("oidc: malformed token header")
	}
	if h.Typ != "at+jwt" && h.Typ != "application/at+jwt" {
		return errors.New("oidc: not an RFC 9068 access token")
	}
	return nil
}
