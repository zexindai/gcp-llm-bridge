package store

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
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"llm-bridge/auth/internal/oidc"
)

func genRSA(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func makeJWT(t *testing.T, key *rsa.PrivateKey, issuer, clientID, sub, nonce string, exp int64) string {
	t.Helper()
	hb, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "k1"})
	cb, _ := json.Marshal(map[string]any{
		"iss":   issuer,
		"aud":   clientID,
		"sub":   sub,
		"nonce": nonce,
		"iat":   exp - 600,
		"exp":   exp,
	})
	in := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func newTestOIDC(t *testing.T, priv *rsa.PrivateKey, handler func(w http.ResponseWriter, r *http.Request), nowFn func() time.Time) (*oidc.Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/jwks.json" {
			eBytes := big.NewInt(int64(priv.E)).Bytes()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []any{map[string]any{
					"kty": "RSA",
					"kid": "k1",
					"use": "sig",
					"alg": "RS256",
					"n":   base64.RawURLEncoding.EncodeToString(priv.N.Bytes()),
					"e":   base64.RawURLEncoding.EncodeToString(eBytes),
				}},
			})
			return
		}
		handler(w, r)
	}))
	client := oidc.NewClient(nil)
	client.RetryDelays = []time.Duration{0, 0}
	client.Now = nowFn
	client.Endpoints = oidc.Endpoints{
		Issuer:       srv.URL,
		AuthorizeURL: srv.URL + "/api/accounts/authorize",
		TokenURL:     srv.URL + "/api/accounts/oauth/token",
		JWKSURL:      srv.URL + "/.well-known/jwks.json",
		DiscoveryURL: srv.URL + "/.well-known/openid-configuration",
		Resource:     oidc.DefaultResource,
	}
	return client, srv
}

func TestReadSyntheticLegacySessionJSONAndH8NonBlockingHealthz(t *testing.T) {
	priv := genRSA(t)
	now := time.Unix(1_800_000_000, 0)

	var refreshStarted = make(chan struct{})
	var releaseRefresh = make(chan struct{})
	var refreshCalls atomic.Int32

	var srv *httptest.Server
	var client *oidc.Client
	client, srv = newTestOIDC(t, priv, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/accounts/oauth/token" {
			refreshCalls.Add(1)
			select {
			case <-refreshStarted:
			default:
				close(refreshStarted)
			}
			<-releaseRefresh
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "acc_new",
				"refresh_token": "ref_new",
				"token_type":    "Bearer",
				"expires_in":    3600,
			})
		}
	}, func() time.Time { return now })
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "chatgpt-personal")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Synthetic chatgpt-oauth session.json fixture with near-expiry token.
	idTok := makeJWT(t, priv, srv.URL, "app_client_1", "sub_1", "nonce_1", now.Unix()+3600)
	sample := map[string]any{
		"app":     "chatgpt-oauth",
		"host_id": "urn:uuid:11111111-1111-4111-8111-111111111111",
		"registration": map[string]any{
			"client_id": "app_client_1",
			"issuer":    srv.URL,
			"subject":   "sub_1",
		},
		"credentials": map[string]any{
			"id_token":      idTok,
			"nonce":         "nonce_1",
			"access_token":  "acc_old",
			"refresh_token": "ref_old",
			"expires_at":    float64(now.Unix()) + 10.0, // within 60s refresh margin
			"scopes":        []string{"openid", "offline_access", oidc.PlanScope},
		},
		"transfers":          []string{"22222222-2222-4222-8222-222222222222"},
		"pause_reason":       nil,
		"usage_limit_reason": nil,
	}
	raw, _ := json.Marshal(sample)
	if err := os.WriteFile(filepath.Join(dir, "session.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := New("chatgpt-personal", dir, "chatgpt-oauth", client)
	if err != nil {
		t.Fatal(err)
	}

	// Launch 8 concurrent AccessToken callers -> must trigger only 1 refresh (single-flight).
	const workers = 8
	var wg sync.WaitGroup
	tokens := make([]string, workers)
	errs := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tokens[idx], errs[idx] = st.AccessToken(context.Background())
		}(i)
	}

	<-refreshStarted

	// While refresh holds .session.lock, CheckStorage() (used by /healthz) MUST NOT block (H8)!
	healthDone := make(chan error, 1)
	go func() {
		healthDone <- st.CheckStorage()
	}()
	select {
	case herr := <-healthDone:
		if herr != nil {
			t.Fatalf("CheckStorage failed during slow refresh: %v", herr)
		}
	case <-time.After(1 * time.Second):
		close(releaseRefresh)
		t.Fatal("H8 violated: CheckStorage blocked behind active refresh lock")
	}

	close(releaseRefresh)
	wg.Wait()

	if refreshCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 upstream refresh call under concurrency, got %d", refreshCalls.Load())
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil || tokens[i] != "acc_new" {
			t.Fatalf("worker %d failed: tok=%q err=%v", i, tokens[i], errs[i])
		}
	}
}

func TestRefreshUncertainTerminalErrorsH1AndH5(t *testing.T) {
	priv := genRSA(t)
	now := time.Unix(1_800_000_000, 0)

	var mode atomic.Int32 // 0=500 uncertain, 1=refresh_token_reused, 2=revoke ok
	var srv *httptest.Server
	var client *oidc.Client
	client, srv = newTestOIDC(t, priv, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/oauth/token":
			if mode.Load() == 0 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"boom"}`))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"refresh_token_reused"}`))
		case "/.well-known/openid-configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":              srv.URL,
				"revocation_endpoint": srv.URL + "/revoke",
			})
		case "/revoke":
			w.WriteHeader(http.StatusOK)
		}
	}, func() time.Time { return now })
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "slot")
	st, err := New("chatgpt-personal", dir, "chatgpt-oauth", client)
	if err != nil {
		t.Fatal(err)
	}

	initialStatus, err := st.Status()
	if err != nil || initialStatus.Connection != "disconnected" {
		t.Fatalf("unexpected initial status: %+v err=%v", initialStatus, err)
	}

	// Import initial session.
	idTok := makeJWT(t, priv, srv.URL, "cid_1", "sub_1", "nonce_1", now.Unix()+600)
	t1 := "33333333-3333-4333-8333-333333333333"
	imported, err := st.ImportSession(context.Background(), ImportPayload{
		App:        "chatgpt-oauth",
		HostID:     initialStatus.HostID,
		TransferID: t1,
		Login: &oidc.LoginResult{
			ClientID:     "cid_1",
			Issuer:       srv.URL,
			Subject:      "sub_1",
			IDToken:      idTok,
			Nonce:        "nonce_1",
			AccessToken:  "acc_1",
			RefreshToken: "ref_1",
			ExpiresAt:    float64(now.Unix() + 10), // immediately triggers refresh
			Scopes:       []string{"openid", "offline_access", oidc.PlanScope},
		},
	})
	if err != nil || imported.Connection != "connected" || !imported.PlanAuthorized {
		t.Fatalf("import failed: %+v err=%v", imported, err)
	}

	// 1. Refresh network/500 failure leaves refresh_uncertain and blocks subsequent reuse.
	_, err = st.AccessToken(context.Background())
	if code, _ := oidc.FailureCode(err); code != RefreshUncertain {
		t.Fatalf("expected refresh_uncertain, got %v", err)
	}
	_, err = st.AccessToken(context.Background())
	if code, _ := oidc.FailureCode(err); code != RefreshUncertain {
		t.Fatalf("expected persisted refresh_uncertain blocking reuse, got %v", err)
	}

	// Revoke while refresh_uncertain reports unconfirmed + advances transfers (H1).
	svcLock, err := st.AcquireServiceLock()
	if err != nil {
		t.Fatal(err)
	}
	// Offline revoke while service running must fail with service_running.
	if _, rerr := st.Revoke(context.Background(), true); rerr == nil {
		t.Fatal("expected service_running when offline revoke called while service lock held")
	} else if code, _ := oidc.FailureCode(rerr); code != "service_running" {
		t.Fatalf("expected service_running, got %v", rerr)
	}
	svcLock.Release()

	revRes, err := st.Revoke(context.Background(), true)
	if err != nil || !revRes.Revoked || revRes.RemoteRevocation != "unconfirmed" || revRes.Action != "check_chatgpt_settings" {
		t.Fatalf("unexpected revoke result from refresh_uncertain: %+v err=%v", revRes, err)
	}
	if revRes.Status.TransferID == nil || *revRes.Status.TransferID == t1 {
		t.Fatalf("H1 failed: transfers did not advance on revoke")
	}

	// H1: stale previous_transfer_id (t1) must fail with transfer_conflict.
	_, err = st.ImportSession(context.Background(), ImportPayload{
		App:                "chatgpt-oauth",
		HostID:             initialStatus.HostID,
		PreviousTransferID: &t1,
		TransferID:         "44444444-4444-4444-8444-444444444444",
		Login: &oidc.LoginResult{
			ClientID:     "cid_1",
			Issuer:       srv.URL,
			Subject:      "sub_1",
			IDToken:      idTok,
			Nonce:        "nonce_1",
			AccessToken:  "acc_2",
			RefreshToken: "ref_2",
			ExpiresAt:    float64(now.Unix() + 3600),
			Scopes:       []string{"openid", "offline_access", oidc.PlanScope},
		},
	})
	if code, _ := oidc.FailureCode(err); code != "transfer_conflict" {
		t.Fatalf("expected transfer_conflict, got %v", err)
	}

	// Re-import using latest transfer ID succeeds, then test H5 ineligible & terminal refresh error.
	t3 := "55555555-5555-4555-8555-555555555555"
	_, err = st.ImportSession(context.Background(), ImportPayload{
		App:                "chatgpt-oauth",
		HostID:             initialStatus.HostID,
		PreviousTransferID: revRes.Status.TransferID,
		TransferID:         t3,
		Login: &oidc.LoginResult{
			ClientID:     "cid_1",
			Issuer:       srv.URL,
			Subject:      "sub_1",
			IDToken:      idTok,
			Nonce:        "nonce_1",
			AccessToken:  "acc_2",
			RefreshToken: "ref_2",
			ExpiresAt:    float64(now.Unix() + 10),
			Scopes:       []string{"openid", "offline_access", oidc.PlanScope},
		},
	})
	if err != nil {
		t.Fatalf("re-import with current transfer failed: %v", err)
	}

	// Terminal refresh error clears credentials and sets reauth_required.
	mode.Store(1)
	_, err = st.AdminRefresh(context.Background())
	if code, _ := oidc.FailureCode(err); code != "refresh_token_reused" {
		t.Fatalf("expected refresh_token_reused, got %v", err)
	}
	stAfterTerm, _ := st.Status()
	if stAfterTerm.Connection != "reauth_required" || stAfterTerm.Action != "reauthorize" || stAfterTerm.ClientID == nil {
		t.Fatalf("unexpected status after terminal error: %+v", stAfterTerm)
	}

	// H5: RecordIneligible persists pause & blocks access; UsageLimit persists & clears.
	t4 := "66666666-6666-4666-8666-666666666666"
	_, err = st.ImportSession(context.Background(), ImportPayload{
		App:                "chatgpt-oauth",
		HostID:             initialStatus.HostID,
		PreviousTransferID: &t3,
		TransferID:         t4,
		Login: &oidc.LoginResult{
			ClientID:     "cid_1",
			Issuer:       srv.URL,
			Subject:      "sub_1",
			IDToken:      idTok,
			Nonce:        "nonce_1",
			AccessToken:  "acc_3",
			RefreshToken: "ref_3",
			ExpiresAt:    float64(now.Unix() + 3600),
			Scopes:       []string{"openid", "offline_access", oidc.PlanScope},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordUsageLimit(UsageLimitReason); err != nil {
		t.Fatal(err)
	}
	ulSt, _ := st.Status()
	if ulSt.Action != "manage_usage" || ulSt.PauseReason == nil || *ulSt.PauseReason != UsageLimitReason {
		t.Fatalf("expected manage_usage status, got %+v", ulSt)
	}
	if err := st.ClearUsageLimit(); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordIneligible(IneligibleReason); err != nil {
		t.Fatal(err)
	}
	h5St, _ := st.Status()
	if h5St.Action != "check_account" || h5St.PlanAuthorized {
		t.Fatalf("H5 failed: expected check_account & plan_authorized=false, got %+v", h5St)
	}
	if _, err := st.AccessToken(context.Background()); err == nil {
		t.Fatal("H5 failed: AccessToken should be blocked when user_not_eligible")
	}
}

func TestInsecureStoragePermissionsAndSymlinkRejected(t *testing.T) {
	base := t.TempDir()
	badDir := filepath.Join(base, "badperm")
	if err := os.Mkdir(badDir, 0o755); err != nil {
		t.Fatal(err)
	}
	st, _ := New("slot", badDir, "chatgpt-oauth", nil)
	if _, err := st.Status(); err == nil {
		t.Fatal("expected insecure_storage for 0755 directory")
	} else if code, _ := oidc.FailureCode(err); code != "insecure_storage" {
		t.Fatalf("expected insecure_storage, got %v", err)
	}

	symDir := filepath.Join(base, "symdir")
	if err := os.Symlink(badDir, symDir); err != nil {
		t.Fatal(err)
	}
	stSym, _ := New("slot", symDir, "chatgpt-oauth", nil)
	if _, err := stSym.Status(); err == nil {
		t.Fatal("expected rejection for symlink directory")
	}
}
