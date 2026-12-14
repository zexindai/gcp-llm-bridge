// Package store manages private per-slot OAuth credentials with strict
// filesystem confinement (os.OpenRoot), lock ordering (.service.lock -> .session.lock),
// atomic replacement, and anti-replay state transitions.
package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"llm-bridge/auth/internal/config"
	"llm-bridge/auth/internal/oidc"
)

const (
	RefreshMargin = 60.0

	sessionFileName     = "session.json"
	tempSessionFileName = ".session.tmp"
	sessionLockFileName = ".session.lock"
	serviceLockFileName = ".service.lock"

	UsageLimitReason = "subscription_sharing_usage_limit_exceeded"
	IneligibleReason = "subscription_sharing_user_not_eligible"
	RefreshUncertain = "refresh_uncertain"
	SignedOutReason  = "signed_out"
	InvalidClient    = "invalid_client"
)

var (
	uuid4Re = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

	clearedPauseReasons = map[string]struct{}{
		"invalid_grant":             {},
		"invalid_refresh_token":     {},
		"token_expired":             {},
		"refresh_token_expired":     {},
		"refresh_token_invalidated": {},
		"refresh_token_reused":      {},
		SignedOutReason:             {},
	}

	allPauseReasons = map[string]struct{}{
		"invalid_grant":             {},
		"invalid_refresh_token":     {},
		"token_expired":             {},
		"refresh_token_expired":     {},
		"refresh_token_invalidated": {},
		"refresh_token_reused":      {},
		SignedOutReason:             {},
		InvalidClient:               {},
		RefreshUncertain:            {},
		IneligibleReason:            {},
	}
)

// Registration holds the issued OAuth client registration and subject identity.
type Registration struct {
	ClientID string `json:"client_id"`
	Issuer   string `json:"issuer"`
	Subject  string `json:"subject"`
}

// Credentials holds the slot's OAuth tokens and scopes.
type Credentials struct {
	IDToken      string   `json:"id_token"`
	Nonce        string   `json:"nonce"`
	AccessToken  *string  `json:"access_token"`
	RefreshToken *string  `json:"refresh_token"`
	ExpiresAt    float64  `json:"expires_at"`
	Scopes       []string `json:"scopes"`
}

// Record mirrors the chatgpt-oauth session.json schema for zero-relogin migration.
type Record struct {
	App              string        `json:"app"`
	HostID           string        `json:"host_id"`
	Registration     *Registration `json:"registration"`
	Credentials      *Credentials  `json:"credentials"`
	Transfers        []string      `json:"transfers"`
	PauseReason      *string       `json:"pause_reason"`
	UsageLimitReason *string       `json:"usage_limit_reason"`
}

// ServiceStatus is exposed on app.sock without host, client, or transfer identifiers.
type ServiceStatus struct {
	Slot           string  `json:"slot"`
	AuthType       string  `json:"auth_type"`
	Connection     string  `json:"connection"`
	PlanAuthorized bool    `json:"plan_authorized"`
	PauseReason    *string `json:"pause_reason"`
	Action         string  `json:"action"`
}

// AdminStatus is exposed on admin.sock and CLI commands.
type AdminStatus struct {
	Slot           string  `json:"slot,omitempty"`
	App            string  `json:"app"`
	HostID         string  `json:"host_id"`
	ClientID       *string `json:"client_id"`
	Connection     string  `json:"connection"`
	PlanAuthorized bool    `json:"plan_authorized"`
	TransferID     *string `json:"transfer_id"`
	PauseReason    *string `json:"pause_reason"`
	Action         string  `json:"action"`
}

// RevokeResult summarizes a local and remote OAuth revocation operation.
type RevokeResult struct {
	Revoked          bool        `json:"revoked"`
	RemoteRevocation string      `json:"remote_revocation"`
	Action           string      `json:"action"`
	Status           AdminStatus `json:"status"`
}

// ImportPayload represents a validated authorization handoff into Store.
type ImportPayload struct {
	App                string
	HostID             string
	PreviousTransferID *string
	TransferID         string
	Login              *oidc.LoginResult
}

// ServiceLock guards against concurrent serve/offline-revoke execution.
type ServiceLock struct {
	file *os.File
}

// Release unlocks and closes the .service.lock file descriptor.
func (l *ServiceLock) Release() {
	if l == nil || l.file == nil {
		return
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	_ = l.file.Close()
	l.file = nil
}

// Store manages one OAuth slot directory on disk.
type Store struct {
	slot string
	dir  string
	app  string
	oidc *oidc.Client
	now  func() time.Time

	flightMu sync.Mutex
	flight   *refreshFlight
}

type refreshFlight struct {
	done  chan struct{}
	token string
	err   error
}

// New constructs a Store for slot at dir bound to app name.
func New(slot, dir, app string, client *oidc.Client) (*Store, error) {
	if !oidc.IsText(app) {
		return nil, oidc.NewFailure("invalid_app")
	}
	if strings.TrimSpace(dir) == "" {
		return nil, oidc.NewFailure("storage_error")
	}
	if client == nil {
		client = oidc.NewClient(nil)
	}
	nowFn := client.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Store{
		slot: slot,
		dir:  filepath.Clean(dir),
		app:  app,
		oidc: client,
		now:  nowFn,
	}, nil
}

// Slot returns the upstream slot identifier.
func (s *Store) Slot() string { return s.slot }

// App returns the application name bound to this slot.
func (s *Store) App() string { return s.app }

// Dir returns the cleaned directory path for this slot.
func (s *Store) Dir() string { return s.dir }

// AcquireServiceLock acquires .service.lock non-blockingly.
// Callers must always acquire .service.lock before .session.lock.
func (s *Store) AcquireServiceLock() (*ServiceLock, error) {
	if err := s.CheckStorage(); err != nil {
		return nil, err
	}
	dirFD, root, err := s.openPrivateRoot()
	if err != nil {
		return nil, err
	}
	defer syscall.Close(dirFD)
	defer root.Close()

	lockFile, err := root.OpenFile(serviceLockFileName, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, mapOpenErr(err)
	}
	if err := requirePrivateFile(lockFile, 0o600); err != nil {
		_ = lockFile.Close()
		return nil, err
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lockFile.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, oidc.NewFailure("service_running")
		}
		return nil, oidc.NewFailure("storage_error")
	}
	return &ServiceLock{file: lockFile}, nil
}

// CheckStorage validates private storage metadata and session.json without blocking
// on .session.lock (H8), initializing the directory and record if absent.
func (s *Store) CheckStorage() error {
	exists, err := s.readExistingNonBlocking()
	if err != nil {
		return err
	}
	if exists != nil {
		return nil
	}
	return s.withSessionLock(func(dirFD int, root *os.Root) error {
		_, err := s.readOrInitLocked(dirFD, root)
		return err
	})
}

// Status returns the management status for this slot, initializing session.json if absent.
func (s *Store) Status() (AdminStatus, error) {
	var out AdminStatus
	err := s.withSessionLock(func(dirFD int, root *os.Root) error {
		rec, err := s.readOrInitLocked(dirFD, root)
		if err != nil {
			return err
		}
		out = s.buildAdminStatus(rec)
		return nil
	})
	return out, err
}

// ServiceStatus returns the sanitized status exposed on app.sock.
func (s *Store) ServiceStatus() (ServiceStatus, error) {
	st, err := s.Status()
	if err != nil {
		return ServiceStatus{}, err
	}
	return ServiceStatus{
		Slot:           s.slot,
		AuthType:       config.AuthTypeOAuth,
		Connection:     st.Connection,
		PlanAuthorized: st.PlanAuthorized,
		PauseReason:    st.PauseReason,
		Action:         st.Action,
	}, nil
}

// AccessToken returns a valid access token, refreshing proactively via single-flight
// when within RefreshMargin seconds of expiration.
func (s *Store) AccessToken(ctx context.Context) (string, error) {
	var token string
	var needRefresh bool
	err := s.withSessionLock(func(dirFD int, root *os.Root) error {
		rec, err := s.readOrInitLocked(dirFD, root)
		if err != nil {
			return err
		}
		creds, err := authorizedCredentials(rec)
		if err != nil {
			return err
		}
		nowSec := float64(s.now().UnixNano()) / 1e9
		if creds.ExpiresAt > nowSec+RefreshMargin {
			token = *creds.AccessToken
			return nil
		}
		needRefresh = true
		return nil
	})
	if err != nil {
		return "", err
	}
	if !needRefresh {
		return token, nil
	}

	return s.refreshAccessTokenSingleFlight(ctx)
}

func (s *Store) refreshAccessTokenSingleFlight(ctx context.Context) (string, error) {
	s.flightMu.Lock()
	if f := s.flight; f != nil {
		s.flightMu.Unlock()
		select {
		case <-f.done:
			return f.token, f.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	f := &refreshFlight{done: make(chan struct{})}
	s.flight = f
	s.flightMu.Unlock()

	var tok string
	var rerr error
	defer func() {
		f.token = tok
		f.err = rerr
		close(f.done)
		s.flightMu.Lock()
		if s.flight == f {
			s.flight = nil
		}
		s.flightMu.Unlock()
	}()

	rerr = s.withSessionLock(func(dirFD int, root *os.Root) error {
		rec, err := s.readOrInitLocked(dirFD, root)
		if err != nil {
			return err
		}
		creds, err := authorizedCredentials(rec)
		if err != nil {
			return err
		}
		nowSec := float64(s.now().UnixNano()) / 1e9
		if creds.ExpiresAt <= nowSec+RefreshMargin {
			creds, err = s.refreshLocked(ctx, dirFD, root, rec, creds)
			if err != nil {
				return err
			}
		}
		nowAfter := float64(s.now().UnixNano()) / 1e9
		if creds.ExpiresAt <= nowAfter {
			return oidc.NewFailure("access_token_expired")
		}
		tok = *creds.AccessToken
		return nil
	})
	return tok, rerr
}

// AdminRefresh explicitly refreshes tokens unless another caller replaced the
// session.json inode while this call waited for .session.lock.
func (s *Store) AdminRefresh(ctx context.Context) (AdminStatus, error) {
	var out AdminStatus

	// Keep an unlinked-safe fd snapshot of session.json before taking .session.lock
	// so concurrent inode replacements cannot reuse the same inode number.
	snapshotFile, snapshotStat, err := s.openSnapshotFile()
	if err != nil {
		return AdminStatus{}, err
	}
	if snapshotFile != nil {
		defer snapshotFile.Close()
	}

	err = s.withSessionLock(func(dirFD int, root *os.Root) error {
		rec, err := s.readOrInitLocked(dirFD, root)
		if err != nil {
			return err
		}
		creds, err := authorizedCredentials(rec)
		if err != nil {
			return err
		}
		curStat, statErr := statRootFile(root, sessionFileName)
		if statErr != nil {
			return mapOpenErr(statErr)
		}
		if snapshotStat != nil && sameInode(snapshotStat, curStat) {
			if _, err := s.refreshLocked(ctx, dirFD, root, rec, creds); err != nil {
				return err
			}
		}
		out = s.buildAdminStatus(rec)
		return nil
	})
	return out, err
}

// ImportSession verifies identity and persists an authorized pairing result under lock.
func (s *Store) ImportSession(ctx context.Context, p ImportPayload) (AdminStatus, error) {
	if p.Login == nil || !uuid4Re.MatchString(strings.ToLower(p.TransferID)) {
		return AdminStatus{}, oidc.NewFailure("invalid_transfer")
	}
	transferID := strings.ToLower(p.TransferID)
	if !oidc.IsIssuedClient(p.Login.ClientID) || !oidc.IsText(p.Login.Issuer) || !oidc.IsText(p.Login.Subject) {
		return AdminStatus{}, oidc.NewFailure("invalid_transfer")
	}
	if !oidc.IsToken(p.Login.IDToken) || !oidc.IsToken(p.Login.Nonce) {
		return AdminStatus{}, oidc.NewFailure("invalid_transfer")
	}

	creds := buildCredentialsFromLogin(p.Login)
	reg := &Registration{
		ClientID: p.Login.ClientID,
		Issuer:   p.Login.Issuer,
		Subject:  p.Login.Subject,
	}
	if err := validateCredentials(creds); err != nil {
		return AdminStatus{}, oidc.NewFailure("invalid_transfer")
	}

	var out AdminStatus
	err := s.withSessionLock(func(dirFD int, root *os.Root) error {
		rec, err := s.readOrInitLocked(dirFD, root)
		if err != nil {
			return err
		}
		if p.App != s.app {
			return oidc.NewFailure("app_mismatch")
		}
		if p.HostID != rec.HostID {
			return oidc.NewFailure("host_mismatch")
		}
		if rec.Registration != nil && *rec.Registration != *reg {
			return oidc.NewFailure("identity_mismatch")
		}
		for _, seen := range rec.Transfers {
			if seen == transferID {
				out = s.buildAdminStatus(rec)
				return nil
			}
		}
		var lastTransfer *string
		if len(rec.Transfers) > 0 {
			last := rec.Transfers[len(rec.Transfers)-1]
			lastTransfer = &last
		}
		if !sameOptionalString(p.PreviousTransferID, lastTransfer) {
			return oidc.NewFailure("transfer_conflict")
		}

		iss, sub, err := s.oidc.VerifyIdentity(ctx, creds.IDToken, reg.ClientID, creds.Nonce)
		if err != nil {
			return err
		}
		if iss != reg.Issuer || sub != reg.Subject {
			return oidc.NewFailure("identity_mismatch")
		}

		rec.Registration = reg
		rec.Credentials = creds
		rec.PauseReason = nil
		rec.UsageLimitReason = nil
		rec.Transfers = append(rec.Transfers, transferID)
		if err := s.writeRecordLocked(dirFD, root, rec); err != nil {
			return err
		}
		out = s.buildAdminStatus(rec)
		return nil
	})
	return out, err
}

// RecordUsageLimit persists usage_limit_reason while preserving active credentials.
func (s *Store) RecordUsageLimit(reason string) error {
	if reason != UsageLimitReason {
		return oidc.NewFailure("invalid_arguments")
	}
	return s.withSessionLock(func(dirFD int, root *os.Root) error {
		rec, err := s.readOrInitLocked(dirFD, root)
		if err != nil {
			return err
		}
		if rec.Registration != nil && rec.Credentials != nil && rec.PauseReason == nil &&
			(rec.UsageLimitReason == nil || *rec.UsageLimitReason != reason) {
			r := reason
			rec.UsageLimitReason = &r
			return s.writeRecordLocked(dirFD, root, rec)
		}
		return nil
	})
}

// RecordIneligible persists H5 user_not_eligible pause and blocks inference/refresh.
func (s *Store) RecordIneligible(reason string) error {
	if reason != IneligibleReason {
		return oidc.NewFailure("invalid_arguments")
	}
	return s.withSessionLock(func(dirFD int, root *os.Root) error {
		rec, err := s.readOrInitLocked(dirFD, root)
		if err != nil {
			return err
		}
		if rec.Registration != nil && rec.Credentials != nil && rec.PauseReason == nil {
			r := reason
			rec.PauseReason = &r
			rec.UsageLimitReason = nil
			return s.writeRecordLocked(dirFD, root, rec)
		}
		return nil
	})
}

// ClearUsageLimit clears usage_limit_reason after a successful inference request.
func (s *Store) ClearUsageLimit() error {
	return s.withSessionLock(func(dirFD int, root *os.Root) error {
		rec, err := s.readOrInitLocked(dirFD, root)
		if err != nil {
			return err
		}
		if rec.UsageLimitReason != nil {
			rec.UsageLimitReason = nil
			return s.writeRecordLocked(dirFD, root, rec)
		}
		return nil
	})
}

// Revoke performs remote OIDC revocation (when possible), clears local credentials,
// advances the transfers UUID chain (H1), and sets pause_reason = "signed_out".
func (s *Store) Revoke(ctx context.Context, requireServiceStopped bool) (RevokeResult, error) {
	if requireServiceStopped {
		svcLock, err := s.AcquireServiceLock()
		if err != nil {
			return RevokeResult{}, err
		}
		defer svcLock.Release()
	}

	var result RevokeResult
	err := s.withSessionLock(func(dirFD int, root *os.Root) error {
		rec, err := s.readOrInitLocked(dirFD, root)
		if err != nil {
			return err
		}
		if rec.Registration == nil {
			result = RevokeResult{
				Revoked:          false,
				RemoteRevocation: "not_needed",
				Action:           "none",
				Status:           s.buildAdminStatus(rec),
			}
			return nil
		}

		wasUncertain := rec.PauseReason != nil && *rec.PauseReason == RefreshUncertain
		remoteRevocation := "not_needed"
		if rec.Credentials != nil && rec.Credentials.RefreshToken != nil {
			confirmed := s.oidc.RevokeRefreshToken(ctx, rec.Registration.ClientID, *rec.Credentials.RefreshToken)
			if confirmed && !wasUncertain {
				remoteRevocation = "confirmed"
			} else {
				remoteRevocation = "unconfirmed"
			}
		}

		if rec.Credentials != nil || rec.PauseReason == nil || *rec.PauseReason != SignedOutReason || rec.UsageLimitReason != nil {
			nextTransfer, err := newUUIDv4()
			if err != nil {
				return oidc.NewFailure("storage_error")
			}
			signedOut := SignedOutReason
			rec.Credentials = nil
			rec.UsageLimitReason = nil
			rec.PauseReason = &signedOut
			rec.Transfers = append(rec.Transfers, nextTransfer)
			if err := s.writeRecordLocked(dirFD, root, rec); err != nil {
				return err
			}
		}

		action := "none"
		if remoteRevocation == "unconfirmed" {
			action = "check_chatgpt_settings"
		}
		result = RevokeResult{
			Revoked:          true,
			RemoteRevocation: remoteRevocation,
			Action:           action,
			Status:           s.buildAdminStatus(rec),
		}
		return nil
	})
	return result, err
}

func (s *Store) refreshLocked(ctx context.Context, dirFD int, root *os.Root, rec *Record, creds *Credentials) (*Credentials, error) {
	// Persist refresh_uncertain before sending the single-use refresh token so a crash
	// or network ambiguity never replays an already-rotated refresh token.
	uncertain := RefreshUncertain
	rec.PauseReason = &uncertain
	if err := s.writeRecordLocked(dirFD, root, rec); err != nil {
		return nil, err
	}

	res, err := s.oidc.RefreshToken(ctx, rec.Registration.ClientID, *creds.RefreshToken, creds.Scopes)
	if err != nil {
		code, ok := oidc.FailureCode(err)
		if ok && (oidc.IsTerminalRefreshError(code) || code == InvalidClient) {
			reason := code
			rec.PauseReason = &reason
			if oidc.IsTerminalRefreshError(code) {
				rec.Credentials = nil
				rec.UsageLimitReason = nil
			}
			if werr := s.writeRecordLocked(dirFD, root, rec); werr != nil {
				return nil, werr
			}
			return nil, err
		}
		return nil, oidc.NewFailure(RefreshUncertain)
	}

	acc := res.AccessToken
	ref := res.RefreshToken
	creds.AccessToken = &acc
	creds.RefreshToken = &ref
	creds.ExpiresAt = res.ExpiresAt
	creds.Scopes = res.Scopes
	rec.PauseReason = nil

	if err := s.writeRecordLocked(dirFD, root, rec); err != nil {
		return nil, err
	}
	return authorizedCredentials(rec)
}

func authorizedCredentials(rec *Record) (*Credentials, error) {
	if rec.PauseReason != nil {
		return nil, oidc.NewFailure(*rec.PauseReason)
	}
	if rec.Credentials == nil {
		return nil, oidc.NewFailure("not_connected")
	}
	if !hasScope(rec.Credentials.Scopes, oidc.PlanScope) {
		return nil, oidc.NewFailure("plan_not_authorized")
	}
	return rec.Credentials, nil
}

func (s *Store) buildAdminStatus(rec *Record) AdminStatus {
	var clientID *string
	if rec.Registration != nil {
		cid := rec.Registration.ClientID
		clientID = &cid
	}
	var transferID *string
	if len(rec.Transfers) > 0 {
		tid := rec.Transfers[len(rec.Transfers)-1]
		transferID = &tid
	}

	authorized := rec.Credentials != nil &&
		hasScope(rec.Credentials.Scopes, oidc.PlanScope) &&
		(rec.PauseReason == nil || *rec.PauseReason != IneligibleReason)

	var pause *string
	if rec.PauseReason != nil {
		p := *rec.PauseReason
		pause = &p
	}

	action := "none"
	var connection string
	switch {
	case rec.Registration == nil:
		connection = "disconnected"
	case pause != nil && *pause == IneligibleReason:
		connection = "connected"
		action = "check_account"
	case pause != nil:
		connection = "reauth_required"
		if *pause == InvalidClient {
			action = "check_client"
		} else {
			action = "reauthorize"
		}
	default:
		connection = "connected"
		if !authorized {
			p := "plan_not_authorized"
			pause = &p
			action = "authorize_plan"
		} else if rec.UsageLimitReason != nil && *rec.UsageLimitReason == UsageLimitReason {
			p := UsageLimitReason
			pause = &p
			action = "manage_usage"
		}
	}

	return AdminStatus{
		Slot:           s.slot,
		App:            s.app,
		HostID:         rec.HostID,
		ClientID:       clientID,
		Connection:     connection,
		PlanAuthorized: authorized,
		TransferID:     transferID,
		PauseReason:    pause,
		Action:         action,
	}
}

func (s *Store) openPrivateRoot() (int, *os.Root, error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return -1, nil, mapOpenErr(err)
	}
	dirFD, err := syscall.Open(s.dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return -1, nil, mapOpenErr(err)
	}
	if err := requirePrivateFD(dirFD, syscall.S_IFDIR, 0o700); err != nil {
		_ = syscall.Close(dirFD)
		return -1, nil, err
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		_ = syscall.Close(dirFD)
		return -1, nil, mapOpenErr(err)
	}
	return dirFD, root, nil
}

func (s *Store) withSessionLock(fn func(dirFD int, root *os.Root) error) error {
	dirFD, root, err := s.openPrivateRoot()
	if err != nil {
		return err
	}
	defer syscall.Close(dirFD)
	defer root.Close()

	lockFile, err := root.OpenFile(sessionLockFileName, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return mapOpenErr(err)
	}
	defer lockFile.Close()

	if err := requirePrivateFile(lockFile, 0o600); err != nil {
		return err
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return oidc.NewFailure("storage_error")
	}
	defer func() { _ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN) }()

	_ = root.Remove(tempSessionFileName)
	return fn(dirFD, root)
}

func (s *Store) readExistingNonBlocking() (*Record, error) {
	dirFD, err := syscall.Open(s.dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) {
			return nil, nil
		}
		return nil, mapOpenErr(err)
	}
	defer syscall.Close(dirFD)
	if err := requirePrivateFD(dirFD, syscall.S_IFDIR, 0o700); err != nil {
		return nil, err
	}

	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return nil, mapOpenErr(err)
	}
	defer root.Close()

	if lockInfo, err := root.Lstat(sessionLockFileName); err == nil {
		if err := requirePrivateFileInfo(lockInfo, 0o600); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, mapOpenErr(err)
	}

	f, err := root.OpenFile(sessionFileName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, mapOpenErr(err)
	}
	defer f.Close()
	return s.parseRecordFile(f)
}

func (s *Store) readOrInitLocked(dirFD int, root *os.Root) (*Record, error) {
	f, err := root.OpenFile(sessionFileName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err == nil {
		defer f.Close()
		return s.parseRecordFile(f)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, mapOpenErr(err)
	}

	hostUUID, err := newUUIDv4()
	if err != nil {
		return nil, oidc.NewFailure("storage_error")
	}
	rec := &Record{
		App:       s.app,
		HostID:    "urn:uuid:" + hostUUID,
		Transfers: []string{},
	}
	if err := s.writeRecordLocked(dirFD, root, rec); err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *Store) writeRecordLocked(dirFD int, root *os.Root, rec *Record) error {
	if rec.Transfers == nil {
		rec.Transfers = []string{}
	}
	encoded, err := json.Marshal(rec)
	if err != nil {
		return oidc.NewFailure("storage_error")
	}

	tmp, err := root.OpenFile(tempSessionFileName, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return mapOpenErr(err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = tmp.Close()
			_ = root.Remove(tempSessionFileName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		return oidc.NewFailure("storage_error")
	}
	if _, err := tmp.Write(encoded); err != nil {
		return oidc.NewFailure("storage_error")
	}
	if err := tmp.Sync(); err != nil {
		return oidc.NewFailure("storage_error")
	}
	if err := tmp.Close(); err != nil {
		return oidc.NewFailure("storage_error")
	}
	cleanup = false

	if err := syscall.Renameat(dirFD, tempSessionFileName, dirFD, sessionFileName); err != nil {
		_ = root.Remove(tempSessionFileName)
		return oidc.NewFailure("storage_error")
	}
	if err := syscall.Fsync(dirFD); err != nil {
		return oidc.NewFailure("storage_error")
	}
	return nil
}

func (s *Store) parseRecordFile(f *os.File) (*Record, error) {
	if err := requirePrivateFile(f, 0o600); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4<<20))
	if err != nil {
		return nil, oidc.NewFailure("storage_error")
	}
	return s.parseRecordBytes(raw)
}

func (s *Store) parseRecordBytes(raw []byte) (*Record, error) {
	if err := config.ValidateJSONNoDuplicateKeys(raw); err != nil {
		return nil, oidc.NewFailure("invalid_storage")
	}

	// Verify required top-level keys match the canonical session.json schema.
	var keyMap map[string]json.RawMessage
	decKeys := json.NewDecoder(bytes.NewReader(raw))
	if err := decKeys.Decode(&keyMap); err != nil || keyMap == nil {
		return nil, oidc.NewFailure("invalid_storage")
	}
	for _, reqKey := range []string{"app", "host_id", "registration", "credentials", "transfers", "pause_reason"} {
		if _, ok := keyMap[reqKey]; !ok {
			return nil, oidc.NewFailure("invalid_storage")
		}
	}

	var rec Record
	if err := config.DecodeStrictJSONObject(raw, &rec); err != nil {
		return nil, oidc.NewFailure("invalid_storage")
	}
	if rec.App != s.app {
		return nil, oidc.NewFailure("app_mismatch")
	}
	if !strings.HasPrefix(rec.HostID, "urn:uuid:") || !uuid4Re.MatchString(strings.TrimPrefix(rec.HostID, "urn:uuid:")) {
		return nil, oidc.NewFailure("invalid_storage")
	}
	if rec.Transfers == nil {
		return nil, oidc.NewFailure("invalid_storage")
	}
	for _, tr := range rec.Transfers {
		if !uuid4Re.MatchString(tr) {
			return nil, oidc.NewFailure("invalid_storage")
		}
	}
	if rec.PauseReason != nil {
		if _, ok := allPauseReasons[*rec.PauseReason]; !ok {
			return nil, oidc.NewFailure("invalid_storage")
		}
	}
	if rec.UsageLimitReason != nil && *rec.UsageLimitReason != UsageLimitReason {
		return nil, oidc.NewFailure("invalid_storage")
	}

	if rec.Registration == nil {
		if len(rec.Transfers) > 0 || rec.Credentials != nil || rec.PauseReason != nil || rec.UsageLimitReason != nil {
			return nil, oidc.NewFailure("invalid_storage")
		}
		return &rec, nil
	}

	if !oidc.IsText(rec.Registration.ClientID) || !oidc.IsText(rec.Registration.Issuer) || !oidc.IsText(rec.Registration.Subject) ||
		rec.Registration.ClientID == oidc.DynamicClientID {
		return nil, oidc.NewFailure("invalid_storage")
	}
	if len(rec.Transfers) == 0 {
		return nil, oidc.NewFailure("invalid_storage")
	}
	if rec.Credentials != nil {
		if err := validateCredentials(rec.Credentials); err != nil {
			return nil, oidc.NewFailure("invalid_storage")
		}
	} else {
		if rec.PauseReason == nil {
			return nil, oidc.NewFailure("invalid_storage")
		}
		if _, ok := clearedPauseReasons[*rec.PauseReason]; !ok || rec.UsageLimitReason != nil {
			return nil, oidc.NewFailure("invalid_storage")
		}
	}

	return &rec, nil
}

func validateCredentials(c *Credentials) error {
	if c == nil || !oidc.IsToken(c.IDToken) || !oidc.IsToken(c.Nonce) || c.Scopes == nil {
		return errors.New("invalid credentials")
	}
	for _, sc := range c.Scopes {
		if !oidc.IsToken(sc) {
			return errors.New("invalid scope token")
		}
	}
	authorized := hasScope(c.Scopes, oidc.PlanScope)
	if (c.RefreshToken != nil || authorized) && (c.RefreshToken == nil || !oidc.IsToken(*c.RefreshToken)) {
		return errors.New("invalid refresh token")
	}
	if c.AccessToken != nil || authorized {
		if c.AccessToken == nil || !oidc.IsToken(*c.AccessToken) || math.IsNaN(c.ExpiresAt) || math.IsInf(c.ExpiresAt, 0) || c.ExpiresAt <= 0 {
			return errors.New("invalid access token")
		}
	} else if c.ExpiresAt != 0 {
		return errors.New("unexpected expires_at without access token")
	}
	return nil
}

func buildCredentialsFromLogin(l *oidc.LoginResult) *Credentials {
	var accPtr, refPtr *string
	if l.AccessToken != "" {
		a := l.AccessToken
		accPtr = &a
	}
	if l.RefreshToken != "" {
		r := l.RefreshToken
		refPtr = &r
	}
	scopes := make([]string, len(l.Scopes))
	copy(scopes, l.Scopes)
	return &Credentials{
		IDToken:      l.IDToken,
		Nonce:        l.Nonce,
		AccessToken:  accPtr,
		RefreshToken: refPtr,
		ExpiresAt:    l.ExpiresAt,
		Scopes:       scopes,
	}
}

func (s *Store) openSnapshotFile() (*os.File, *syscall.Stat_t, error) {
	dirFD, root, err := s.openPrivateRoot()
	if err != nil {
		return nil, nil, err
	}
	defer syscall.Close(dirFD)
	defer root.Close()

	f, err := root.OpenFile(sessionFileName, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, mapOpenErr(err)
	}
	st, err := statFile(f)
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, st, nil
}

func statRootFile(root *os.Root, name string) (*syscall.Stat_t, error) {
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, oidc.NewFailure("storage_error")
	}
	return st, nil
}

func sameInode(a, b *syscall.Stat_t) bool {
	return a != nil && b != nil && a.Dev == b.Dev && a.Ino == b.Ino
}

func requirePrivateFD(fd int, kind uint32, mode uint32) error {
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		return oidc.NewFailure("storage_error")
	}
	if st.Uid != uint32(os.Geteuid()) || (st.Mode&syscall.S_IFMT) != kind || (st.Mode&0o777) != mode {
		return oidc.NewFailure("insecure_storage")
	}
	return nil
}

func requirePrivateFile(f *os.File, mode os.FileMode) error {
	info, err := f.Stat()
	if err != nil {
		return oidc.NewFailure("storage_error")
	}
	return requirePrivateFileInfo(info, mode)
}

func requirePrivateFileInfo(info os.FileInfo, mode os.FileMode) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return oidc.NewFailure("storage_error")
	}
	if st.Uid != uint32(os.Geteuid()) || !info.Mode().IsRegular() || info.Mode().Perm() != mode {
		return oidc.NewFailure("insecure_storage")
	}
	return nil
}

func statFile(f *os.File) (*syscall.Stat_t, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, oidc.NewFailure("storage_error")
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, oidc.NewFailure("storage_error")
	}
	return st, nil
}

func mapOpenErr(err error) error {
	var fail *oidc.Failure
	if errors.As(err, &fail) {
		return err
	}
	if errors.Is(err, syscall.ELOOP) {
		return oidc.NewFailure("insecure_storage")
	}
	return oidc.NewFailure("storage_error")
}

func hasScope(scopes []string, target string) bool {
	for _, s := range scopes {
		if s == target {
			return true
		}
	}
	return false
}

func sameOptionalString(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
