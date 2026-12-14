package authorize

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"llm-bridge/auth/internal/oidc"
	"llm-bridge/auth/internal/store"
)

const (
	DefaultPort           = 18769
	DefaultLifetime       = time.Hour
	OperatorSocketName    = "authorize-op.sock"
	DefaultRuntimeDir     = "/run/llm-bridge-auth-op"
	RuntimeDirEnv         = "LLM_BRIDGE_AUTH_RUNTIME_DIR"
	ReauthorizeEnv        = "LLM_BRIDGE_REAUTHORIZE"
)

var (
	statusReplyRe = regexp.MustCompile(`^(pending|active) SHA256=([0-9a-f]{64})$`)
	opUmaskMu     sync.Mutex
)

// ServeOptions configures an interactive browser authorization session.
type ServeOptions struct {
	IP           string
	Port         int
	RuntimeDir   string
	Store        *store.Store
	OIDC         *oidc.Client
	Lifetime     time.Duration
	Reauthorize  bool
	Announce     func(url string)
	PeerUIDCheck func(net.Conn) (uint32, error)

	// AllowLoopbackForTest enables binding 127.0.0.1 exclusively inside unit tests.
	AllowLoopbackForTest bool
}

// OperatorStatusResult reports operator socket status and leaf certificate SHA-256 fingerprint.
type OperatorStatusResult struct {
	Authorize string `json:"authorize"`
	SHA256    string `json:"sha256"`
}

// RuntimeDirectory validates and returns the private 0700 operator socket directory.
func RuntimeDirectory(override string) (string, error) {
	dir := strings.TrimSpace(override)
	if dir == "" {
		dir = strings.TrimSpace(os.Getenv(RuntimeDirEnv))
	}
	if dir == "" {
		dir = DefaultRuntimeDir
	}
	if !filepath.IsAbs(dir) {
		return "", oidc.NewFailure("insecure_runtime_dir")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", oidc.NewFailure("insecure_runtime_dir")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() ||
		st.Uid != uint32(os.Geteuid()) || info.Mode().Perm() != 0o700 {
		return "", oidc.NewFailure("insecure_runtime_dir")
	}
	return dir, nil
}

// OperatorStatus queries the running authorize portal via its private Unix socket.
func OperatorStatus(runtimeDir string) (OperatorStatusResult, error) {
	reply, err := operatorRequest(runtimeDir, "status")
	if err != nil {
		return OperatorStatusResult{}, err
	}
	m := statusReplyRe.FindStringSubmatch(reply)
	if m == nil {
		return OperatorStatusResult{}, oidc.NewFailure("authorize_unavailable")
	}
	return OperatorStatusResult{Authorize: m[1], SHA256: m[2]}, nil
}

// OperatorApprove approves a 16-hex pairing label via the private operator Unix socket.
func OperatorApprove(runtimeDir, label string) (bool, error) {
	if !hex16Re.MatchString(label) {
		return false, oidc.NewFailure("invalid_label")
	}
	reply, err := operatorRequest(runtimeDir, label)
	if err != nil {
		return false, err
	}
	return reply == "approved", nil
}

func operatorRequest(runtimeDir, msg string) (string, error) {
	dir, err := RuntimeDirectory(runtimeDir)
	if err != nil {
		return "", err
	}
	sockPath := filepath.Join(dir, OperatorSocketName)
	conn, err := net.DialTimeout("unix", sockPath, 3*time.Second)
	if err != nil {
		return "", oidc.NewFailure("authorize_unavailable")
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	if _, err := io.WriteString(conn, msg); err != nil {
		return "", oidc.NewFailure("authorize_unavailable")
	}
	if uc, ok := conn.(*net.UnixConn); ok {
		_ = uc.CloseWrite()
	}
	buf, err := io.ReadAll(io.LimitReader(conn, 256))
	if err != nil {
		return "", oidc.NewFailure("authorize_unavailable")
	}
	return string(buf), nil
}

// Serve runs the short-lived LAN HTTPS pairing portal and private operator socket
// until completion, context cancellation, or timeout.
func Serve(ctx context.Context, opts ServeOptions) (*bool, error) {
	if opts.Store == nil {
		return nil, oidc.NewFailure("storage_error")
	}
	addr, err := netip.ParseAddr(opts.IP)
	if err != nil || !addr.Is4() {
		return nil, oidc.NewFailure("invalid_address")
	}
	if !isPrivateLAN(addr) && !(opts.AllowLoopbackForTest && addr.IsLoopback()) {
		return nil, oidc.NewFailure("invalid_address")
	}
	port := opts.Port
	if port == 0 && !opts.AllowLoopbackForTest {
		port = DefaultPort
	}
	if port < 0 || port > 65535 || (!opts.AllowLoopbackForTest && port < 1024) {
		return nil, oidc.NewFailure("invalid_port")
	}
	lifetime := opts.Lifetime
	if lifetime <= 0 {
		lifetime = DefaultLifetime
	}

	_ = os.Unsetenv("SSLKEYLOGFILE")
	opDir, err := RuntimeDirectory(opts.RuntimeDir)
	if err != nil {
		return nil, err
	}
	sockPath := filepath.Join(opDir, OperatorSocketName)

	st, err := opts.Store.Status()
	if err != nil {
		return nil, err
	}
	registered := st.ClientID != nil
	if opts.Reauthorize && !registered {
		return nil, oidc.NewFailure("not_registered")
	}
	if !opts.Reauthorize && registered {
		return nil, oidc.NewFailure("already_registered")
	}

	tlsCfg, fingerprint, err := TemporaryTLS(addr.String())
	if err != nil {
		return nil, oidc.NewFailure("authorization_failed")
	}
	flow := NewFlow(opts.Store, opts.OIDC, opts.Reauthorize)
	portal, err := NewPortal(addr.String(), port, tlsCfg, flow)
	if err != nil {
		return nil, oidc.NewFailure("listen_failed")
	}

	opLn, dev, ino, err := bindOperatorSocket(sockPath)
	if err != nil {
		_ = portal.Shutdown(context.Background())
		return nil, oidc.NewFailure("authorize_unavailable")
	}
	defer func() {
		_ = opLn.Close()
		unlinkOperatorSocket(sockPath, dev, ino)
	}()

	peerCheck := opts.PeerUIDCheck
	if peerCheck == nil {
		peerCheck = operatorPeerUID
	}

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- portal.Serve()
	}()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = portal.Shutdown(shutCtx)
		<-serveErrCh
	}()

	if opts.Announce != nil {
		opts.Announce(portal.URL())
	}

	opCtx, opCancel := context.WithTimeout(ctx, lifetime)
	defer opCancel()

	var opWg sync.WaitGroup
	opWg.Add(1)
	go func() {
		defer opWg.Done()
		select {
		case <-portal.Completed():
			opCancel()
		case <-opCtx.Done():
		}
	}()
	defer opWg.Wait()

	expectedUID := uint32(os.Geteuid())
	for {
		if opCtx.Err() != nil {
			break
		}
		_ = opLn.SetDeadline(time.Now().Add(100 * time.Millisecond))
		conn, err := opLn.Accept()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			break
		}
		handleOperatorConn(conn, expectedUID, peerCheck, portal, fingerprint)
	}

	return portal.Result(), nil
}

func handleOperatorConn(conn net.Conn, expectedUID uint32, checkUID func(net.Conn) (uint32, error), portal *Portal, fingerprint string) {
	defer conn.Close()
	uid, err := checkUID(conn)
	if err != nil || uid != expectedUID {
		return
	}
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	buf, err := io.ReadAll(io.LimitReader(conn, 32))
	if err != nil {
		return
	}
	req := string(buf)
	var reply string
	switch {
	case req == "status":
		state := "active"
		if portal.PendingLabel() != "" {
			state = "pending"
		}
		reply = fmt.Sprintf("%s SHA256=%s", state, fingerprint)
	case hex16Re.MatchString(req) && portal.Approve(req):
		reply = "approved"
	default:
		reply = "rejected"
	}
	_, _ = io.WriteString(conn, reply)
}

func bindOperatorSocket(sockPath string) (*net.UnixListener, uint64, uint64, error) {
	if info, err := os.Lstat(sockPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, 0, 0, errors.New("not a socket")
		}
		conn, dialErr := net.DialTimeout("unix", sockPath, 150*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			return nil, 0, 0, errors.New("socket active")
		}
		if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return nil, 0, 0, dialErr
		}
		if rmErr := os.Remove(sockPath); rmErr != nil {
			return nil, 0, 0, rmErr
		}
	}

	opUmaskMu.Lock()
	old := syscall.Umask(0o177)
	ln, err := net.Listen("unix", sockPath)
	syscall.Umask(old)
	opUmaskMu.Unlock()
	if err != nil {
		return nil, 0, 0, err
	}
	uln, ok := ln.(*net.UnixListener)
	if !ok {
		_ = ln.Close()
		return nil, 0, 0, errors.New("expected unix listener")
	}
	uln.SetUnlinkOnClose(false)

	info, err := os.Lstat(sockPath)
	if err != nil {
		_ = uln.Close()
		return nil, 0, 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		_ = uln.Close()
		return nil, 0, 0, errors.New("stat failed")
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = uln.Close()
		unlinkOperatorSocket(sockPath, uint64(st.Dev), st.Ino)
		return nil, 0, 0, err
	}
	return uln, uint64(st.Dev), st.Ino, nil
}

func unlinkOperatorSocket(sockPath string, dev, ino uint64) {
	info, err := os.Lstat(sockPath)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if ok && uint64(st.Dev) == dev && st.Ino == ino {
		_ = os.Remove(sockPath)
	}
}

func operatorPeerUID(conn net.Conn) (uint32, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a unix conn")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var sockErr error
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if sockErr != nil {
		return 0, sockErr
	}
	if cred == nil {
		return 0, errors.New("missing SO_PEERCRED")
	}
	return cred.Uid, nil
}
