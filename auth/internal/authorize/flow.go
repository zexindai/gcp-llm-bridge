package authorize

import (
	"context"
	"crypto/rand"
	"fmt"
	"math/big"
	"sync"
	"time"

	"llm-bridge/auth/internal/oidc"
	"llm-bridge/auth/internal/store"
)

const AttemptTimeout = 600 * time.Second

var fieldLimits = map[string]int{
	"redirect_uri": 128,
	"iss":          128,
	"state":        128,
	"code":         4096,
	"client_id":    256,
	"error":        128,
}

type attempt struct {
	admin       string
	target      store.AdminStatus
	redirectURI string
	state       string
	nonce       string
	verifier    string
	deadline    time.Time
}

// Flow coordinates one pending authorization attempt bound to an operator-paired browser session.
type Flow struct {
	store       *store.Store
	oidc        *oidc.Client
	reauthorize bool
	now         func() time.Time

	mu         sync.Mutex
	pending    *attempt
	exchanging bool
}

// NewFlow builds a Flow for st.
func NewFlow(st *store.Store, client *oidc.Client, reauthorize bool) *Flow {
	if client == nil {
		client = oidc.NewClient(nil)
	}
	nowFn := client.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Flow{
		store:       st,
		oidc:        client,
		reauthorize: reauthorize,
		now:         nowFn,
	}
}

// Begin prepares a new PKCE authorization URL bound to adminSecret.
func (f *Flow) Begin(adminSecret string) (string, error) {
	if !oidc.IsToken(adminSecret) {
		return "", oidc.NewFailure("invalid_admin_session")
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.exchanging || (f.pending != nil && f.now().Before(f.pending.deadline)) {
		return "", oidc.NewFailure("attempt_in_progress")
	}
	f.pending = nil

	target, err := f.store.Status()
	if err != nil {
		return "", err
	}
	existingClientID := ""
	if f.reauthorize {
		if target.ClientID == nil {
			return "", oidc.NewFailure("not_registered")
		}
		existingClientID = *target.ClientID
	} else {
		if target.ClientID != nil {
			return "", oidc.NewFailure("already_registered")
		}
	}

	portOffset, err := rand.Int(rand.Reader, big.NewInt(16384))
	if err != nil {
		return "", oidc.NewFailure("authorization_failed")
	}
	port := 49152 + int(portOffset.Int64())

	state, err := oidc.RandomURLToken(32)
	if err != nil {
		return "", oidc.NewFailure("authorization_failed")
	}
	nonce, err := oidc.RandomURLToken(32)
	if err != nil {
		return "", oidc.NewFailure("authorization_failed")
	}
	verifier, err := oidc.RandomURLToken(64)
	if err != nil {
		return "", oidc.NewFailure("authorization_failed")
	}

	att := &attempt{
		admin:       adminSecret,
		target:      target,
		redirectURI: fmt.Sprintf("http://127.0.0.1:%d/auth/callback", port),
		state:       state,
		nonce:       nonce,
		verifier:    verifier,
		deadline:    f.now().Add(AttemptTimeout),
	}

	authURL, err := oidc.BuildAuthorizeURL(f.oidc.Endpoints, oidc.AuthorizeParams{
		App:              target.App,
		HostID:           target.HostID,
		RedirectURI:      att.redirectURI,
		State:            att.state,
		Nonce:            att.nonce,
		CodeChallenge:    oidc.PKCEChallengeS256(att.verifier),
		ExistingClientID: existingClientID,
	})
	if err != nil {
		return "", err
	}

	f.pending = att
	return authURL, nil
}

// Finish validates the submitted callback fields, exchanges the code, and imports the session.
func (f *Flow) Finish(ctx context.Context, adminSecret string, fields map[string]string) (bool, error) {
	f.mu.Lock()
	att := f.pending
	if att == nil {
		f.mu.Unlock()
		return false, oidc.NewFailure("no_pending_attempt")
	}
	if !oidc.SameSecret(adminSecret, att.admin) {
		f.mu.Unlock()
		return false, oidc.NewFailure("invalid_admin_session")
	}
	if !f.now().Before(att.deadline) {
		f.pending = nil
		f.mu.Unlock()
		return false, oidc.NewFailure("callback_timeout")
	}

	code, clientID, err := validateCallbackFields(fields, att, f.oidc.Endpoints.Issuer)
	if err != nil {
		if codeStr, ok := oidc.FailureCode(err); ok && (codeStr == "access_denied" || codeStr == "authorization_failed") {
			f.pending = nil
		}
		f.mu.Unlock()
		return false, err
	}

	f.pending = nil
	f.exchanging = true
	f.mu.Unlock()

	defer func() {
		f.mu.Lock()
		f.exchanging = false
		f.mu.Unlock()
	}()

	curStatus, err := f.store.Status()
	if err != nil {
		return false, err
	}
	if !equalAdminStatus(curStatus, att.target) {
		return false, oidc.NewFailure("server_state_changed")
	}

	loginRes, err := f.oidc.ExchangeCode(ctx, clientID, code, att.verifier, att.redirectURI, att.nonce)
	if err != nil {
		return false, err
	}
	transferID, err := newRandomUUIDv4()
	if err != nil {
		return false, oidc.NewFailure("authorization_failed")
	}
	imported, err := f.store.ImportSession(ctx, store.ImportPayload{
		App:                att.target.App,
		HostID:             att.target.HostID,
		PreviousTransferID: att.target.TransferID,
		TransferID:         transferID,
		Login:              loginRes,
	})
	if err != nil {
		return false, err
	}
	return imported.PlanAuthorized, nil
}

func validateCallbackFields(fields map[string]string, att *attempt, expectedIssuer string) (string, string, error) {
	if fields == nil || !allowedCallbackFieldSet(fields) {
		return "", "", oidc.NewFailure("invalid_callback")
	}
	for k, v := range fields {
		limit, ok := fieldLimits[k]
		if !ok || len(v) > limit || !oidc.IsToken(v) {
			return "", "", oidc.NewFailure("invalid_callback")
		}
	}
	if fields["redirect_uri"] != att.redirectURI {
		return "", "", oidc.NewFailure("invalid_callback_target")
	}
	if iss, hasIss := fields["iss"]; hasIss && iss != expectedIssuer {
		return "", "", oidc.NewFailure("invalid_callback_issuer")
	}
	if !oidc.SameSecret(fields["state"], att.state) {
		return "", "", oidc.NewFailure("invalid_callback_state")
	}
	if errVal, hasErr := fields["error"]; hasErr {
		if errVal == "access_denied" {
			return "", "", oidc.NewFailure("access_denied")
		}
		return "", "", oidc.NewFailure("authorization_failed")
	}

	code := fields["code"]
	if !oidc.IsToken(code) {
		return "", "", oidc.NewFailure("invalid_callback")
	}
	returnedClient, hasClient := fields["client_id"]
	if att.target.ClientID != nil {
		if !hasClient {
			return code, *att.target.ClientID, nil
		}
		if !oidc.IsIssuedClient(returnedClient) || returnedClient != *att.target.ClientID {
			return "", "", oidc.NewFailure("invalid_callback_client")
		}
		return code, returnedClient, nil
	}
	if !hasClient || !oidc.IsIssuedClient(returnedClient) {
		return "", "", oidc.NewFailure("invalid_callback_client")
	}
	return code, returnedClient, nil
}

func allowedCallbackFieldSet(fields map[string]string) bool {
	if _, hasErr := fields["error"]; hasErr {
		if len(fields) == 3 {
			_, ok1 := fields["redirect_uri"]
			_, ok2 := fields["state"]
			return ok1 && ok2
		}
		if len(fields) == 4 {
			_, ok1 := fields["redirect_uri"]
			_, ok2 := fields["state"]
			_, ok3 := fields["iss"]
			return ok1 && ok2 && ok3
		}
		return false
	}
	if len(fields) == 4 {
		_, ok1 := fields["redirect_uri"]
		_, ok2 := fields["iss"]
		_, ok3 := fields["state"]
		_, ok4 := fields["code"]
		return ok1 && ok2 && ok3 && ok4
	}
	if len(fields) == 5 {
		_, ok1 := fields["redirect_uri"]
		_, ok2 := fields["iss"]
		_, ok3 := fields["state"]
		_, ok4 := fields["code"]
		_, ok5 := fields["client_id"]
		return ok1 && ok2 && ok3 && ok4 && ok5
	}
	return false
}

func equalAdminStatus(a, b store.AdminStatus) bool {
	return a.App == b.App &&
		a.HostID == b.HostID &&
		a.Connection == b.Connection &&
		a.PlanAuthorized == b.PlanAuthorized &&
		a.Action == b.Action &&
		sameStrPtr(a.ClientID, b.ClientID) &&
		sameStrPtr(a.TransferID, b.TransferID) &&
		sameStrPtr(a.PauseReason, b.PauseReason)
}

func sameStrPtr(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func newRandomUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
