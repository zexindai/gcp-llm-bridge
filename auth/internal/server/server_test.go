package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"llm-bridge/auth/internal/config"
	"llm-bridge/auth/internal/drivers"
)

func buildTestRegistry(t *testing.T, overrides map[string]string) *drivers.Registry {
	t.Helper()
	raw := `{
	  "version": 1,
	  "upstreams": {
	    "gcp-ai-platform-1": {
	      "vendor": "google",
	      "protocol": "ai-platform",
	      "auth": {"type": "api_key", "secret_env": "KEY_AI_PLATFORM"},
	      "project_id": "proj-1",
	      "embedding_location": "us-central1",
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
			return "ai-platform-secret-xyz", true
		case "KEY_AI_STUDIO":
			return "ai-studio-secret-uvw", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := drivers.NewRegistry(cfg, drivers.RegistryOptions{
		OriginOverride:  overrides,
		CredentialsDir:  t.TempDir(),
		SIWCRetryDelays: []time.Duration{0, 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

func unixClient(sockPath string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
		Timeout: 5 * time.Second,
	}
}

func TestRouterRejectsSSRFTraversalAndWrongSurface(t *testing.T) {
	reg := buildTestRegistry(t, nil)
	appHandler := NewAppHandler(RouterOptions{Registry: reg})
	adminHandler := NewAdminHandler(RouterOptions{Registry: reg})

	// Test raw RequestURI anti-SSRF checks directly against handler.
	badTargets := []string{
		"/v1/egress/gcp-ai-platform-1/../chat/completions",
		"/v1/egress/gcp-ai-platform-1/chat%2Fcompletions",
		"/v1/egress/gcp-ai-platform-1/chat/completions?key=steal",
		"/v1/egress/gcp-ai-platform-1/chat/completions#frag",
		"/v1/egress/gcp-ai-platform-1//chat/completions",
		`/v1/egress/gcp-ai-platform-1/\chat`,
		"https://evil.invalid/chat/completions",
	}
	for _, target := range badTargets {
		req := httptest.NewRequest(http.MethodPost, "http://unix/dummy", strings.NewReader(`{}`))
		req.RequestURI = target
		rec := httptest.NewRecorder()
		appHandler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for bad target %q, got %d (%s)", target, rec.Code, rec.Body.String())
		}
	}

	// app.sock must not expose /admin/*; admin.sock must not expose /v1/egress/*.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/admin/upstreams/gcp-ai-platform-1/status", nil)
	req.RequestURI = "/admin/upstreams/gcp-ai-platform-1/status"
	appHandler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for /admin on app.sock, got %d", rec.Code)
	}

	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPost, "/v1/egress/gcp-ai-platform-1/chat/completions", strings.NewReader(`{}`))
	req2.RequestURI = "/v1/egress/gcp-ai-platform-1/chat/completions"
	adminHandler.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for /v1/egress on admin.sock, got %d", rec2.Code)
	}
}

func TestDualSocketLifecyclePermissionsAndPeerCred(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-goog-api-key") != "ai-platform-secret-xyz" {
			t.Fatalf("missing injected secret")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"chatcmpl-1"}`)
	}))
	defer upstream.Close()

	reg := buildTestRegistry(t, map[string]string{
		"https://aiplatform.googleapis.com": upstream.URL,
	})

	base := t.TempDir()
	appDir := filepath.Join(base, "app")
	adminDir := filepath.Join(base, "admin")
	if err := os.Mkdir(appDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(adminDir, 0o700); err != nil {
		t.Fatal(err)
	}
	appSock := filepath.Join(appDir, "app.sock")
	adminSock := filepath.Join(adminDir, "admin.sock")

	svc, err := New(Options{
		AppSocket:   appSock,
		AdminSocket: adminSock,
		Registry:    reg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Start(); err != nil {
		t.Fatalf("start dual socket service: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = svc.Shutdown(ctx)
	})

	// Check exact socket permissions.
	appInfo, err := os.Lstat(appSock)
	if err != nil || appInfo.Mode().Perm() != 0o660 {
		t.Fatalf("expected app.sock mode 0660, got %v err=%v", appInfo.Mode().Perm(), err)
	}
	adminInfo, err := os.Lstat(adminSock)
	if err != nil || adminInfo.Mode().Perm() != 0o600 {
		t.Fatalf("expected admin.sock mode 0600, got %v err=%v", adminInfo.Mode().Perm(), err)
	}

	appClient := unixClient(appSock)
	adminClient := unixClient(adminSock)

	// 1. /healthz and /status on app.sock and admin.sock.
	resp, err := appClient.Get("http://unix/healthz")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("app /healthz failed: %v %v", err, resp)
	}
	resp.Body.Close()

	resp, err = appClient.Get("http://unix/v1/upstreams/gcp-ai-platform-1/status")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("app status failed: %v", err)
	}
	var appStatus map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&appStatus)
	resp.Body.Close()
	if appStatus["connection"] != "configured" || appStatus["secret_env"] != nil {
		t.Fatalf("unexpected app status payload: %#v", appStatus)
	}

	resp, err = adminClient.Get("http://unix/admin/upstreams/gcp-ai-platform-1/status")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("admin status failed: %v", err)
	}
	var adminStatus map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&adminStatus)
	resp.Body.Close()
	if adminStatus["secret_env"] != "KEY_AI_PLATFORM" {
		t.Fatalf("unexpected admin status payload: %#v", adminStatus)
	}

	// 2. End-to-end egress over app.sock.
	resp, err = appClient.Post("http://unix/v1/egress/gcp-ai-platform-1/chat/completions", "application/json", strings.NewReader(`{"model":"x"}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("app egress failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != `{"id":"chatcmpl-1"}` {
		t.Fatalf("unexpected egress response %s", body)
	}

	// 3. Conflicting startup (different credentials dir, same socket paths) must refuse with ErrSocketInUse and NOT delete active sockets.
	conflictReg := buildTestRegistry(t, map[string]string{
		"https://aiplatform.googleapis.com": upstream.URL,
	})
	conflictSvc, err := New(Options{
		AppSocket:   appSock,
		AdminSocket: adminSock,
		Registry:    conflictReg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conflictSvc.Start(); !errors.Is(err, ErrSocketInUse) {
		t.Fatalf("expected ErrSocketInUse, got %v", err)
	}
	if _, err := os.Lstat(appSock); err != nil {
		t.Fatalf("active app.sock was deleted by conflicting start: %v", err)
	}
	if _, err := os.Lstat(adminSock); err != nil {
		t.Fatalf("active admin.sock was deleted by conflicting start: %v", err)
	}

	// 4. Shutdown unlinks sockets owned by this service.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := svc.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown error: %v", err)
	}
	if _, err := os.Lstat(appSock); !os.IsNotExist(err) {
		t.Fatalf("expected app.sock removed on shutdown, got %v", err)
	}
	if _, err := os.Lstat(adminSock); !os.IsNotExist(err) {
		t.Fatalf("expected admin.sock removed on shutdown, got %v", err)
	}
}

func TestAdminPeerCredAndDirectoryGuards(t *testing.T) {
	reg := buildTestRegistry(t, nil)
	base := t.TempDir()
	appDir := filepath.Join(base, "app")
	adminDir := filepath.Join(base, "admin")
	_ = os.Mkdir(appDir, 0o750)
	_ = os.Mkdir(adminDir, 0o700)

	// Foreign UID on SO_PEERCRED must drop the connection immediately.
	svc, err := New(Options{
		AppSocket:    filepath.Join(appDir, "app.sock"),
		AdminSocket:  filepath.Join(adminDir, "admin.sock"),
		Registry:     reg,
		PeerUIDCheck: func(net.Conn) (uint32, error) { return uint32(os.Geteuid()) + 1, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = svc.Shutdown(ctx)
	}()

	adminClient := unixClient(filepath.Join(adminDir, "admin.sock"))
	if resp, err := adminClient.Get("http://unix/healthz"); err == nil {
		resp.Body.Close()
		t.Fatal("expected foreign UID connection to admin.sock to be closed")
	}

	// Reject insecure admin directory permissions (e.g. 0750 instead of 0700).
	badAdminDir := filepath.Join(base, "bad-admin")
	_ = os.Mkdir(badAdminDir, 0o750)
	svcBad, err := New(Options{
		AppSocket:   filepath.Join(appDir, "app2.sock"),
		AdminSocket: filepath.Join(badAdminDir, "admin2.sock"),
		Registry:    reg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svcBad.Start(); err == nil {
		_ = svcBad.Shutdown(context.Background())
		t.Fatal("expected error for 0750 admin socket parent directory")
	}

	// Reject same parent directory for app.sock and admin.sock.
	sameDir := filepath.Join(base, "same")
	_ = os.Mkdir(sameDir, 0o700)
	svcSame, err := New(Options{
		AppSocket:   filepath.Join(sameDir, "app.sock"),
		AdminSocket: filepath.Join(sameDir, "admin.sock"),
		Registry:    reg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svcSame.Start(); err == nil {
		_ = svcSame.Shutdown(context.Background())
		t.Fatal("expected error when app and admin sockets share parent directory")
	}
}

func TestShutdownDoesNotUnlinkReplacedSocketInode(t *testing.T) {
	reg := buildTestRegistry(t, nil)
	base := t.TempDir()
	appDir := filepath.Join(base, "app")
	adminDir := filepath.Join(base, "admin")
	_ = os.Mkdir(appDir, 0o750)
	_ = os.Mkdir(adminDir, 0o700)
	appSock := filepath.Join(appDir, "app.sock")
	adminSock := filepath.Join(adminDir, "admin.sock")

	svc, err := New(Options{
		AppSocket:   appSock,
		AdminSocket: adminSock,
		Registry:    reg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Start(); err != nil {
		t.Fatal(err)
	}

	// Simulate an external replacement socket at appSock with a different inode.
	_ = os.Remove(appSock)
	replacement, err := net.Listen("unix", appSock)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()

	origInfo, _ := os.Lstat(appSock)
	origIno := origInfo.Sys().(*syscall.Stat_t).Ino

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := svc.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	afterInfo, err := os.Lstat(appSock)
	if err != nil {
		t.Fatalf("replacement socket was incorrectly unlinked by Shutdown: %v", err)
	}
	if afterInfo.Sys().(*syscall.Stat_t).Ino != origIno {
		t.Fatalf("unexpected inode change")
	}
}

func TestOAuthRoutesServiceLockConflictAndH8Healthz(t *testing.T) {
	raw := `{
	  "version": 1,
	  "upstreams": {
	    "chatgpt-personal": {
	      "vendor": "openai",
	      "protocol": "siwc-responses",
	      "auth": {"type": "oauth", "provider": "openai-siwc", "app": "chatgpt-oauth"},
	      "visibility": "personal"
	    }
	  }
	}`
	cfg, err := config.LoadFromBytes([]byte(raw), config.VisibilityAll, nil)
	if err != nil {
		t.Fatal(err)
	}
	credsDir := t.TempDir()
	reg, err := drivers.NewRegistry(cfg, drivers.RegistryOptions{CredentialsDir: credsDir})
	if err != nil {
		t.Fatal(err)
	}

	base := t.TempDir()
	appDir1 := filepath.Join(base, "app1")
	adminDir1 := filepath.Join(base, "admin1")
	_ = os.Mkdir(appDir1, 0o750)
	_ = os.Mkdir(adminDir1, 0o700)

	svc1, err := New(Options{
		AppSocket:   filepath.Join(appDir1, "app.sock"),
		AdminSocket: filepath.Join(adminDir1, "admin.sock"),
		Registry:    reg,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc1.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = svc1.Shutdown(ctx)
	}()

	// H6: a second instance sharing CredentialsDir cannot steal .service.lock even on different socket paths.
	appDir2 := filepath.Join(base, "app2")
	adminDir2 := filepath.Join(base, "admin2")
	_ = os.Mkdir(appDir2, 0o750)
	_ = os.Mkdir(adminDir2, 0o700)
	reg2, err := drivers.NewRegistry(cfg, drivers.RegistryOptions{CredentialsDir: credsDir})
	if err != nil {
		t.Fatal(err)
	}
	svc2, err := New(Options{
		AppSocket:   filepath.Join(appDir2, "app.sock"),
		AdminSocket: filepath.Join(adminDir2, "admin.sock"),
		Registry:    reg2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc2.Start(); err == nil {
		_ = svc2.Shutdown(context.Background())
		t.Fatal("expected H6 service lock conflict")
	}

	// Admin status & app status work for OAuth slot; models/refresh fail with 401 not_connected when disconnected.
	appClient := unixClient(filepath.Join(appDir1, "app.sock"))
	adminClient := unixClient(filepath.Join(adminDir1, "admin.sock"))

	resp, err := appClient.Get("http://unix/v1/upstreams/chatgpt-personal/models")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 not_connected on /models before pairing, got %d", resp.StatusCode)
	}

	respRef, err := adminClient.Post("http://unix/admin/upstreams/chatgpt-personal/refresh", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	respRef.Body.Close()
	if respRef.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 not_connected on admin /refresh before pairing, got %d", respRef.StatusCode)
	}

	// H8: hold .session.lock directly and confirm /healthz still returns 200 promptly.
	lockPath := filepath.Join(credsDir, "slots", "chatgpt-personal", ".session.lock")
	lf, err := os.OpenFile(lockPath, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		lf.Close()
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN)
		_ = lf.Close()
	}()

	respH, err := appClient.Get("http://unix/healthz")
	if err != nil || respH.StatusCode != http.StatusOK {
		t.Fatalf("H8 failed: /healthz blocked or failed while .session.lock held: %v %v", err, respH)
	}
	respH.Body.Close()
}
