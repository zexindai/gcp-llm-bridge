// Package server manages the isolated dual Unix domain socket HTTP servers.
package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"llm-bridge/auth/internal/drivers"
	"llm-bridge/auth/internal/store"
)

// ErrSocketInUse indicates another active process is listening on a target socket path.
var ErrSocketInUse = errors.New("unix socket is already in use")

var umaskMu sync.Mutex

// Options configures the dual Unix domain socket service.
type Options struct {
	AppSocket    string
	AdminSocket  string
	Registry     *drivers.Registry
	HealthCheck  func(context.Context) error
	PeerUIDCheck func(net.Conn) (uint32, error)
}

type boundSocket struct {
	path string
	dev  uint64
	ino  uint64
}

// Service owns the app.sock and admin.sock HTTP servers and socket files.
type Service struct {
	opts         Options
	appServer    *http.Server
	adminServer  *http.Server
	appLn        net.Listener
	adminLn      net.Listener
	bound        []boundSocket
	serviceLocks []*store.ServiceLock

	mu      sync.Mutex
	started bool
	closed  bool
	wg      sync.WaitGroup
}

// New constructs a dual-socket Service without binding listeners yet.
func New(opts Options) (*Service, error) {
	if opts.Registry == nil {
		return nil, errors.New("driver registry is required")
	}
	if opts.AppSocket == "" || opts.AdminSocket == "" {
		return nil, errors.New("app and admin socket paths are required")
	}
	return &Service{opts: opts}, nil
}

// Start validates socket directories, binds app.sock (0660) and admin.sock
// (0600 + SO_PEERCRED), and starts serving both sockets concurrently.
func (s *Service) Start() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return errors.New("service already started")
	}
	if s.closed {
		return errors.New("service already closed")
	}

	appDir, appStat, err := validateSocketParent(s.opts.AppSocket, true)
	if err != nil {
		return fmt.Errorf("invalid app socket directory: %w", err)
	}
	adminDir, adminStat, err := validateSocketParent(s.opts.AdminSocket, false)
	if err != nil {
		return fmt.Errorf("invalid admin socket directory: %w", err)
	}
	if appDir == adminDir || (appStat.Dev == adminStat.Dev && appStat.Ino == adminStat.Ino) {
		return errors.New("app and admin sockets must reside in distinct directories")
	}

	var svcLocks []*store.ServiceLock
	releaseLocks := func() {
		for _, l := range svcLocks {
			l.Release()
		}
	}
	for _, drv := range s.opts.Registry.Drivers() {
		if adm, ok := drv.(drivers.AdminLifecycleDriver); ok {
			l, err := adm.AcquireServiceLock()
			if err != nil {
				releaseLocks()
				return fmt.Errorf("acquire service lock for %s: %w", drv.Slot(), err)
			}
			svcLocks = append(svcLocks, l)
		}
	}

	appLn, appBound, err := bindUnixSocket(s.opts.AppSocket, 0o660)
	if err != nil {
		releaseLocks()
		return fmt.Errorf("bind app socket: %w", err)
	}
	adminRawLn, adminBound, err := bindUnixSocket(s.opts.AdminSocket, 0o600)
	if err != nil {
		_ = appLn.Close()
		unlinkOwnedSocket(appBound)
		releaseLocks()
		return fmt.Errorf("bind admin socket: %w", err)
	}

	peerCheck := s.opts.PeerUIDCheck
	if peerCheck == nil {
		peerCheck = peerCredUID
	}
	adminLn := &peerCredListener{
		Listener:    adminRawLn,
		expectedUID: uint32(os.Geteuid()),
		checkUID:    peerCheck,
	}

	healthCheck := s.opts.HealthCheck
	if healthCheck == nil {
		healthCheck = func(context.Context) error {
			for _, drv := range s.opts.Registry.Drivers() {
				if adm, ok := drv.(drivers.AdminLifecycleDriver); ok {
					if err := adm.CheckStorage(); err != nil {
						return err
					}
				}
			}
			return nil
		}
	}

	routerOpts := RouterOptions{
		Registry:    s.opts.Registry,
		HealthCheck: healthCheck,
	}
	s.appServer = &http.Server{
		Handler:           NewAppHandler(routerOpts),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 * 1024,
	}
	s.adminServer = &http.Server{
		Handler:           NewAdminHandler(routerOpts),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 * 1024,
	}
	s.appLn = appLn
	s.adminLn = adminLn
	s.bound = []boundSocket{appBound, adminBound}
	s.serviceLocks = svcLocks
	s.started = true

	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		_ = s.appServer.Serve(s.appLn)
	}()
	go func() {
		defer s.wg.Done()
		_ = s.adminServer.Serve(s.adminLn)
	}()

	return nil
}

// Shutdown gracefully stops both HTTP servers and unlinks only sockets whose
// (dev, ino) matches the instances bound by this Service.
func (s *Service) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	started := s.started
	appSrv := s.appServer
	adminSrv := s.adminServer
	bound := append([]boundSocket(nil), s.bound...)
	svcLocks := append([]*store.ServiceLock(nil), s.serviceLocks...)
	s.bound = nil
	s.serviceLocks = nil
	s.mu.Unlock()

	if !started {
		return nil
	}

	var errs []error
	if appSrv != nil {
		if err := appSrv.Shutdown(ctx); err != nil {
			errs = append(errs, err)
			_ = appSrv.Close()
		}
	}
	if adminSrv != nil {
		if err := adminSrv.Shutdown(ctx); err != nil {
			errs = append(errs, err)
			_ = adminSrv.Close()
		}
	}
	s.wg.Wait()

	for _, b := range bound {
		unlinkOwnedSocket(b)
	}
	for _, l := range svcLocks {
		l.Release()
	}
	return errors.Join(errs...)
}

func validateSocketParent(sockPath string, allowGroup bool) (string, *syscall.Stat_t, error) {
	if !filepath.IsAbs(sockPath) {
		return "", nil, errors.New("socket path must be absolute")
	}
	base := filepath.Base(sockPath)
	if base == "" || base == "." || base == ".." {
		return "", nil, errors.New("invalid socket filename")
	}
	parent := filepath.Dir(sockPath)
	info, err := os.Lstat(parent)
	if err != nil {
		return "", nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", nil, errors.New("socket parent must be a real directory, not a symlink")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return "", nil, errors.New("unable to inspect directory ownership")
	}
	if st.Uid != uint32(os.Geteuid()) {
		return "", nil, fmt.Errorf("directory owner %d does not match process euid %d", st.Uid, os.Geteuid())
	}
	perm := info.Mode().Perm()
	if allowGroup {
		if (perm&0o700) != 0o700 || (perm&0o027) != 0 {
			return "", nil, fmt.Errorf("insecure app socket directory mode %04o", perm)
		}
	} else {
		if perm != 0o700 {
			return "", nil, fmt.Errorf("admin socket directory mode must be 0700, got %04o", perm)
		}
	}
	resolved, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", nil, err
	}
	return resolved, st, nil
}

func prepareSocketPath(sockPath string) error {
	info, err := os.Lstat(sockPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("path %s exists and is not a unix socket", sockPath)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("existing socket %s is not owned by current user", sockPath)
	}
	conn, dialErr := net.DialTimeout("unix", sockPath, 200*time.Millisecond)
	if dialErr == nil {
		_ = conn.Close()
		return fmt.Errorf("%w: %s", ErrSocketInUse, sockPath)
	}
	if errors.Is(dialErr, syscall.ECONNREFUSED) {
		if rmErr := os.Remove(sockPath); rmErr != nil {
			return rmErr
		}
		return nil
	}
	return fmt.Errorf("cannot verify stale socket %s: %w", sockPath, dialErr)
}

func bindUnixSocket(sockPath string, mode os.FileMode) (*net.UnixListener, boundSocket, error) {
	if err := prepareSocketPath(sockPath); err != nil {
		return nil, boundSocket{}, err
	}

	umaskMu.Lock()
	oldUmask := syscall.Umask(0o177)
	ln, err := net.Listen("unix", sockPath)
	syscall.Umask(oldUmask)
	umaskMu.Unlock()
	if err != nil {
		return nil, boundSocket{}, err
	}

	uln, ok := ln.(*net.UnixListener)
	if !ok {
		_ = ln.Close()
		return nil, boundSocket{}, errors.New("expected unix listener")
	}
	// Disable Go's automatic unlink-on-close so Shutdown only deletes sockets
	// matching our recorded (dev, ino).
	uln.SetUnlinkOnClose(false)

	info, err := os.Lstat(sockPath)
	if err != nil {
		_ = uln.Close()
		return nil, boundSocket{}, err
	}
	if info.Mode()&os.ModeSocket == 0 {
		_ = uln.Close()
		return nil, boundSocket{}, errors.New("bound path is not a socket")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		_ = uln.Close()
		return nil, boundSocket{}, errors.New("unable to read socket inode")
	}
	bound := boundSocket{
		path: sockPath,
		dev:  uint64(st.Dev),
		ino:  st.Ino,
	}

	if err := os.Chmod(sockPath, mode); err != nil {
		_ = uln.Close()
		unlinkOwnedSocket(bound)
		return nil, boundSocket{}, err
	}
	return uln, bound, nil
}

func unlinkOwnedSocket(b boundSocket) {
	info, err := os.Lstat(b.path)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	if uint64(st.Dev) == b.dev && st.Ino == b.ino {
		_ = os.Remove(b.path)
	}
}

type peerCredListener struct {
	net.Listener
	expectedUID uint32
	checkUID    func(net.Conn) (uint32, error)
}

func (l *peerCredListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		uid, credErr := l.checkUID(conn)
		if credErr != nil || uid != l.expectedUID {
			_ = conn.Close()
			continue
		}
		return conn, nil
	}
}

func peerCredUID(conn net.Conn) (uint32, error) {
	uc, ok := conn.(*net.UnixConn)
	if !ok {
		return 0, errors.New("connection is not a unix socket")
	}
	raw, err := uc.SyscallConn()
	if err != nil {
		return 0, err
	}
	var (
		cred    *syscall.Ucred
		sockErr error
	)
	if err := raw.Control(func(fd uintptr) {
		cred, sockErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if sockErr != nil {
		return 0, sockErr
	}
	if cred == nil {
		return 0, errors.New("missing SO_PEERCRED credentials")
	}
	return cred.Uid, nil
}
