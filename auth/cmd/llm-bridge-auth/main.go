// Command llm-bridge-auth runs the isolated upstream credential and egress daemon
// as well as one-shot management and browser pairing commands.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"llm-bridge/auth/internal/authorize"
	"llm-bridge/auth/internal/config"
	"llm-bridge/auth/internal/drivers"
	"llm-bridge/auth/internal/oidc"
	"llm-bridge/auth/internal/server"
)

func main() {
	_ = os.Unsetenv("SSLKEYLOGFILE")
	syscall.Umask(0o077)

	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		printUsage()
		return 2
	}
	switch args[0] {
	case "serve":
		return runServe(args[1:])
	case "healthcheck":
		return runHealthcheck(args[1:])
	case "status":
		return runSlotCommand("status", args[1:])
	case "models":
		return runSlotCommand("models", args[1:])
	case "probe":
		return runSlotCommand("probe", args[1:])
	case "refresh":
		return runSlotCommand("refresh", args[1:])
	case "revoke":
		return runSlotCommand("revoke", args[1:])
	case "authorize":
		return runAuthorize(args[1:])
	case "authorize-status":
		return runAuthorizeStatus(args[1:])
	case "approve":
		return runApprove(args[1:])
	case "-h", "--help", "help":
		printUsage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n", args[0])
		printUsage()
		return 2
	}
}

func runServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	configFile := fs.String("config", envOrDefault("CONFIG_FILE", "/app/config.json"), "path to config.json")
	envFile := fs.String("env-file", envOrDefault("AUTH_ENV_FILE", ""), "optional path to auth.env")
	appSocket := fs.String("app-socket", envOrDefault("AUTH_APP_SOCKET", "/run/llm-bridge-auth/app.sock"), "path to app unix socket")
	adminSocket := fs.String("admin-socket", envOrDefault("AUTH_ADMIN_SOCKET", "/run/llm-bridge-auth-admin/admin.sock"), "path to admin unix socket")
	credsDir := fs.String("credentials-dir", envOrDefault("AUTH_CREDENTIALS_DIR", drivers.DefaultCredentialsDir), "path to OAuth credentials directory")
	visibility := fs.String("visibility", envOrDefault("AUTH_VISIBILITY", config.VisibilityAll), "visibility filter: all, shared, or personal")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "unexpected positional arguments: %s\n", strings.Join(fs.Args(), " "))
		return 2
	}

	cfg, err := config.Load(config.Options{
		ConfigPath:  *configFile,
		EnvFilePath: *envFile,
		Visibility:  *visibility,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "configuration error: %v\n", err)
		return 1
	}

	reg, err := drivers.NewRegistry(cfg, drivers.RegistryOptions{CredentialsDir: *credsDir})
	if err != nil {
		fmt.Fprintf(os.Stderr, "driver initialization error: %v\n", err)
		return 1
	}

	svc, err := server.New(server.Options{
		AppSocket:   *appSocket,
		AdminSocket: *adminSocket,
		Registry:    reg,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "server configuration error: %v\n", err)
		return 1
	}
	if err := svc.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to start dual-socket server: %v\n", err)
		return 1
	}

	fmt.Fprintf(os.Stderr, "llm-bridge-auth listening (visibility=%s, upstreams=%d)\n", cfg.Visibility, len(cfg.Order))

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	signal.Stop(sigCh)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := svc.Shutdown(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "shutdown error: %v\n", err)
		return 1
	}
	return 0
}

func runSlotCommand(cmd string, args []string) int {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	slot := fs.String("slot", "", "upstream slot name")
	configFile := fs.String("config", envOrDefault("CONFIG_FILE", "/app/config.json"), "path to config.json")
	envFile := fs.String("env-file", envOrDefault("AUTH_ENV_FILE", ""), "optional path to auth.env")
	credsDir := fs.String("credentials-dir", envOrDefault("AUTH_CREDENTIALS_DIR", drivers.DefaultCredentialsDir), "path to OAuth credentials directory")
	adminSocket := fs.String("admin-socket", envOrDefault("AUTH_ADMIN_SOCKET", "/run/llm-bridge-auth-admin/admin.sock"), "path to admin unix socket")
	var viaAdmin *bool
	if cmd == "status" || cmd == "refresh" || cmd == "revoke" {
		viaAdmin = fs.Bool("via-admin", false, "execute against running daemon over admin.sock")
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if strings.TrimSpace(*slot) == "" {
		return printErrorJSON(cmd, "invalid_arguments", errors.New("--slot is required"))
	}
	if cmd == "probe" {
		if fs.NArg() != 1 || strings.TrimSpace(fs.Arg(0)) == "" {
			return printErrorJSON(cmd, "invalid_arguments", errors.New("probe requires SLUG argument"))
		}
	} else if fs.NArg() > 0 {
		return printErrorJSON(cmd, "invalid_arguments", errors.New("unexpected positional arguments"))
	}

	if viaAdmin != nil && *viaAdmin {
		return runViaAdminSocket(cmd, *adminSocket, *slot)
	}

	cfg, err := config.Load(config.Options{
		ConfigPath:  *configFile,
		EnvFilePath: *envFile,
		Slot:        *slot,
	})
	if err != nil {
		return printErrorJSON(cmd, "configuration_error", err)
	}
	reg, err := drivers.NewRegistry(cfg, drivers.RegistryOptions{CredentialsDir: *credsDir})
	if err != nil {
		return printErrorJSON(cmd, "driver_error", err)
	}
	drv, ok := reg.Get(*slot)
	if !ok {
		return printErrorJSON(cmd, "unknown_upstream", errors.New("unknown upstream slot"))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	switch cmd {
	case "status":
		st, err := drv.AdminStatus(ctx)
		if err != nil {
			return printFailure(cmd, err)
		}
		return printJSONStdout(st)

	case "models":
		cat, ok := drv.(drivers.ModelCatalogDriver)
		if !ok {
			return printErrorJSON(cmd, "unsupported_operation", nil)
		}
		models, err := cat.ListModels(ctx)
		if err != nil {
			return printFailure(cmd, err)
		}
		return printJSONStdout(map[string]any{"models": models})

	case "probe":
		adm, ok := drv.(drivers.AdminLifecycleDriver)
		if !ok {
			return printErrorJSON(cmd, "unsupported_operation", nil)
		}
		if err := adm.Probe(ctx, fs.Arg(0)); err != nil {
			return printFailure(cmd, err)
		}
		return printJSONStdout(map[string]string{"probe": "passed"})

	case "refresh":
		adm, ok := drv.(drivers.AdminLifecycleDriver)
		if !ok {
			return printErrorJSON(cmd, "unsupported_operation", nil)
		}
		st, err := adm.AdminRefresh(ctx)
		if err != nil {
			return printFailure(cmd, err)
		}
		return printJSONStdout(st)

	case "revoke":
		adm, ok := drv.(drivers.AdminLifecycleDriver)
		if !ok {
			return printErrorJSON(cmd, "unsupported_operation", nil)
		}
		res, err := adm.Store().Revoke(ctx, true)
		if err != nil {
			return printFailure(cmd, err)
		}
		return printJSONStdout(res)
	}
	return 2
}

func runViaAdminSocket(cmd, sockPath, slot string) int {
	method := http.MethodPost
	path := fmt.Sprintf("/admin/upstreams/%s/%s", slot, cmd)
	if cmd == "status" {
		method = http.MethodGet
	}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", sockPath)
			},
		},
		Timeout: 30 * time.Second,
	}
	req, err := http.NewRequest(method, "http://unix"+path, nil)
	if err != nil {
		return printErrorJSON(cmd, "operation_failed", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return printErrorJSON(cmd, "admin_socket_unavailable", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		fmt.Println(strings.TrimSpace(string(body)))
		return 0
	}
	fmt.Fprintln(os.Stderr, strings.TrimSpace(string(body)))
	return 1
}

func runAuthorize(args []string) int {
	fs := flag.NewFlagSet("authorize", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	slot := fs.String("slot", "", "OAuth upstream slot name")
	ip := fs.String("ip", envOrDefault("LLM_BRIDGE_AUTHORIZE_IP", ""), "private RFC1918 IPv4 bind address")
	portStr := fs.String("port", envOrDefault("LLM_BRIDGE_AUTHORIZE_PORT", strconv.Itoa(authorize.DefaultPort)), "HTTPS listener port (1024..65535)")
	reauthorize := fs.Bool("reauthorize", false, "re-authorize existing registration for the same account")
	configFile := fs.String("config", envOrDefault("CONFIG_FILE", "/app/config.json"), "path to config.json")
	credsDir := fs.String("credentials-dir", envOrDefault("AUTH_CREDENTIALS_DIR", drivers.DefaultCredentialsDir), "path to OAuth credentials directory")
	runtimeDir := fs.String("runtime-dir", envOrDefault(authorize.RuntimeDirEnv, authorize.DefaultRuntimeDir), "private 0700 directory for operator socket")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 || strings.TrimSpace(*slot) == "" || strings.TrimSpace(*ip) == "" {
		return printErrorJSON("authorize", "invalid_arguments", errors.New("--slot and --ip are required"))
	}
	rawReauth := os.Getenv(authorize.ReauthorizeEnv)
	if rawReauth != "" && rawReauth != "0" && rawReauth != "1" {
		return printErrorJSON("authorize", "invalid_arguments", nil)
	}
	reauth := *reauthorize || rawReauth == "1"

	port, err := strconv.Atoi(strings.TrimSpace(*portStr))
	if err != nil {
		return printErrorJSON("authorize", "invalid_port", err)
	}

	cfg, err := config.Load(config.Options{
		ConfigPath: *configFile,
		Slot:       *slot,
	})
	if err != nil {
		return printErrorJSON("authorize", "configuration_error", err)
	}
	reg, err := drivers.NewRegistry(cfg, drivers.RegistryOptions{CredentialsDir: *credsDir})
	if err != nil {
		return printErrorJSON("authorize", "driver_error", err)
	}
	drv, ok := reg.Get(*slot)
	if !ok {
		return printErrorJSON("authorize", "unknown_upstream", nil)
	}
	adm, ok := drv.(drivers.AdminLifecycleDriver)
	if !ok {
		return printErrorJSON("authorize", "unsupported_operation", nil)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	res, err := authorize.Serve(ctx, authorize.ServeOptions{
		IP:          strings.TrimSpace(*ip),
		Port:        port,
		RuntimeDir:  *runtimeDir,
		Store:       adm.Store(),
		Reauthorize: reauth,
		Announce: func(u string) {
			_ = printJSONStdout(map[string]string{"authorize": "waiting", "url": u})
		},
	})
	if err != nil {
		return printFailure("authorize", err)
	}
	if res == nil {
		return printErrorJSON("authorize", "authorization_incomplete", nil)
	}
	return printJSONStdout(map[string]bool{"plan_authorized": *res})
}

func runAuthorizeStatus(args []string) int {
	fs := flag.NewFlagSet("authorize-status", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	runtimeDir := fs.String("runtime-dir", envOrDefault(authorize.RuntimeDirEnv, authorize.DefaultRuntimeDir), "private 0700 directory for operator socket")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		return printErrorJSON("authorize-status", "invalid_arguments", nil)
	}
	res, err := authorize.OperatorStatus(*runtimeDir)
	if err != nil {
		return printFailure("authorize-status", err)
	}
	return printJSONStdout(res)
}

func runApprove(args []string) int {
	fs := flag.NewFlagSet("approve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	runtimeDir := fs.String("runtime-dir", envOrDefault(authorize.RuntimeDirEnv, authorize.DefaultRuntimeDir), "private 0700 directory for operator socket")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 1 {
		return printErrorJSON("approve", "invalid_arguments", nil)
	}
	approved, err := authorize.OperatorApprove(*runtimeDir, fs.Arg(0))
	if err != nil {
		return printFailure("approve", err)
	}
	_ = printJSONStdout(map[string]bool{"approved": approved})
	if !approved {
		return 1
	}
	return 0
}

func printJSONStdout(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return printErrorJSON("", "operation_failed", err)
	}
	fmt.Println(string(b))
	return 0
}

func printFailure(cmd string, err error) int {
	if code, ok := oidc.FailureCode(err); ok {
		return printErrorJSON(cmd, code, nil)
	}
	return printErrorJSON(cmd, "operation_failed", nil)
}

func printErrorJSON(cmd, code string, _ error) int {
	if cmd == "probe" {
		b, _ := json.Marshal(map[string]string{"probe": "failed", "error": code})
		fmt.Println(string(b))
		return 1
	}
	b, _ := json.Marshal(map[string]string{"error": code})
	fmt.Fprintln(os.Stderr, string(b))
	return 1
}

func runHealthcheck(args []string) int {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	appSocket := fs.String("app-socket", envOrDefault("AUTH_APP_SOCKET", "/run/llm-bridge-auth/app.sock"), "path to app unix socket")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 || strings.TrimSpace(*appSocket) == "" {
		return 2
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "unix", *appSocket)
			},
		},
		Timeout: 3 * time.Second,
	}
	req, err := http.NewRequest(http.MethodGet, "http://unix/healthz", nil)
	if err != nil {
		return 1
	}
	resp, err := client.Do(req)
	if err != nil {
		return 1
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func printUsage() {
	fmt.Fprintln(os.Stderr, "Usage: llm-bridge-auth <command> [flags]")
	fmt.Fprintln(os.Stderr, "Commands:")
	fmt.Fprintln(os.Stderr, "  serve              Start the app.sock and admin.sock HTTP servers")
	fmt.Fprintln(os.Stderr, "  healthcheck        Check app.sock /healthz for container HEALTHCHECK")
	fmt.Fprintln(os.Stderr, "  status             Inspect upstream slot status")
	fmt.Fprintln(os.Stderr, "  models             List visible models for an OAuth slot")
	fmt.Fprintln(os.Stderr, "  probe              Probe an OAuth model with a fixed synthetic prompt")
	fmt.Fprintln(os.Stderr, "  refresh            Refresh an OAuth slot's tokens")
	fmt.Fprintln(os.Stderr, "  revoke             Revoke and clear an OAuth slot's credentials")
	fmt.Fprintln(os.Stderr, "  authorize          Run the short-lived LAN HTTPS browser pairing portal")
	fmt.Fprintln(os.Stderr, "  authorize-status   Inspect active browser pairing status and leaf SHA-256")
	fmt.Fprintln(os.Stderr, "  approve            Approve a pending 16-hex browser pairing label")
}
