package drivers

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"llm-bridge/auth/internal/config"
	"llm-bridge/auth/internal/oidc"
	"llm-bridge/auth/internal/store"
)

func setupSIWCDriver(t *testing.T, handler func(w http.ResponseWriter, r *http.Request), maxConc, maxChars int) (*openAISIWCDriver, *store.Store, func()) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/.well-known/jwks.json" {
			eBytes := big.NewInt(int64(priv.E)).Bytes()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []any{map[string]any{
					"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
					"n": base64.RawURLEncoding.EncodeToString(priv.N.Bytes()),
					"e": base64.RawURLEncoding.EncodeToString(eBytes),
				}},
			})
			return
		}
		handler(w, r)
	}))

	oidcClient := oidc.NewClient(nil)
	oidcClient.Now = func() time.Time { return now }
	oidcClient.RetryDelays = []time.Duration{0, 0}
	oidcClient.Endpoints = oidc.Endpoints{
		Issuer:       srv.URL,
		AuthorizeURL: srv.URL + "/authorize",
		TokenURL:     srv.URL + "/token",
		JWKSURL:      srv.URL + "/.well-known/jwks.json",
		DiscoveryURL: srv.URL + "/discovery",
		Resource:     oidc.DefaultResource,
	}

	rawCfg := map[string]any{
		"version": 1,
		"upstreams": map[string]any{
			"chatgpt-personal": map[string]any{
				"vendor":   "openai",
				"protocol": "siwc-responses",
				"auth": map[string]any{
					"type":     "oauth",
					"provider": "openai-siwc",
					"app":      "chatgpt-oauth",
				},
				"visibility":      "personal",
				"max_concurrency": maxConc,
				"max_body_bytes":  1024 * 1024,
				"max_text_chars":  maxChars,
			},
		},
	}
	cfgBytes, _ := json.Marshal(rawCfg)
	cfg, err := config.LoadFromBytes(cfgBytes, config.VisibilityAll, nil)
	if err != nil {
		t.Fatal(err)
	}

	credsDir := t.TempDir()
	reg, err := NewRegistry(cfg, RegistryOptions{
		CredentialsDir:  credsDir,
		OIDCClient:      oidcClient,
		OriginOverride:  map[string]string{defaultOpenAIAPIOrigin: srv.URL},
		SIWCRetryDelays: []time.Duration{0, 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	drv, _ := reg.Get("chatgpt-personal")
	siwcDrv := drv.(*openAISIWCDriver)

	// Import valid session into store.
	st := siwcDrv.Store()
	initSt, err := st.Status()
	if err != nil {
		t.Fatal(err)
	}
	hb, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "k1"})
	cb, _ := json.Marshal(map[string]any{
		"iss": srv.URL, "aud": "cid_1", "sub": "sub_1", "nonce": "n1",
		"iat": now.Unix(), "exp": now.Unix() + 3600,
	})
	in := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	sum := sha256.Sum256([]byte(in))
	sig, _ := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	idTok := in + "." + base64.RawURLEncoding.EncodeToString(sig)

	_, err = st.ImportSession(context.Background(), store.ImportPayload{
		App:        "chatgpt-oauth",
		HostID:     initSt.HostID,
		TransferID: "11111111-1111-4111-8111-111111111111",
		Login: &oidc.LoginResult{
			ClientID:     "cid_1",
			Issuer:       srv.URL,
			Subject:      "sub_1",
			IDToken:      idTok,
			Nonce:        "n1",
			AccessToken:  "oauth_access_tok",
			RefreshToken: "oauth_refresh_tok",
			ExpiresAt:    float64(now.Unix() + 3600),
			Scopes:       []string{"openid", "offline_access", oidc.PlanScope},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	return siwcDrv, st, srv.Close
}

func TestSIWCPayloadValidationAndModelCatalog(t *testing.T) {
	drv, _, cleanup := setupSIWCDriver(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []any{
					map[string]any{"slug": "gpt-5.3-codex", "display_name": "GPT-5.3 Codex", "visibility": "list"},
					map[string]any{"slug": "hidden-model", "display_name": "Hidden", "visibility": "hide"},
				},
			})
		}
	}, 4, 200)
	defer cleanup()

	models, err := drv.ListModels(context.Background())
	if err != nil || len(models) != 1 || models[0].Slug != "gpt-5.3-codex" {
		t.Fatalf("unexpected models catalog: %+v err=%v", models, err)
	}

	badPayloads := []string{
		`{"model":"gpt-5.3-codex","model":"gpt-5.3-codex","input":[{"role":"user","content":"hi"}]}`,
		`{"model":"gpt-5.3-codex","input":[{"role":"user","content":"hi"}],"temperature":0.7}`,
		`{"model":"gpt-5.3-codex","input":[{"role":"user","content":"hi"}],"max_output_tokens":100}`,
		`{"model":"gpt-5.3-codex","input":[{"role":"user","content":"hi"}],"previous_response_id":"resp_1"}`,
		`{"model":"gpt-5.3-codex","input":[{"role":"user","content":"hi"}],"store":true}`,
		`{"model":"gpt-5.3-codex","input":[{"role":"user","content":[{"type":"input_image","image_url":"http://insecure.example/x.png"}]}]}`,
		`{"model":"gpt-5.3-codex","input":[{"role":"user","content":[{"type":"input_file","file_id":"file_123"}]}]}`,
		`{"model":"gpt-5.3-codex","input":[{"role":"user","content":"` + strings.Repeat("a", 201) + `"}]}`,
	}
	for _, body := range badPayloads {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/egress/chatgpt-personal/v1/responses", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		drv.ServeEgress(rec, req, "/v1/responses")
		if rec.Code != http.StatusBadRequest && rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("expected 400/413 for bad payload %s, got %d", body, rec.Code)
		}
	}

	// Unlisted model returns 400 model_not_available.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/egress/chatgpt-personal/v1/responses", strings.NewReader(`{"model":"hidden-model","input":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	drv.ServeEgress(rec, req, "/v1/responses")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "model_not_available") {
		t.Fatalf("expected 400 model_not_available, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestSIWCH2RetriesMissingContentTypeStreamingAndNonStreaming(t *testing.T) {
	var postAttempt atomic.Int32
	var mode atomic.Int32 // 0: transient 503 x2 then missing-CT SSE ok; 1: upstream_unavailable 503 (must NOT retry!); 2: non-stream invalid missing-CT

	drv, st, cleanup := setupSIWCDriver(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []any{map[string]any{"slug": "gpt-5.3-codex", "display_name": "GPT-5.3 Codex", "visibility": "list"}},
			})
			return
		}
		if r.URL.Path == "/v1/responses" {
			var gotBody map[string]any
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &gotBody)
			if gotBody["store"] != false || gotBody["stream"] != true {
				t.Fatalf("expected upstream forced store=false stream=true, got %v", gotBody)
			}

			n := postAttempt.Add(1)
			switch mode.Load() {
			case 0:
				if n <= 2 {
					w.Header().Set("X-Request-Id", "up-req-retry")
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = io.WriteString(w, `{"error":{"code":"subscription_sharing_usage_unavailable"}}`)
					return
				}
				// Missing Content-Type on HTTP 200 SSE compatible mode!
				w.Header().Set("X-Request-Id", "up-req-ok")
				w.Header()["Content-Type"] = nil
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n")
				_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n")
				_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"error\":null,\"usage\":{\"input_tokens\":10,\"output_tokens\":2,\"total_tokens\":12}}}\n\n")
			case 1:
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"error":{"code":"upstream_unavailable"}}`)
			case 2:
				// HTTP 200 missing Content-Type, but first event is NOT response.created -> must fail 502!
				w.Header()["Content-Type"] = nil
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"bad\"}\n\n")
			}
		}
	}, 4, 20000)
	defer cleanup()

	// Seed a usage_limit_reason first to prove completion clears it.
	if err := st.RecordUsageLimit(store.UsageLimitReason); err != nil {
		t.Fatal(err)
	}

	// 1. Streaming mode: retries 2 transient 503s, accepts missing Content-Type 200 SSE, clears usage_limit_reason, forwards X-Upstream-Request-Id.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/egress/chatgpt-personal/v1/responses",
		strings.NewReader(`{"model":"gpt-5.3-codex","stream":true,"input":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	drv.ServeEgress(rec, req, "/v1/responses")
	if rec.Code != http.StatusOK || rec.Header().Get("X-Upstream-Request-Id") != "up-req-ok" ||
		!strings.Contains(rec.Body.String(), "event: response.completed") || postAttempt.Load() != 3 {
		t.Fatalf("unexpected streaming outcome: code=%d hdr=%q attempts=%d body=%s",
			rec.Code, rec.Header().Get("X-Upstream-Request-Id"), postAttempt.Load(), rec.Body.String())
	}
	stNow, _ := st.Status()
	if stNow.PauseReason != nil {
		t.Fatalf("expected usage_limit_reason cleared on completion, got %v", *stNow.PauseReason)
	}

	// 2. Non-streaming mode aggregates response.completed into JSON object.
	postAttempt.Store(0)
	recJSON := httptest.NewRecorder()
	reqJSON := httptest.NewRequest(http.MethodPost, "/v1/egress/chatgpt-personal/v1/responses",
		strings.NewReader(`{"model":"gpt-5.3-codex","stream":false,"input":[{"role":"user","content":"hi"}]}`))
	reqJSON.Header.Set("Content-Type", "application/json")
	drv.ServeEgress(recJSON, reqJSON, "/v1/responses")
	if recJSON.Code != http.StatusOK || recJSON.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("expected 200 JSON aggregated response, got %d %q %s", recJSON.Code, recJSON.Header().Get("Content-Type"), recJSON.Body.String())
	}
	var respObj map[string]any
	if err := json.Unmarshal(recJSON.Body.Bytes(), &respObj); err != nil || respObj["id"] != "resp_1" || respObj["status"] != "completed" {
		t.Fatalf("unexpected aggregated JSON: %s", recJSON.Body.String())
	}

	// 3. H2: generic upstream_unavailable 503 MUST NOT be retried (attempts == 1).
	mode.Store(1)
	postAttempt.Store(0)
	recNoRetry := httptest.NewRecorder()
	reqNoRetry := httptest.NewRequest(http.MethodPost, "/v1/egress/chatgpt-personal/v1/responses",
		strings.NewReader(`{"model":"gpt-5.3-codex","stream":false,"input":[{"role":"user","content":"hi"}]}`))
	reqNoRetry.Header.Set("Content-Type", "application/json")
	drv.ServeEgress(recNoRetry, reqNoRetry, "/v1/responses")
	if recNoRetry.Code != http.StatusServiceUnavailable || postAttempt.Load() != 1 {
		t.Fatalf("H2 violated: expected single attempt 503, got code=%d attempts=%d", recNoRetry.Code, postAttempt.Load())
	}

	// 4. Invalid missing-Content-Type first event fails with 502 invalid_response_stream.
	mode.Store(2)
	recBadCT := httptest.NewRecorder()
	reqBadCT := httptest.NewRequest(http.MethodPost, "/v1/egress/chatgpt-personal/v1/responses",
		strings.NewReader(`{"model":"gpt-5.3-codex","stream":true,"input":[{"role":"user","content":"hi"}]}`))
	reqBadCT.Header.Set("Content-Type", "application/json")
	drv.ServeEgress(recBadCT, reqBadCT, "/v1/responses")
	if recBadCT.Code != http.StatusBadGateway || !strings.Contains(recBadCT.Body.String(), "invalid_response_stream") {
		t.Fatalf("expected 502 invalid_response_stream, got %d %s", recBadCT.Code, recBadCT.Body.String())
	}
}

func TestSIWCConcurrencyGateAccountSignalsAndProbe(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var returnIneligible atomic.Bool

	drv, st, cleanup := setupSIWCDriver(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"models": []any{map[string]any{"slug": "gpt-5.3-codex", "display_name": "GPT-5.3 Codex", "visibility": "list"}},
			})
		case "/v1/responses":
			if returnIneligible.Load() {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, `{"error":{"code":"subscription_sharing_user_not_eligible"}}`)
				return
			}
			select {
			case <-firstStarted:
			default:
				close(firstStarted)
			}
			<-releaseFirst
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"error\":null}}\n\n")
		}
	}, 1, 20000)
	defer cleanup()

	var wg sync.WaitGroup
	wg.Add(1)
	rec1 := httptest.NewRecorder()
	go func() {
		defer wg.Done()
		req1 := httptest.NewRequest(http.MethodPost, "/v1/egress/chatgpt-personal/v1/responses",
			strings.NewReader(`{"model":"gpt-5.3-codex","stream":false,"input":[{"role":"user","content":"hi"}]}`))
		req1.Header.Set("Content-Type", "application/json")
		drv.ServeEgress(rec1, req1, "/v1/responses")
	}()

	<-firstStarted
	// Second concurrent call exceeds max_concurrency=1 -> 409 busy.
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/v1/egress/chatgpt-personal/v1/responses",
		strings.NewReader(`{"model":"gpt-5.3-codex","stream":false,"input":[{"role":"user","content":"hi"}]}`))
	req2.Header.Set("Content-Type", "application/json")
	drv.ServeEgress(rec2, req2, "/v1/responses")
	if rec2.Code != http.StatusConflict || !strings.Contains(rec2.Body.String(), `"busy"`) {
		close(releaseFirst)
		t.Fatalf("expected 409 busy, got %d %s", rec2.Code, rec2.Body.String())
	}

	// AdminRefresh while inference active also returns busy.
	if _, err := drv.AdminRefresh(context.Background()); err == nil {
		close(releaseFirst)
		t.Fatal("expected busy error on AdminRefresh during active inference")
	}

	close(releaseFirst)
	wg.Wait()
	if rec1.Code != http.StatusOK {
		t.Fatalf("expected first request 200, got %d %s", rec1.Code, rec1.Body.String())
	}

	// Probe succeeds when upstream completes.
	if err := drv.Probe(context.Background(), "gpt-5.3-codex"); err != nil {
		t.Fatalf("expected Probe success, got %v", err)
	}

	// H5: subscription_sharing_user_not_eligible persists pause & blocks further calls.
	returnIneligible.Store(true)
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPost, "/v1/egress/chatgpt-personal/v1/responses",
		strings.NewReader(`{"model":"gpt-5.3-codex","stream":false,"input":[{"role":"user","content":"hi"}]}`))
	req3.Header.Set("Content-Type", "application/json")
	drv.ServeEgress(rec3, req3, "/v1/responses")
	if rec3.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on ineligible user, got %d", rec3.Code)
	}
	stAfter, _ := st.Status()
	if stAfter.Action != "check_account" || stAfter.PauseReason == nil || *stAfter.PauseReason != store.IneligibleReason {
		t.Fatalf("expected H5 persisted check_account pause, got %+v", stAfter)
	}
}
