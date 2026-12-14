package oidc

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
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func generateTestRSA(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key: %v", err)
	}
	return key
}

func signTestJWT(t *testing.T, key *rsa.PrivateKey, header, claims map[string]any) string {
	t.Helper()
	hb, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	hEnc := base64.RawURLEncoding.EncodeToString(hb)
	cEnc := base64.RawURLEncoding.EncodeToString(cb)
	input := hEnc + "." + cEnc
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func jwkFromPublicKey(kid string, pub *rsa.PublicKey, extra map[string]any) map[string]any {
	eBytes := big.NewInt(int64(pub.E)).Bytes()
	m := map[string]any{
		"kty": "RSA",
		"kid": kid,
		"use": "sig",
		"alg": "RS256",
		"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(eBytes),
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestBuildAuthorizeURLInitialAndReauth(t *testing.T) {
	ep := DefaultEndpoints()
	chal := PKCEChallengeS256("verifier-secret-123")
	if chal == "" || strings.Contains(chal, "=") {
		t.Fatalf("expected unpadded S256 challenge, got %q", chal)
	}

	initialURL, err := BuildAuthorizeURL(ep, AuthorizeParams{
		App:           "chatgpt-oauth",
		HostID:        "urn:uuid:11111111-1111-4111-8111-111111111111",
		RedirectURI:   "http://127.0.0.1:50000/auth/callback",
		State:         "state-1",
		Nonce:         "nonce-1",
		CodeChallenge: chal,
	})
	if err != nil {
		t.Fatal(err)
	}
	u1, _ := url.Parse(initialURL)
	q1 := u1.Query()
	if q1.Get("client_id") != DynamicClientID || q1.Get("agent_name_hint") != "chatgpt-oauth" || q1.Get("id_token_hint") != "" {
		t.Fatalf("unexpected initial query: %v", q1)
	}

	reauthURL, err := BuildAuthorizeURL(ep, AuthorizeParams{
		App:              "chatgpt-oauth",
		HostID:           "urn:uuid:11111111-1111-4111-8111-111111111111",
		RedirectURI:      "http://127.0.0.1:50001/auth/callback",
		State:            "state-2",
		Nonce:            "nonce-2",
		CodeChallenge:    chal,
		ExistingClientID: "app_issued_123",
	})
	if err != nil {
		t.Fatal(err)
	}
	u2, _ := url.Parse(reauthURL)
	q2 := u2.Query()
	if q2.Get("client_id") != "app_issued_123" || q2.Has("agent_name_hint") || q2.Has("id_token_hint") {
		t.Fatalf("unexpected reauth query: %v", q2)
	}
}

func TestVerifyIdentityRS256AndRejections(t *testing.T) {
	priv := generateTestRSA(t)
	otherPriv := generateTestRSA(t)
	now := time.Unix(1_800_000_000, 0)

	var jwksPayload any
	var jwksStatus atomic.Int32
	jwksStatus.Store(http.StatusOK)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(jwksStatus.Load()))
		_ = json.NewEncoder(w).Encode(jwksPayload)
	}))
	defer srv.Close()

	client := NewClient(nil)
	client.Endpoints = Endpoints{
		Issuer:  srv.URL,
		JWKSURL: srv.URL + "/jwks.json",
	}
	client.Now = func() time.Time { return now }

	jwksPayload = map[string]any{
		"keys": []any{jwkFromPublicKey("kid-1", &priv.PublicKey, nil)},
	}

	validClaims := func() map[string]any {
		return map[string]any{
			"iss":   srv.URL,
			"aud":   "client_abc",
			"exp":   now.Unix() + 600,
			"iat":   now.Unix() - 5,
			"nonce": "nonce_xyz",
			"sub":   "user-sub-1",
		}
	}

	tok := signTestJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-1"}, validClaims())
	iss, sub, err := client.VerifyIdentity(context.Background(), tok, "client_abc", "nonce_xyz")
	if err != nil || iss != srv.URL || sub != "user-sub-1" {
		t.Fatalf("expected valid ID token verification, got iss=%q sub=%q err=%v", iss, sub, err)
	}

	// Single-element aud array and matching azp allowed.
	c2 := validClaims()
	c2["aud"] = []string{"client_abc"}
	c2["azp"] = "client_abc"
	tok2 := signTestJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-1"}, c2)
	if _, _, err := client.VerifyIdentity(context.Background(), tok2, "client_abc", "nonce_xyz"); err != nil {
		t.Fatalf("expected single-element aud array allowed, got %v", err)
	}

	// Failure cases.
	badCases := []struct {
		name   string
		mutate func() (string, func())
		want   string
	}{
		{
			name: "wrong signature",
			mutate: func() (string, func()) {
				return signTestJWT(t, otherPriv, map[string]any{"alg": "RS256", "kid": "kid-1"}, validClaims()), nil
			},
			want: "invalid_id_token",
		},
		{
			name: "expired token",
			mutate: func() (string, func()) {
				c := validClaims()
				c["exp"] = now.Unix()
				return signTestJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-1"}, c), nil
			},
			want: "invalid_id_token",
		},
		{
			name: "wrong nonce",
			mutate: func() (string, func()) {
				c := validClaims()
				c["nonce"] = "wrong"
				return signTestJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-1"}, c), nil
			},
			want: "invalid_id_token",
		},
		{
			name: "multi-element aud",
			mutate: func() (string, func()) {
				c := validClaims()
				c["aud"] = []string{"client_abc", "extra"}
				return signTestJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-1"}, c), nil
			},
			want: "invalid_id_token",
		},
		{
			name: "wrong azp",
			mutate: func() (string, func()) {
				c := validClaims()
				c["azp"] = "other_client"
				return signTestJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-1"}, c), nil
			},
			want: "invalid_id_token",
		},
		{
			name: "jwk contains private key d",
			mutate: func() (string, func()) {
				prev := jwksPayload
				jwksPayload = map[string]any{
					"keys": []any{jwkFromPublicKey("kid-1", &priv.PublicKey, map[string]any{"d": "bad"})},
				}
				return tok, func() { jwksPayload = prev }
			},
			want: "invalid_id_token",
		},
		{
			name: "duplicate kid in jwks",
			mutate: func() (string, func()) {
				prev := jwksPayload
				jwksPayload = map[string]any{
					"keys": []any{
						jwkFromPublicKey("kid-1", &priv.PublicKey, nil),
						jwkFromPublicKey("kid-1", &priv.PublicKey, nil),
					},
				}
				return tok, func() { jwksPayload = prev }
			},
			want: "invalid_id_token",
		},
		{
			name: "jwks http 503",
			mutate: func() (string, func()) {
				jwksStatus.Store(http.StatusServiceUnavailable)
				return tok, func() { jwksStatus.Store(http.StatusOK) }
			},
			want: "jwks_unavailable",
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			candidate, restore := tc.mutate()
			if restore != nil {
				defer restore()
			}
			_, _, err := client.VerifyIdentity(context.Background(), candidate, "client_abc", "nonce_xyz")
			code, ok := FailureCode(err)
			if !ok || code != tc.want {
				t.Fatalf("expected failure %q, got %v", tc.want, err)
			}
		})
	}
}

func TestExchangeRefreshAndH3Revoke(t *testing.T) {
	priv := generateTestRSA(t)
	now := time.Unix(1_800_000_000, 0)

	var tokenHandler func(w http.ResponseWriter, r *http.Request, form url.Values)
	var discoveryCalls atomic.Int32
	var revokeCalls atomic.Int32
	var discoveryPayload any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/jwks.json":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []any{jwkFromPublicKey("kid-1", &priv.PublicKey, nil)},
			})
		case "/api/accounts/oauth/token":
			_ = r.ParseForm()
			tokenHandler(w, r, r.PostForm)
		case "/.well-known/openid-configuration":
			n := discoveryCalls.Add(1)
			if n == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_ = json.NewEncoder(w).Encode(discoveryPayload)
		case "/api/accounts/oauth/revoke":
			n := revokeCalls.Add(1)
			if n <= 2 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := NewClient(nil)
	client.RetryDelays = []time.Duration{0, 0}
	client.Now = func() time.Time { return now }
	client.Endpoints = Endpoints{
		Issuer:       srv.URL,
		AuthorizeURL: srv.URL + "/api/accounts/authorize",
		TokenURL:     srv.URL + "/api/accounts/oauth/token",
		JWKSURL:      srv.URL + "/.well-known/jwks.json",
		DiscoveryURL: srv.URL + "/.well-known/openid-configuration",
		Resource:     DefaultResource,
	}

	// 1. ExchangeCode success.
	idTok := signTestJWT(t, priv, map[string]any{"alg": "RS256", "kid": "kid-1"}, map[string]any{
		"iss":   srv.URL,
		"aud":   "client_1",
		"exp":   now.Unix() + 600,
		"iat":   now.Unix(),
		"nonce": "nonce_1",
		"sub":   "sub_1",
	})
	tokenHandler = func(w http.ResponseWriter, r *http.Request, form url.Values) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id_token":      idTok,
			"access_token":  "acc_1",
			"refresh_token": "ref_1",
			"token_type":    "Bearer",
			"expires_in":    3600,
			"scope":         "openid openid offline_access " + PlanScope,
		})
	}
	res, err := client.ExchangeCode(context.Background(), "client_1", "code_1", "ver_1", "http://127.0.0.1:50000/auth/callback", "nonce_1")
	if err != nil {
		t.Fatalf("exchange failed: %v", err)
	}
	if res.AccessToken != "acc_1" || res.RefreshToken != "ref_1" || len(res.Scopes) != 3 {
		t.Fatalf("unexpected exchange result: %+v", res)
	}

	// 2. RefreshToken omits scope on request and accepts rotated token.
	tokenHandler = func(w http.ResponseWriter, r *http.Request, form url.Values) {
		if form.Has("scope") {
			t.Fatalf("refresh request must omit scope, got %v", form)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "acc_2",
			"refresh_token": "ref_2",
			"token_type":    "bearer",
			"expires_in":    1800,
		})
	}
	ref, err := client.RefreshToken(context.Background(), "client_1", "ref_1", []string{"openid", PlanScope})
	if err != nil || ref.AccessToken != "acc_2" || ref.RefreshToken != "ref_2" || len(ref.Scopes) != 2 {
		t.Fatalf("refresh failed: %+v err=%v", ref, err)
	}

	// 3. RefreshToken terminal nested error object vs 500 refresh_uncertain.
	tokenHandler = func(w http.ResponseWriter, r *http.Request, form url.Values) {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "refresh_token_reused"}})
	}
	_, err = client.RefreshToken(context.Background(), "client_1", "ref_2", nil)
	if code, ok := FailureCode(err); !ok || code != "refresh_token_reused" {
		t.Fatalf("expected refresh_token_reused, got %v", err)
	}
	tokenHandler = func(w http.ResponseWriter, r *http.Request, form url.Values) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`not-json`))
	}
	_, err = client.RefreshToken(context.Background(), "client_1", "ref_2", nil)
	if code, ok := FailureCode(err); !ok || code != "refresh_uncertain" {
		t.Fatalf("expected refresh_uncertain, got %v", err)
	}

	// 4. H3 ValidateRevocationEndpoint rejections.
	longURL := "https://auth.openai.com/" + strings.Repeat("a", 500)
	for _, bad := range []string{
		"",
		"http://auth.openai.com/revoke",
		"https://evil.openai.com/revoke",
		"https://auth.openai.com/",
		"https://auth.openai.com/a/../revoke",
		"https://auth.openai.com/revoke?x=1",
		"https://auth.openai.com/revoke#frag",
		"https://auth.openai.com/revoke%2f1",
		longURL,
	} {
		if _, ok := ValidateRevocationEndpoint(bad, DefaultIssuer); ok {
			t.Fatalf("expected invalid revocation endpoint %q", bad)
		}
	}

	// 5. RevokeRefreshToken retries transient discovery + revoke errors and succeeds.
	discoveryPayload = map[string]any{
		"issuer":              srv.URL,
		"revocation_endpoint": srv.URL + "/api/accounts/oauth/revoke",
	}
	if !client.RevokeRefreshToken(context.Background(), "client_1", "ref_2") {
		t.Fatal("expected RevokeRefreshToken to confirm after retries")
	}
	if discoveryCalls.Load() != 2 || revokeCalls.Load() != 3 {
		t.Fatalf("unexpected retry counts: discovery=%d revoke=%d", discoveryCalls.Load(), revokeCalls.Load())
	}
}
