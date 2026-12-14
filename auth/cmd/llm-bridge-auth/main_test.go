package main

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestCLIUsageAndConfigFailFast(t *testing.T) {
	if code := run(nil); code != 2 {
		t.Fatalf("expected exit 2 on empty args, got %d", code)
	}
	if code := run([]string{"help"}); code != 0 {
		t.Fatalf("expected exit 0 on help, got %d", code)
	}
	if code := run([]string{"unknown"}); code != 2 {
		t.Fatalf("expected exit 2 on unknown command, got %d", code)
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{
	  "version": 1,
	  "upstreams": {
	    "ai-studio-primary": {
	      "vendor": "google",
	      "protocol": "ai-studio",
	      "auth": {"type": "api_key", "secret_env": "MISSING_KEY_XYZ"},
	      "visibility": "shared"
	    },
	    "chatgpt-personal": {
	      "vendor": "openai",
	      "protocol": "siwc-responses",
	      "auth": {"type": "oauth", "provider": "openai-siwc", "app": "chatgpt-oauth"},
	      "visibility": "personal"
	    }
	  }
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if code := run([]string{"serve", "--config", cfgPath}); code != 1 {
		t.Fatalf("expected exit 1 on missing upstream secret, got %d", code)
	}

	credsDir := filepath.Join(dir, "creds")
	// Slot-scoped status for OAuth must succeed even without auth.env API key env vars.
	if code := run([]string{"status", "--config", cfgPath, "--credentials-dir", credsDir, "--slot", "chatgpt-personal"}); code != 0 {
		t.Fatalf("expected exit 0 for oauth status without api_key env, got %d", code)
	}

	// Probe before connection returns exit 1 cleanly.
	if code := run([]string{"probe", "--config", cfgPath, "--credentials-dir", credsDir, "--slot", "chatgpt-personal", "gpt-5.3-codex"}); code != 1 {
		t.Fatalf("expected exit 1 for disconnected probe, got %d", code)
	}

	// Revoke when disconnected succeeds idempotently (revoked: false).
	if code := run([]string{"revoke", "--config", cfgPath, "--credentials-dir", credsDir, "--slot", "chatgpt-personal"}); code != 0 {
		t.Fatalf("expected exit 0 for disconnected revoke, got %d", code)
	}

	// Authorize rejects non-RFC1918 loopback IP.
	rtDir := filepath.Join(dir, "rt")
	_ = os.Mkdir(rtDir, 0o700)
	if code := run([]string{"authorize", "--config", cfgPath, "--credentials-dir", credsDir, "--runtime-dir", rtDir, "--slot", "chatgpt-personal", "--ip", "127.0.0.1"}); code != 1 {
		t.Fatalf("expected exit 1 for loopback IP on authorize, got %d", code)
	}

	// Operator commands handle missing portal and invalid label cleanly.
	if code := run([]string{"authorize-status", "--runtime-dir", rtDir}); code != 1 {
		t.Fatalf("expected exit 1 when authorize portal not running, got %d", code)
	}
	if code := run([]string{"approve", "--runtime-dir", rtDir, "bad-label"}); code != 1 {
		t.Fatalf("expected exit 1 for invalid approve label, got %d", code)
	}
}

func TestHealthcheckSubcommand(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "hc-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpDir) })

	sockPath := filepath.Join(tmpDir, "app.sock")
	if code := run([]string{"healthcheck", "--app-socket", sockPath}); code != 1 {
		t.Fatalf("expected exit 1 when app socket is absent, got %d", code)
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	status := http.StatusOK
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	if code := run([]string{"healthcheck", "--app-socket", sockPath}); code != 0 {
		t.Fatalf("expected exit 0 for healthy app socket, got %d", code)
	}

	status = http.StatusServiceUnavailable
	if code := run([]string{"healthcheck", "--app-socket", sockPath}); code != 1 {
		t.Fatalf("expected exit 1 for 503 healthcheck response, got %d", code)
	}
}
