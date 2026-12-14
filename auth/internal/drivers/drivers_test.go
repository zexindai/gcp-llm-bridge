package drivers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"llm-bridge/auth/internal/config"
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	raw := `{
	  "version": 1,
	  "upstreams": {
	    "gcp-ai-platform-1": {
	      "vendor": "google",
	      "protocol": "ai-platform",
	      "auth": {"type": "api_key", "secret_env": "KEY_AI_PLATFORM"},
	      "project_id": "proj-abc",
	      "embedding_location": "europe-west4",
	      "visibility": "shared"
	    },
	    "gcp-ai-studio-3": {
	      "vendor": "google",
	      "protocol": "ai-studio",
	      "auth": {"type": "api_key", "secret_env": "KEY_AI_STUDIO"},
	      "visibility": "shared"
	    },
	    "chatgpt-personal": {
	      "vendor": "openai",
	      "protocol": "siwc-responses",
	      "auth": {"type": "oauth", "provider": "openai-siwc", "app": "chatgpt-oauth"},
	      "visibility": "personal"
	    }
	  }
	}`
	cfg, err := config.LoadFromBytes([]byte(raw), config.VisibilityAll, func(k string) (string, bool) {
		switch k {
		case "KEY_AI_PLATFORM":
			return "ai-platform-secret-123", true
		case "KEY_AI_STUDIO":
			return "ai-studio-secret-456", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("load test config: %v", err)
	}
	return cfg
}

func TestGoogleAIPlatformAndAIStudioRoutingAndCredentials(t *testing.T) {
	type captured struct {
		path   string
		header http.Header
	}
	var gotAIPlatformChat, gotAIPlatformEmbed, gotAIStudio []captured

	aiPlatformChatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAIPlatformChat = append(gotAIPlatformChat, captured{path: r.URL.Path, header: r.Header.Clone()})
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":"ai-platform-chat"}`)
	}))
	defer aiPlatformChatSrv.Close()

	aiPlatformEmbedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAIPlatformEmbed = append(gotAIPlatformEmbed, captured{path: r.URL.Path, header: r.Header.Clone()})
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":"ai-platform-embed"}`)
	}))
	defer aiPlatformEmbedSrv.Close()

	aiStudioSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAIStudio = append(gotAIStudio, captured{path: r.URL.Path, header: r.Header.Clone()})
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":"ai-studio"}`)
	}))
	defer aiStudioSrv.Close()

	reg, err := NewRegistry(testConfig(t), RegistryOptions{
		OriginOverride: map[string]string{
			"https://aiplatform.googleapis.com":              aiPlatformChatSrv.URL,
			"https://europe-west4-aiplatform.googleapis.com": aiPlatformEmbedSrv.URL,
			"https://generativelanguage.googleapis.com":      aiStudioSrv.URL,
		},
	})
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}

	aiPlatformDrv, ok := reg.Get("gcp-ai-platform-1")
	if !ok {
		t.Fatal("missing gcp-ai-platform-1")
	}
	aiStudioDrv, ok := reg.Get("gcp-ai-studio-3")
	if !ok {
		t.Fatal("missing gcp-ai-studio-3")
	}

	// AI Platform allowed paths.
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/chat/completions", "/v1/projects/proj-abc/locations/global/endpoints/openapi/chat/completions"},
		{"/embeddings/models/gemini-embedding-001:predict", "/v1/projects/proj-abc/locations/europe-west4/publishers/google/models/gemini-embedding-001:predict"},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/egress/gcp-ai-platform-1"+tc.path, strings.NewReader(`{}`))
		aiPlatformDrv.ServeEgress(rec, req, tc.path)
		if rec.Code != http.StatusOK {
			t.Fatalf("ai-platform %s returned %d: %s", tc.path, rec.Code, rec.Body.String())
		}
	}
	if len(gotAIPlatformChat) != 1 || gotAIPlatformChat[0].path != "/v1/projects/proj-abc/locations/global/endpoints/openapi/chat/completions" ||
		gotAIPlatformChat[0].header.Get("x-goog-api-key") != "ai-platform-secret-123" ||
		gotAIPlatformChat[0].header.Get("Authorization") != "" {
		t.Fatalf("unexpected ai-platform chat request: %+v", gotAIPlatformChat)
	}
	if len(gotAIPlatformEmbed) != 1 || gotAIPlatformEmbed[0].path != "/v1/projects/proj-abc/locations/europe-west4/publishers/google/models/gemini-embedding-001:predict" ||
		gotAIPlatformEmbed[0].header.Get("x-goog-api-key") != "ai-platform-secret-123" {
		t.Fatalf("unexpected ai-platform embed request: %+v", gotAIPlatformEmbed)
	}

	// AI Studio allowed paths & differing auth header styles.
	for _, path := range []string{
		"/openai/chat/completions",
		"/models/gemini-4-hydrogen:generateContent",
		"/models/gemini-embedding-2:countTokens",
		"/models/gemini-embedding-2:embedContent",
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/egress/gcp-ai-studio-3"+path, strings.NewReader(`{}`))
		aiStudioDrv.ServeEgress(rec, req, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("ai-studio %s returned %d: %s", path, rec.Code, rec.Body.String())
		}
	}
	if len(gotAIStudio) != 4 {
		t.Fatalf("expected 4 ai-studio calls, got %d", len(gotAIStudio))
	}
	if gotAIStudio[0].path != "/v1beta/openai/chat/completions" ||
		gotAIStudio[0].header.Get("Authorization") != "Bearer ai-studio-secret-456" ||
		gotAIStudio[0].header.Get("x-goog-api-key") != "" {
		t.Fatalf("unexpected ai-studio openai request: %+v", gotAIStudio[0])
	}
	for i, wantPath := range []string{
		"/v1beta/models/gemini-4-hydrogen:generateContent",
		"/v1beta/models/gemini-embedding-2:countTokens",
		"/v1beta/models/gemini-embedding-2:embedContent",
	} {
		entry := gotAIStudio[i+1]
		if entry.path != wantPath || entry.header.Get("x-goog-api-key") != "ai-studio-secret-456" || entry.header.Get("Authorization") != "" {
			t.Fatalf("unexpected ai-studio native request %d: %+v", i, entry)
		}
	}

	// Disallowed paths return 404 path_not_allowed.
	for _, bad := range []struct {
		drv  Driver
		path string
	}{
		{aiPlatformDrv, "/models/gemini-4-neon:generateContent"},
		{aiPlatformDrv, "/embeddings/models/a..b:predict"},
		{aiPlatformDrv, "/embeddings/models/foo/bar:predict"},
		{aiStudioDrv, "/chat/completions"},
		{aiStudioDrv, "/models/gemini:deleteModel"},
		{aiStudioDrv, "/models/sub/model:generateContent"},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/egress/slot"+bad.path, strings.NewReader(`{}`))
		bad.drv.ServeEgress(rec, req, bad.path)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404 for %s %s, got %d", bad.drv.Slot(), bad.path, rec.Code)
		}
	}
}

func TestStatusesAndSIWCUninitialized(t *testing.T) {
	reg, err := NewRegistry(testConfig(t), RegistryOptions{CredentialsDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	aiPlatformDrv, _ := reg.Get("gcp-ai-platform-1")
	st, err := aiPlatformDrv.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(st)
	if string(b) != `{"slot":"gcp-ai-platform-1","auth_type":"api_key","connection":"configured"}` {
		t.Fatalf("unexpected api_key status JSON: %s", b)
	}

	oauthDrv, _ := reg.Get("chatgpt-personal")
	ost, err := oauthDrv.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ob, _ := json.Marshal(ost)
	if !strings.Contains(string(ob), `"pause_reason":null`) || !strings.Contains(string(ob), `"connection":"disconnected"`) {
		t.Fatalf("unexpected oauth status JSON: %s", ob)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/egress/chatgpt-personal/v1/responses", strings.NewReader(`{"model":"gpt-5.3-codex","input":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	oauthDrv.ServeEgress(rec, req, "/v1/responses")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 not_connected for uninitialized siwc egress, got %d (%s)", rec.Code, rec.Body.String())
	}
}
