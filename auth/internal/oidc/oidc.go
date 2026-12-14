// Package oidc implements PKCE OAuth authorization, RS256 JWKS ID token verification,
// token exchange/refresh, and OIDC discovery-based revocation using Go's standard library.
package oidc

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"llm-bridge/auth/internal/config"
)

const (
	DefaultIssuer   = "https://auth.openai.com"
	DefaultResource = "https://api.openai.com/v1"
	DynamicClientID = "dynamic_agent_client"
	PlanScope       = "chatgpt.tokens.use.direct"

	maxHTTPResponseBytes = 2 << 20 // 2 MiB
)

// RequestedScopes lists the OAuth scopes requested during OpenAI SIWC pairing.
var RequestedScopes = []string{
	"openid",
	"profile",
	"email",
	"offline_access",
	"resource.invoke",
	PlanScope,
}

var terminalRefreshErrors = map[string]struct{}{
	"invalid_grant":             {},
	"invalid_refresh_token":     {},
	"token_expired":             {},
	"refresh_token_expired":     {},
	"refresh_token_invalidated": {},
	"refresh_token_reused":      {},
}

// Failure carries a sanitized protocol/storage error code safe to expose to callers.
type Failure struct {
	Code              string
	UpstreamRequestID string
}

func (f *Failure) Error() string {
	return f.Code
}

// NewFailure returns a sanitized Failure with code.
func NewFailure(code string) error {
	return &Failure{Code: code}
}

// NewFailureWithUpstreamID returns a Failure carrying a sanitized upstream request ID.
func NewFailureWithUpstreamID(code, upstreamID string) error {
	return &Failure{Code: code, UpstreamRequestID: upstreamID}
}

// FailureCode extracts the Failure code from err if err is a *Failure.
func FailureCode(err error) (string, bool) {
	var f *Failure
	if errors.As(err, &f) && f != nil {
		return f.Code, true
	}
	return "", false
}

// IsTerminalRefreshError reports whether code requires re-authorization and clearing credentials.
func IsTerminalRefreshError(code string) bool {
	_, ok := terminalRefreshErrors[code]
	return ok
}

// Endpoints holds fixed OAuth/OIDC endpoint URLs (overridable only from Go tests).
type Endpoints struct {
	Issuer       string
	AuthorizeURL string
	TokenURL     string
	JWKSURL      string
	DiscoveryURL string
	Resource     string
}

// DefaultEndpoints returns the production OpenAI OAuth/OIDC endpoints.
func DefaultEndpoints() Endpoints {
	return Endpoints{
		Issuer:       DefaultIssuer,
		AuthorizeURL: DefaultIssuer + "/api/accounts/authorize",
		TokenURL:     DefaultIssuer + "/api/accounts/oauth/token",
		JWKSURL:      DefaultIssuer + "/.well-known/jwks.json",
		DiscoveryURL: DefaultIssuer + "/.well-known/openid-configuration",
		Resource:     DefaultResource,
	}
}

// Client executes hardened OAuth/OIDC HTTP operations.
type Client struct {
	HTTP        *http.Client
	Endpoints   Endpoints
	RetryDelays []time.Duration
	Now         func() time.Time
}

// NewClient constructs an OIDC Client with a hardened HTTP transport.
func NewClient(transport http.RoundTripper) *Client {
	return &Client{
		HTTP:        NewHardenedHTTPClient(transport),
		Endpoints:   DefaultEndpoints(),
		RetryDelays: []time.Duration{250 * time.Millisecond, 500 * time.Millisecond},
		Now:         time.Now,
	}
}

// NewHardenedHTTPClient builds an HTTP client that disables proxy env vars and redirects.
func NewHardenedHTTPClient(transport http.RoundTripper) *http.Client {
	if transport == nil {
		transport = &http.Transport{
			Proxy:                 nil,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 15 * time.Second,
		}
	}
	return &http.Client{
		Transport: transport,
		Timeout:   15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are disallowed")
		},
	}
}

func (c *Client) now() time.Time {
	if c != nil && c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Client) httpClient() *http.Client {
	if c != nil && c.HTTP != nil {
		return c.HTTP
	}
	return NewHardenedHTTPClient(nil)
}

func (c *Client) endpoints() Endpoints {
	if c != nil && c.Endpoints.Issuer != "" {
		return c.Endpoints
	}
	return DefaultEndpoints()
}

func (c *Client) retryDelays() []time.Duration {
	if c == nil {
		return nil
	}
	if len(c.RetryDelays) > 2 {
		return c.RetryDelays[:2]
	}
	return c.RetryDelays
}

// AuthorizeParams describes parameters for constructing an authorization URL.
type AuthorizeParams struct {
	App              string
	HostID           string
	RedirectURI      string
	State            string
	Nonce            string
	CodeChallenge    string
	ExistingClientID string
}

// LoginResult contains verified registration and token material from code exchange.
type LoginResult struct {
	ClientID     string
	Issuer       string
	Subject      string
	IDToken      string
	Nonce        string
	AccessToken  string
	RefreshToken string
	ExpiresAt    float64
	Scopes       []string
}

// RefreshResult contains rotated tokens from a refresh_token grant.
type RefreshResult struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    float64
	Scopes       []string
}

// IsText validates non-empty printable UTF-8 text.
func IsText(s string) bool {
	if strings.TrimSpace(s) == "" || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// IsToken validates a non-empty printable ASCII token with no whitespace.
func IsToken(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// IsIssuedClient validates an issued client_id distinct from dynamic_agent_client.
func IsIssuedClient(s string) bool {
	return IsToken(s) && s != DynamicClientID
}

// SameSecret compares two ASCII secrets in constant time.
func SameSecret(a, b string) bool {
	if !isASCII(a) || !isASCII(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > 0x7f {
			return false
		}
	}
	return true
}

// RandomURLToken returns a random base64url (unpadded) token of nBytes entropy.
func RandomURLToken(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// RandomHex returns lowercase hex of nBytes random bytes.
func RandomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// PKCEChallengeS256 computes the RFC 7636 S256 challenge for verifier.
func PKCEChallengeS256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// BuildAuthorizeURL constructs the OAuth authorization URL with PKCE S256.
// For re-authorization (ExistingClientID != ""), agent_name_hint and id_token_hint are omitted.
func BuildAuthorizeURL(ep Endpoints, p AuthorizeParams) (string, error) {
	if ep.AuthorizeURL == "" {
		ep = DefaultEndpoints()
	}
	u, err := url.Parse(ep.AuthorizeURL)
	if err != nil {
		return "", err
	}
	clientID := DynamicClientID
	if p.ExistingClientID != "" {
		if !IsIssuedClient(p.ExistingClientID) {
			return "", NewFailure("invalid_login_parameters")
		}
		clientID = p.ExistingClientID
	} else if !IsText(p.App) {
		return "", NewFailure("invalid_login_parameters")
	}

	q := url.Values{}
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", p.RedirectURI)
	q.Set("scope", strings.Join(RequestedScopes, " "))
	q.Set("state", p.State)
	q.Set("code_challenge", p.CodeChallenge)
	q.Set("code_challenge_method", "S256")
	q.Set("resource", ep.Resource)
	q.Set("ext_agent_host_id", p.HostID)
	q.Set("nonce", p.Nonce)
	if p.ExistingClientID == "" {
		q.Set("agent_name_hint", p.App)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// VerifyIdentity verifies an OpenAI RS256 ID token against JWKS, clientID, and nonce.
func (c *Client) VerifyIdentity(ctx context.Context, idToken, clientID, nonce string) (string, string, error) {
	if !IsToken(idToken) || !IsIssuedClient(clientID) || !IsToken(nonce) {
		return "", "", NewFailure("invalid_id_token")
	}
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return "", "", NewFailure("invalid_id_token")
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", "", NewFailure("invalid_id_token")
	}
	header, err := decodeStrictMap(headerBytes)
	if err != nil {
		return "", "", NewFailure("invalid_id_token")
	}
	alg, _ := header["alg"].(string)
	kid, _ := header["kid"].(string)
	if alg != "RS256" || !IsToken(kid) {
		return "", "", NewFailure("invalid_id_token")
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", "", NewFailure("invalid_id_token")
	}
	claims, err := decodeStrictMap(payloadBytes)
	if err != nil {
		return "", "", NewFailure("invalid_id_token")
	}

	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sigBytes) == 0 {
		return "", "", NewFailure("invalid_id_token")
	}

	pubKey, err := c.fetchJWKPublicKey(ctx, kid)
	if err != nil {
		return "", "", err
	}

	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(pubKey, crypto.SHA256, digest[:], sigBytes); err != nil {
		return "", "", NewFailure("invalid_id_token")
	}

	ep := c.endpoints()
	iss, ok := claims["iss"].(string)
	if !ok || iss != ep.Issuer {
		return "", "", NewFailure("invalid_id_token")
	}
	if !matchAudience(claims["aud"], clientID) {
		return "", "", NewFailure("invalid_id_token")
	}
	if azpRaw, hasAzp := claims["azp"]; hasAzp && azpRaw != nil {
		azp, ok := azpRaw.(string)
		if !ok || azp != clientID {
			return "", "", NewFailure("invalid_id_token")
		}
	}

	exp, ok := jsonFiniteFloat(claims["exp"])
	if !ok {
		return "", "", NewFailure("invalid_id_token")
	}
	if _, ok := jsonFiniteFloat(claims["iat"]); !ok {
		return "", "", NewFailure("invalid_id_token")
	}
	if float64(c.now().UnixNano())/1e9 >= exp {
		return "", "", NewFailure("invalid_id_token")
	}

	sub, ok := claims["sub"].(string)
	if !ok || strings.TrimSpace(sub) == "" {
		return "", "", NewFailure("invalid_id_token")
	}
	claimNonce, ok := claims["nonce"].(string)
	if !ok || !SameSecret(claimNonce, nonce) {
		return "", "", NewFailure("invalid_id_token")
	}
	return iss, sub, nil
}

func (c *Client) fetchJWKPublicKey(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	ep := c.endpoints()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.JWKSURL, nil)
	if err != nil {
		return nil, NewFailure("jwks_unavailable")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, NewFailure("jwks_unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, NewFailure("jwks_unavailable")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPResponseBytes+1))
	if err != nil || len(raw) > maxHTTPResponseBytes {
		return nil, NewFailure("jwks_unavailable")
	}
	jwksDoc, err := decodeStrictMap(raw)
	if err != nil {
		return nil, NewFailure("jwks_unavailable")
	}
	keysRaw, ok := jwksDoc["keys"].([]any)
	if !ok {
		return nil, NewFailure("jwks_unavailable")
	}

	var matches []map[string]any
	for _, entry := range keysRaw {
		obj, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		kKid, _ := obj["kid"].(string)
		if kKid == kid {
			matches = append(matches, obj)
		}
	}
	if len(matches) != 1 {
		return nil, NewFailure("invalid_id_token")
	}
	jwk := matches[0]
	if kty, _ := jwk["kty"].(string); kty != "RSA" {
		return nil, NewFailure("invalid_id_token")
	}
	if useRaw, ok := jwk["use"]; ok && useRaw != nil {
		if use, ok := useRaw.(string); !ok || use != "sig" {
			return nil, NewFailure("invalid_id_token")
		}
	}
	if algRaw, ok := jwk["alg"]; ok && algRaw != nil {
		if alg, ok := algRaw.(string); !ok || alg != "RS256" {
			return nil, NewFailure("invalid_id_token")
		}
	}
	if _, hasPrivate := jwk["d"]; hasPrivate {
		return nil, NewFailure("invalid_id_token")
	}

	nStr, _ := jwk["n"].(string)
	eStr, _ := jwk["e"].(string)
	if !IsToken(nStr) || !IsToken(eStr) {
		return nil, NewFailure("invalid_id_token")
	}
	nBytes, err := base64.RawURLEncoding.DecodeString(nStr)
	if err != nil {
		return nil, NewFailure("invalid_id_token")
	}
	eBytes, err := base64.RawURLEncoding.DecodeString(eStr)
	if err != nil {
		return nil, NewFailure("invalid_id_token")
	}
	n := new(big.Int).SetBytes(nBytes)
	eBig := new(big.Int).SetBytes(eBytes)
	if n.BitLen() < 2048 || !eBig.IsInt64() {
		return nil, NewFailure("invalid_id_token")
	}
	eVal := eBig.Int64()
	if eVal < 3 || eVal%2 == 0 || eVal > math.MaxInt32 {
		return nil, NewFailure("invalid_id_token")
	}
	return &rsa.PublicKey{N: n, E: int(eVal)}, nil
}

// ExchangeCode exchanges an authorization code and verifies the returned ID token.
func (c *Client) ExchangeCode(ctx context.Context, clientID, code, verifier, redirectURI, nonce string) (*LoginResult, error) {
	ep := c.endpoints()
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", clientID)
	form.Set("code", code)
	form.Set("code_verifier", verifier)
	form.Set("redirect_uri", redirectURI)
	form.Set("resource", ep.Resource)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, NewFailure("token_exchange_failed")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, NewFailure("token_exchange_failed")
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPResponseBytes+1))
	if err != nil || len(raw) > maxHTTPResponseBytes {
		return nil, NewFailure("token_exchange_failed")
	}

	tokens, decErr := decodeStrictMap(raw)
	if decErr != nil {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil, NewFailure("invalid_token_response")
		}
		return nil, NewFailure("token_exchange_failed")
	}
	if resp.StatusCode == http.StatusBadRequest {
		if errStr, _ := tokens["error"].(string); errStr == "invalid_grant" {
			return nil, NewFailure("invalid_grant")
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, NewFailure("token_exchange_failed")
	}
	if _, hasErr := tokens["error"]; hasErr {
		return nil, NewFailure("token_exchange_failed")
	}

	idToken, _ := tokens["id_token"].(string)
	scopeRaw, hasScope := tokens["scope"].(string)
	if !IsToken(idToken) || !hasScope {
		return nil, NewFailure("invalid_token_response")
	}
	scopes, ok := dedupeScopes(scopeRaw)
	if !ok || !hasScopeItem(scopes, "openid") {
		return nil, NewFailure("invalid_token_response")
	}

	planAuthorized := hasScopeItem(scopes, PlanScope)
	accessRaw := tokens["access_token"]
	refreshRaw := tokens["refresh_token"]
	tokenTypeRaw := tokens["token_type"]
	expiresRaw := tokens["expires_in"]

	var accessToken, refreshToken string
	var expiresAt float64
	if !planAuthorized && (accessRaw == nil || tokenTypeRaw == nil || expiresRaw == nil) {
		accessToken = ""
		refreshToken = ""
		expiresAt = 0
	} else {
		accessStr, _ := accessRaw.(string)
		tokenType, _ := tokenTypeRaw.(string)
		if !IsToken(accessStr) || !strings.EqualFold(tokenType, "bearer") {
			return nil, NewFailure("invalid_token_response")
		}
		expSec, ok := jsonPositiveInt64(expiresRaw)
		if !ok {
			return nil, NewFailure("invalid_token_response")
		}
		if refreshRaw != nil || planAuthorized {
			refStr, _ := refreshRaw.(string)
			if !IsToken(refStr) {
				return nil, NewFailure("invalid_token_response")
			}
			refreshToken = refStr
		}
		accessToken = accessStr
		expiresAt = float64(c.now().Unix() + expSec)
	}

	issuer, subject, err := c.VerifyIdentity(ctx, idToken, clientID, nonce)
	if err != nil {
		return nil, err
	}

	return &LoginResult{
		ClientID:     clientID,
		Issuer:       issuer,
		Subject:      subject,
		IDToken:      idToken,
		Nonce:        nonce,
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresAt:    expiresAt,
		Scopes:       scopes,
	}, nil
}

// RefreshToken executes an OAuth refresh_token grant (omitting scope to preserve grants).
func (c *Client) RefreshToken(ctx context.Context, clientID, refreshToken string, currentScopes []string) (*RefreshResult, error) {
	ep := c.endpoints()
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", clientID)
	form.Set("refresh_token", refreshToken)
	form.Set("resource", ep.Resource)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, NewFailure("refresh_uncertain")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	started := float64(c.now().UnixNano()) / 1e9
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, NewFailure("refresh_uncertain")
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPResponseBytes+1))
	if err != nil || len(raw) > maxHTTPResponseBytes {
		return nil, NewFailure("refresh_uncertain")
	}
	body, err := decodeStrictMap(raw)
	if err != nil {
		return nil, NewFailure("refresh_uncertain")
	}

	errCode := extractOAuthErrorCode(body["error"])
	if (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) && errCode != "" {
		if IsTerminalRefreshError(errCode) || errCode == "invalid_client" {
			return nil, NewFailure(errCode)
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, NewFailure("refresh_uncertain")
	}
	if _, hasErr := body["error"]; hasErr {
		return nil, NewFailure("refresh_uncertain")
	}

	tokenType := "Bearer"
	if ttRaw, ok := body["token_type"]; ok {
		tt, isStr := ttRaw.(string)
		if !isStr {
			return nil, NewFailure("refresh_uncertain")
		}
		tokenType = tt
	}
	if !strings.EqualFold(tokenType, "bearer") {
		return nil, NewFailure("refresh_uncertain")
	}

	access, _ := body["access_token"].(string)
	refresh, _ := body["refresh_token"].(string)
	lifetime, ok := jsonFiniteFloat(body["expires_in"])
	if !IsToken(access) || !IsToken(refresh) || !ok || lifetime <= 0 {
		return nil, NewFailure("refresh_uncertain")
	}

	scopes := append([]string(nil), currentScopes...)
	if scopeRaw, hasScope := body["scope"]; hasScope {
		scopeStr, isStr := scopeRaw.(string)
		if !isStr {
			return nil, NewFailure("refresh_uncertain")
		}
		parsedScopes := strings.Fields(scopeStr)
		for _, s := range parsedScopes {
			if !IsToken(s) {
				return nil, NewFailure("refresh_uncertain")
			}
		}
		scopes = parsedScopes
	}

	expiresAt := started + lifetime
	if math.IsNaN(expiresAt) || math.IsInf(expiresAt, 0) || expiresAt <= 0 {
		return nil, NewFailure("refresh_uncertain")
	}

	return &RefreshResult{
		AccessToken:  access,
		RefreshToken: refresh,
		ExpiresAt:    expiresAt,
		Scopes:       scopes,
	}, nil
}

// ValidateRevocationEndpoint verifies H3 invariants on an OIDC revocation_endpoint.
func ValidateRevocationEndpoint(raw, expectedIssuer string) (string, bool) {
	if !IsToken(raw) || len(raw) > 512 || strings.ContainsAny(raw, "?#\\") {
		return "", false
	}
	issuerURL, err := url.Parse(expectedIssuer)
	if err != nil || issuerURL.Scheme == "" || issuerURL.Host == "" {
		return "", false
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil {
		return "", false
	}
	if parsed.Scheme != issuerURL.Scheme || parsed.Host != issuerURL.Host {
		return "", false
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", false
	}
	if !strings.HasPrefix(parsed.Path, "/") || len(parsed.Path) < 2 {
		return "", false
	}
	for _, seg := range strings.Split(parsed.Path, "/") {
		if seg == ".." {
			return "", false
		}
	}
	if strings.Contains(parsed.EscapedPath(), "%") {
		return "", false
	}
	return raw, true
}

// RevokeRefreshToken discovers the OIDC revocation endpoint and revokes refreshToken.
func (c *Client) RevokeRefreshToken(ctx context.Context, clientID, refreshToken string) bool {
	endpoint, ok := c.discoverRevocationEndpoint(ctx)
	if !ok {
		return false
	}
	form := url.Values{}
	form.Set("token", refreshToken)
	form.Set("token_type_hint", "refresh_token")
	form.Set("client_id", clientID)
	encoded := form.Encode()

	delays := c.retryDelays()
	maxAttempts := len(delays) + 1
	for attempt := 0; attempt < maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(encoded))
		if err != nil {
			return false
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

		resp, err := c.httpClient().Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return true
			}
			if !isRetryableRevokeStatus(resp.StatusCode) {
				return false
			}
		}
		if attempt+1 < maxAttempts && !sleepContext(ctx, delays[attempt]) {
			return false
		}
	}
	return false
}

func (c *Client) discoverRevocationEndpoint(ctx context.Context) (string, bool) {
	ep := c.endpoints()
	delays := c.retryDelays()
	maxAttempts := len(delays) + 1
	for attempt := 0; attempt < maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.DiscoveryURL, nil)
		if err != nil {
			return "", false
		}
		resp, err := c.httpClient().Do(req)
		if err == nil {
			raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxHTTPResponseBytes+1))
			_ = resp.Body.Close()
			if !isRetryableRevokeStatus(resp.StatusCode) {
				if resp.StatusCode != http.StatusOK || readErr != nil || len(raw) > maxHTTPResponseBytes {
					return "", false
				}
				doc, decErr := decodeStrictMap(raw)
				if decErr != nil {
					return "", false
				}
				if iss, _ := doc["issuer"].(string); iss != ep.Issuer {
					return "", false
				}
				rawEnd, _ := doc["revocation_endpoint"].(string)
				return ValidateRevocationEndpoint(rawEnd, ep.Issuer)
			}
		}
		if attempt+1 < maxAttempts && !sleepContext(ctx, delays[attempt]) {
			return "", false
		}
	}
	return "", false
}

func isRetryableRevokeStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func decodeStrictMap(raw []byte) (map[string]any, error) {
	if err := config.ValidateJSONNoDuplicateKeys(raw); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if out == nil {
		return nil, errors.New("expected JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing JSON data")
	}
	return out, nil
}

func matchAudience(audRaw any, clientID string) bool {
	switch v := audRaw.(type) {
	case string:
		return v == clientID
	case []any:
		if len(v) != 1 {
			return false
		}
		s, ok := v[0].(string)
		return ok && s == clientID
	default:
		return false
	}
}

func jsonFiniteFloat(v any) (float64, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := num.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

func jsonPositiveInt64(v any) (int64, bool) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	s := num.String()
	if strings.ContainsAny(s, ".eE") {
		return 0, false
	}
	n, err := num.Int64()
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

func dedupeScopes(raw string) ([]string, bool) {
	fields := strings.Fields(raw)
	seen := make(map[string]struct{}, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if !IsToken(f) {
			return nil, false
		}
		if _, dup := seen[f]; dup {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	return out, true
}

func hasScopeItem(scopes []string, target string) bool {
	for _, s := range scopes {
		if s == target {
			return true
		}
	}
	return false
}

func extractOAuthErrorCode(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case map[string]any:
		code, _ := val["code"].(string)
		return code
	default:
		return ""
	}
}
