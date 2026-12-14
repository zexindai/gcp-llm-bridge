package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validFullConfig = `{
  "version": 1,
  "upstreams": {
    "gcp-ai-platform-1": {
      "vendor": "google",
      "protocol": "ai-platform",
      "auth": {
        "type": "api_key",
        "secret_env": "UPSTREAM_GCP_AI_PLATFORM_1_KEY"
      },
      "project_id": "my-gcp-project-1",
      "embedding_location": "us-central1",
      "visibility": "shared",
      "billing": {
        "mode": "payg",
        "pricing": "gcp-global-standard"
      }
    },
    "gcp-ai-studio-3": {
      "vendor": "google",
      "protocol": "ai-studio",
      "auth": {
        "type": "api_key",
        "secret_env": "UPSTREAM_GCP_AI_STUDIO_3_KEY"
      },
      "visibility": "shared"
    },
    "chatgpt-personal": {
      "vendor": "openai",
      "protocol": "siwc-responses",
      "auth": {
        "type": "oauth",
        "provider": "openai-siwc",
        "app": "chatgpt-oauth"
      },
      "visibility": "personal",
      "billing": {
        "mode": "subscription"
      },
      "max_concurrency": 6,
      "max_body_bytes": 1048576,
      "max_text_chars": 50000
    }
  }
}`

func mapLookup(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestLoadFromBytesValidAndDefaults(t *testing.T) {
	env := mapLookup(map[string]string{
		"UPSTREAM_GCP_AI_PLATFORM_1_KEY": "AIzaSyValidAIPlatformKey123",
		"UPSTREAM_GCP_AI_STUDIO_3_KEY":   "AIzaSyAIStudioKey456",
	})
	cfg, err := LoadFromBytes([]byte(validFullConfig), VisibilityAll, env)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(cfg.Upstreams) != 3 {
		t.Fatalf("expected 3 upstreams, got %d", len(cfg.Upstreams))
	}

	aiPlatform := cfg.Upstreams["gcp-ai-platform-1"]
	if aiPlatform.Secret != "AIzaSyValidAIPlatformKey123" {
		t.Fatalf("unexpected ai-platform secret")
	}
	if aiPlatform.Billing.Mode != BillingPayg || aiPlatform.Billing.Pricing != "gcp-global-standard" {
		t.Fatalf("unexpected ai-platform billing: %+v", aiPlatform.Billing)
	}

	aiStudio := cfg.Upstreams["gcp-ai-studio-3"]
	if aiStudio.Billing.Mode != BillingPayg || aiStudio.Billing.Pricing != "" {
		t.Fatalf("expected default payg billing for ai-studio, got %+v", aiStudio.Billing)
	}

	oauth := cfg.Upstreams["chatgpt-personal"]
	if oauth.MaxConcurrency != 6 || oauth.MaxBodyBytes != 1048576 || oauth.MaxTextChars != 50000 {
		t.Fatalf("unexpected siwc limits: %+v", oauth)
	}

	// Ensure secrets are never serialized to JSON.
	raw, err := json.Marshal(aiPlatform)
	if err != nil {
		t.Fatalf("marshal upstream: %v", err)
	}
	if strings.Contains(string(raw), "AIzaSyValidAIPlatformKey123") {
		t.Fatalf("secret leaked in JSON marshaling: %s", raw)
	}

	secrets := cfg.AllSecrets()
	if len(secrets) != 2 || secrets[0] != "AIzaSyValidAIPlatformKey123" || secrets[1] != "AIzaSyAIStudioKey456" {
		t.Fatalf("expected secrets sorted longest-first, got %#v", secrets)
	}
}

func TestVisibilityFilteringSkipsUnusedSecretsButValidatesStructure(t *testing.T) {
	// Only personal visibility enabled: should not require shared API keys.
	cfg, err := LoadFromBytes([]byte(validFullConfig), VisibilityPersonal, mapLookup(map[string]string{}))
	if err != nil {
		t.Fatalf("unexpected error for personal visibility: %v", err)
	}
	if len(cfg.Upstreams) != 1 || cfg.Upstreams["chatgpt-personal"] == nil {
		t.Fatalf("expected only chatgpt-personal, got %#v", cfg.Upstreams)
	}

	// Shared visibility only requires shared secrets.
	cfgShared, err := LoadFromBytes([]byte(validFullConfig), VisibilityShared, mapLookup(map[string]string{
		"UPSTREAM_GCP_AI_PLATFORM_1_KEY": "AIzaSyValidAIPlatformKey123",
		"UPSTREAM_GCP_AI_STUDIO_3_KEY":   "AIzaSyAIStudioKey456",
	}))
	if err != nil {
		t.Fatalf("unexpected error for shared visibility: %v", err)
	}
	if len(cfgShared.Upstreams) != 2 {
		t.Fatalf("expected 2 shared upstreams, got %d", len(cfgShared.Upstreams))
	}

	// Broken non-selected upstream must still fail structural validation.
	broken := strings.Replace(validFullConfig, `"mode": "subscription"`, `"mode": "invalid_mode"`, 1)
	if _, err := LoadFromBytes([]byte(broken), VisibilityShared, mapLookup(map[string]string{
		"UPSTREAM_GCP_AI_PLATFORM_1_KEY": "AIzaSyValidAIPlatformKey123",
		"UPSTREAM_GCP_AI_STUDIO_3_KEY":   "AIzaSyAIStudioKey456",
	})); err == nil {
		t.Fatal("expected structural failure even for filtered-out slot")
	}

	// Filter matching zero upstreams must fail.
	onlyShared := `{
	  "version": 1,
	  "upstreams": {
	    "gcp-ai-studio-2": {
	      "vendor": "google",
	      "protocol": "ai-studio",
	      "auth": {"type": "api_key", "secret_env": "KEY_2"},
	      "visibility": "shared"
	    }
	  }
	}`
	if _, err := LoadFromBytes([]byte(onlyShared), VisibilityPersonal, mapLookup(nil)); err == nil {
		t.Fatal("expected error when visibility matches no upstreams")
	}
}

func TestStrictJSONAndSchemaRejections(t *testing.T) {
	env := mapLookup(map[string]string{
		"KEY_1": "valid-real-key-987654321",
	})

	cases := []struct {
		name string
		raw  string
	}{
		{
			name: "duplicate top-level key",
			raw:  `{"version":1,"version":1,"upstreams":{"s":{"vendor":"google","protocol":"ai-studio","auth":{"type":"api_key","secret_env":"KEY_1"},"visibility":"shared"}}}`,
		},
		{
			name: "duplicate nested key with unicode escape",
			raw:  `{"version":1,"upstreams":{"s":{"vendor":"google","protocol":"ai-studio","auth":{"type":"api_key","\u0074ype":"api_key","secret_env":"KEY_1"},"visibility":"shared"}}}`,
		},
		{
			name: "unknown field",
			raw:  `{"version":1,"extra":true,"upstreams":{"s":{"vendor":"google","protocol":"ai-studio","auth":{"type":"api_key","secret_env":"KEY_1"},"visibility":"shared"}}}`,
		},
		{
			name: "trailing JSON document",
			raw:  `{"version":1,"upstreams":{"s":{"vendor":"google","protocol":"ai-studio","auth":{"type":"api_key","secret_env":"KEY_1"},"visibility":"shared"}}}{}`,
		},
		{
			name: "null root",
			raw:  `null`,
		},
		{
			name: "bad version",
			raw:  `{"version":2,"upstreams":{"s":{"vendor":"google","protocol":"ai-studio","auth":{"type":"api_key","secret_env":"KEY_1"},"visibility":"shared"}}}`,
		},
		{
			name: "slot traversal",
			raw:  `{"version":1,"upstreams":{"a..b":{"vendor":"google","protocol":"ai-studio","auth":{"type":"api_key","secret_env":"KEY_1"},"visibility":"shared"}}}`,
		},
		{
			name: "pricing path traversal",
			raw:  `{"version":1,"upstreams":{"s":{"vendor":"google","protocol":"ai-studio","auth":{"type":"api_key","secret_env":"KEY_1"},"visibility":"shared","billing":{"mode":"payg","pricing":"a..b"}}}}`,
		},
		{
			name: "pricing on subscription",
			raw:  `{"version":1,"upstreams":{"s":{"vendor":"google","protocol":"ai-studio","auth":{"type":"api_key","secret_env":"KEY_1"},"visibility":"shared","billing":{"mode":"subscription","pricing":"gcp-global-standard"}}}}`,
		},
		{
			name: "empty pricing string",
			raw:  `{"version":1,"upstreams":{"s":{"vendor":"google","protocol":"ai-studio","auth":{"type":"api_key","secret_env":"KEY_1"},"visibility":"shared","billing":{"mode":"payg","pricing":""}}}}`,
		},
		{
			name: "ai-platform missing project_id",
			raw:  `{"version":1,"upstreams":{"s":{"vendor":"google","protocol":"ai-platform","auth":{"type":"api_key","secret_env":"KEY_1"},"visibility":"shared"}}}`,
		},
		{
			name: "ai-platform invalid embedding_location",
			raw:  `{"version":1,"upstreams":{"s":{"vendor":"google","protocol":"ai-platform","project_id":"proj-1","embedding_location":"global","auth":{"type":"api_key","secret_env":"KEY_1"},"visibility":"shared"}}}`,
		},
		{
			name: "ai-studio forbids project_id",
			raw:  `{"version":1,"upstreams":{"s":{"vendor":"google","protocol":"ai-studio","project_id":"proj-1","auth":{"type":"api_key","secret_env":"KEY_1"},"visibility":"shared"}}}`,
		},
		{
			name: "ai-platform empty embedding_location",
			raw:  `{"version":1,"upstreams":{"s":{"vendor":"google","protocol":"ai-platform","project_id":"proj-1","embedding_location":"","auth":{"type":"api_key","secret_env":"KEY_1"},"visibility":"shared"}}}`,
		},
		{
			name: "invalid visibility",
			raw:  `{"version":1,"upstreams":{"s":{"vendor":"google","protocol":"ai-studio","auth":{"type":"api_key","secret_env":"KEY_1"},"visibility":"public"}}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadFromBytes([]byte(tc.raw), VisibilityAll, env); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestSecretValidationAndEnvFile(t *testing.T) {
	badSecrets := []string{
		"",
		"   ",
		"replace-me-with-key",
		"CHANGE_ME_12345",
		"your_api_key_here",
		"placeholder-key",
		"key with space",
		"key\nnewline",
		"<secret>",
	}
	for _, bad := range badSecrets {
		if _, err := ValidateSecret("UPSTREAM_TEST_KEY", bad); err == nil {
			t.Fatalf("expected rejection for secret %q", bad)
		}
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	envPath := filepath.Join(dir, "auth.env")

	if err := os.WriteFile(cfgPath, []byte(`{
	  "version": 1,
	  "upstreams": {
	    "gcp-ai-platform-1": {
	      "vendor": "google",
	      "protocol": "ai-platform",
	      "auth": {"type": "api_key", "secret_env": "UPSTREAM_GCP_AI_PLATFORM_1_KEY"},
	      "project_id": "proj-1",
	      "visibility": "shared"
	    }
	  }
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envPath, []byte(`
# comment
export UPSTREAM_GCP_AI_PLATFORM_1_KEY="AIzaSyFromEnvFile12345"
UNUSED_QUOTED='single-quoted'
`), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(Options{
		ConfigPath:  cfgPath,
		EnvFilePath: envPath,
		Visibility:  VisibilityAll,
		EnvLookup:   mapLookup(nil),
	})
	if err != nil {
		t.Fatalf("unexpected Load error: %v", err)
	}
	up := cfg.Upstreams["gcp-ai-platform-1"]
	if up.Secret != "AIzaSyFromEnvFile12345" || up.EmbeddingLocation != DefaultEmbeddingLocation {
		t.Fatalf("unexpected loaded ai-platform config: %+v", up)
	}

	// Process env overrides env file.
	cfgOverride, err := Load(Options{
		ConfigPath:  cfgPath,
		EnvFilePath: envPath,
		Visibility:  VisibilityAll,
		EnvLookup:   mapLookup(map[string]string{"UPSTREAM_GCP_AI_PLATFORM_1_KEY": "AIzaSyProcessEnv999"}),
	})
	if err != nil {
		t.Fatalf("unexpected Load override error: %v", err)
	}
	if cfgOverride.Upstreams["gcp-ai-platform-1"].Secret != "AIzaSyProcessEnv999" {
		t.Fatalf("expected process env override")
	}
}

func TestUnifiedConfigWithClientsSection(t *testing.T) {
	env := mapLookup(map[string]string{"KEY_1": "valid-real-key-987654321"})
	unified := `{
	  "version": 1,
	  "upstreams": {
	    "google-ai-studio-1": {
	      "vendor": "google",
	      "protocol": "ai-studio",
	      "auth": {"type": "api_key", "secret_env": "KEY_1"},
	      "visibility": "shared"
	    }
	  },
	  "clients": {
	    "selfuse": {
	      "key_env": "CLIENT_KEY_SELFUSE",
	      "routes": [{"models": ["google/gemini-4-hydrogen"], "upstream": "google-ai-studio-1"}]
	    }
	  }
	}`
	cfg, err := LoadFromBytes([]byte(unified), VisibilityAll, env)
	if err != nil {
		t.Fatalf("expected unified config with clients section to load cleanly: %v", err)
	}
	if len(cfg.Upstreams) != 1 || cfg.Upstreams["google-ai-studio-1"] == nil {
		t.Fatalf("unexpected upstreams: %#v", cfg.Upstreams)
	}

	dupInClients := strings.Replace(unified, `"selfuse": {`, `"selfuse": {"key_env": "A", "key_env": "B",`, 1)
	if _, err := LoadFromBytes([]byte(dupInClients), VisibilityAll, env); err == nil {
		t.Fatal("expected duplicate key inside clients section to be rejected")
	}
}
