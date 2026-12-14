package authorize

import (
	"context"
	"crypto/tls"
	_ "embed"
	"encoding/base64"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"llm-bridge/auth/internal/config"
	"llm-bridge/auth/internal/oidc"
)

//go:embed index.html
var rawPortalHTML string

const (
	portalCookieName       = "__Host-portal"
	pendingPairDuration    = 120 * time.Second
	approvedSessionSeconds = 20 * 60
	portalBodyLimit        = 8192
	portalWorkers          = 8
)

var (
	hex64Re      = regexp.MustCompile(`^[a-f0-9]{64}$`)
	hex16Re      = regexp.MustCompile(`^[0-9a-f]{16}$`)
	cookieSecret = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	posLenRe     = regexp.MustCompile(`^[1-9][0-9]{0,3}$`)
	scriptTagRe  = regexp.MustCompile(`(?is)<script\b[^>]*>(.*?)</script>`)
	styleTagRe   = regexp.MustCompile(`(?is)<style\b[^>]*>(.*?)</style>`)
	scriptOpenRe = regexp.MustCompile(`(?i)<script\b`)
	styleOpenRe  = regexp.MustCompile(`(?i)<style\b`)

	lanCIDRs = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
	}

	flowErrors = map[string]struct{}{
		"access_denied":           {},
		"already_registered":      {},
		"attempt_in_progress":     {},
		"authorization_failed":    {},
		"callback_timeout":        {},
		"identity_mismatch":       {},
		"invalid_callback":        {},
		"invalid_callback_client": {},
		"invalid_callback_issuer": {},
		"invalid_callback_state":  {},
		"invalid_callback_target": {},
		"invalid_grant":           {},
		"invalid_id_token":        {},
		"invalid_token_response":  {},
		"jwks_unavailable":        {},
		"no_pending_attempt":      {},
		"not_registered":          {},
		"server_state_changed":    {},
		"token_exchange_failed":   {},
	}
)

type pairRecord struct {
	label    string
	secret   string
	pageKey  string
	created  time.Time
	approved bool
}

// Portal hosts the short-lived HTTPS pairing UI over LAN or loopback.
type Portal struct {
	page      []byte
	policy    string
	authority string
	origin    string
	network   netip.Prefix
	flow      *Flow
	now       func() time.Time

	ln     net.Listener
	server *http.Server

	completedOnce sync.Once
	completedCh   chan struct{}

	mu         sync.Mutex
	pair       *pairRecord
	pairedOnce bool
	busy       bool
	result     *bool
}

func buildStaticPage() ([]byte, string, error) {
	scriptHash, err := inlineBlockHash(rawPortalHTML, scriptTagRe, scriptOpenRe, "script")
	if err != nil {
		return nil, "", err
	}
	styleHash, err := inlineBlockHash(rawPortalHTML, styleTagRe, styleOpenRe, "style")
	if err != nil {
		return nil, "", err
	}
	policy := fmt.Sprintf(
		"default-src 'none'; script-src %s; style-src %s; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'",
		scriptHash,
		styleHash,
	)
	return []byte(rawPortalHTML), policy, nil
}

func inlineBlockHash(html string, blockRe, openRe *regexp.Regexp, tag string) (string, error) {
	blocks := blockRe.FindAllStringSubmatch(html, -1)
	opens := openRe.FindAllStringIndex(html, -1)
	if len(blocks) != 1 || len(opens) != 1 {
		return "", fmt.Errorf("expected a single inline <%s> tag", tag)
	}
	sum := sha256.Sum256([]byte(blocks[0][1]))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'", nil
}

// NewPortal binds a TLS HTTPS listener on addr:port (RFC1918 LAN or loopback IPv4).
func NewPortal(ipStr string, port int, tlsCfg *tls.Config, flow *Flow) (*Portal, error) {
	addr, err := netip.ParseAddr(ipStr)
	if err != nil || !addr.Is4() {
		return nil, errors.New("invalid_address")
	}
	if !addr.IsLoopback() && !isPrivateLAN(addr) {
		return nil, errors.New("invalid_address")
	}
	if port < 0 || port > 65535 {
		return nil, errors.New("invalid_port")
	}
	page, policy, err := buildStaticPage()
	if err != nil {
		return nil, err
	}

	rawLn, err := net.Listen("tcp4", fmt.Sprintf("%s:%d", addr.String(), port))
	if err != nil {
		return nil, errors.New("listen_failed")
	}
	actualPort := rawLn.Addr().(*net.TCPAddr).Port
	authority := fmt.Sprintf("%s:%d", addr.String(), actualPort)
	prefix := netip.PrefixFrom(addr, 24).Masked()

	nowFn := time.Now
	if flow != nil && flow.now != nil {
		nowFn = flow.now
	}

	p := &Portal{
		page:        page,
		policy:      policy,
		authority:   authority,
		origin:      "https://" + authority,
		network:     prefix,
		flow:        flow,
		now:         nowFn,
		completedCh: make(chan struct{}),
	}

	filteredLn := &lanFilterListener{
		Listener: rawLn,
		network:  prefix,
		sem:      make(chan struct{}, portalWorkers),
	}
	p.ln = tls.NewListener(filteredLn, tlsCfg)
	p.server = &http.Server{
		Handler:           http.HandlerFunc(p.serveHTTP),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       5 * time.Second,
		MaxHeaderBytes:    16 * 1024,
	}
	return p, nil
}

// URL returns the https://<ip>:<port> URL of the bound portal.
func (p *Portal) URL() string {
	return p.origin
}

// Completed returns a channel closed once authorization finishes.
func (p *Portal) Completed() <-chan struct{} {
	return p.completedCh
}

// Result returns the saved plan_authorized boolean once /finish completes, or nil otherwise.
func (p *Portal) Result() *bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.result == nil {
		return nil
	}
	v := *p.result
	return &v
}

// Serve runs the HTTPS portal until Shutdown/Close.
func (p *Portal) Serve() error {
	err := p.server.Serve(p.ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown gracefully stops the portal server and clears ephemeral pair state.
func (p *Portal) Shutdown(ctx context.Context) error {
	err := p.server.Shutdown(ctx)
	p.mu.Lock()
	p.pair = nil
	p.mu.Unlock()
	return err
}

// PendingLabel returns the active unapproved 16-hex pairing label, or empty if none.
func (p *Portal) PendingLabel() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	pair := p.activePairLocked()
	if pair != nil && !pair.approved {
		return pair.label
	}
	return ""
}

// Approve validates and approves the pending pairing label.
func (p *Portal) Approve(label string) bool {
	if !hex16Re.MatchString(label) {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	pair := p.activePairLocked()
	if pair == nil || pair.approved || !oidc.SameSecret(label, pair.label) {
		return false
	}
	pair.approved = true
	p.pairedOnce = true
	return true
}

func (p *Portal) activePairLocked() *pairRecord {
	if p.pair == nil {
		return nil
	}
	lifetime := pendingPairDuration
	if p.pair.approved {
		lifetime = time.Duration(approvedSessionSeconds) * time.Second
	}
	if !p.now().Before(p.pair.created.Add(lifetime)) {
		p.pair = nil
	}
	return p.pair
}

func (p *Portal) requestPair(pageKey string) *pairRecord {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pairedOnce || p.activePairLocked() != nil {
		return nil
	}
	label, err := oidc.RandomHex(8)
	if err != nil {
		return nil
	}
	secret, err := oidc.RandomURLToken(32)
	if err != nil {
		return nil
	}
	rec := &pairRecord{
		label:   label,
		secret:  secret,
		pageKey: pageKey,
		created: p.now(),
	}
	p.pair = rec
	return rec
}

func (p *Portal) flowRequest(ctx context.Context, cookieVal, pageKey, path string, fields map[string]string) (any, error) {
	p.mu.Lock()
	pair := p.activePairLocked()
	if pair == nil || !pair.approved ||
		cookieVal == "" || !oidc.SameSecret(cookieVal, pair.secret) ||
		!oidc.SameSecret(pageKey, pair.pageKey) {
		p.mu.Unlock()
		return nil, oidc.NewFailure("not_paired")
	}
	if p.busy {
		p.mu.Unlock()
		return nil, oidc.NewFailure("attempt_in_progress")
	}
	p.busy = true
	secret := pair.secret
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		p.busy = false
		p.mu.Unlock()
	}()

	if path == "/begin" {
		return p.flow.Begin(secret)
	}
	res, err := p.flow.Finish(ctx, secret, fields)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	v := res
	p.result = &v
	p.pair = nil
	p.mu.Unlock()
	return res, nil
}

func (p *Portal) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != p.authority {
		p.writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	if len(r.TransferEncoding) > 0 || len(r.Header.Values("Transfer-Encoding")) > 0 {
		p.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		p.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
		return
	}
	rawTarget := r.RequestURI
	if rawTarget == "" {
		rawTarget = r.URL.EscapedPath()
	}
	if rawTarget != r.URL.Path || r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.Fragment != "" ||
		strings.ContainsAny(rawTarget, "?#%") {
		p.writeError(w, http.StatusNotFound, "not_found")
		return
	}
	if p.Result() != nil {
		p.writeError(w, http.StatusGone, "unavailable")
		return
	}

	if r.Method == http.MethodGet {
		origins := r.Header.Values("Origin")
		if len(origins) > 0 && (len(origins) != 1 || origins[0] != p.origin) {
			p.writeError(w, http.StatusForbidden, "forbidden")
			return
		}
		if rawTarget != "/" {
			p.writeError(w, http.StatusNotFound, "not_found")
			return
		}
		clVals := r.Header.Values("Content-Length")
		if len(clVals) > 1 || (len(clVals) == 1 && clVals[0] != "0") {
			p.writeError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		p.writeReply(w, http.StatusOK, "text/html; charset=utf-8", p.page, "", 0, false)
		return
	}

	// POST requests: strict Origin, X-Portal, X-Page-Key, JSON body, and CSRF cookie checks.
	origins := r.Header.Values("Origin")
	portals := r.Header.Values("X-Portal")
	if len(origins) != 1 || origins[0] != p.origin || len(portals) != 1 || portals[0] != "1" {
		p.writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	pageKeys := r.Header.Values("X-Page-Key")
	if len(pageKeys) != 1 || !hex64Re.MatchString(pageKeys[0]) {
		p.writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	pageKey := pageKeys[0]

	if rawTarget != "/pair" && rawTarget != "/begin" && rawTarget != "/finish" {
		p.writeError(w, http.StatusNotFound, "not_found")
		return
	}

	fields, ok := parsePortalPOSTFields(r, rawTarget)
	if !ok {
		p.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}

	if rawTarget == "/pair" {
		pair := p.requestPair(pageKey)
		if pair == nil {
			p.writeError(w, http.StatusConflict, "pair_in_progress")
			return
		}
		p.writeJSON(w, http.StatusOK, map[string]string{"label": pair.label}, pair.secret, approvedSessionSeconds, true)
		return
	}

	cookieVal := extractPortalCookie(r.Header.Values("Cookie"))
	result, err := p.flowRequest(r.Context(), cookieVal, pageKey, rawTarget, fields)
	if err != nil {
		code, ok := oidc.FailureCode(err)
		if !ok {
			p.writeError(w, http.StatusInternalServerError, "authorization_failed")
			return
		}
		if code == "not_paired" {
			p.writeError(w, http.StatusForbidden, code)
			return
		}
		if _, known := flowErrors[code]; known {
			status := http.StatusBadRequest
			if code == "attempt_in_progress" {
				status = http.StatusConflict
			}
			p.writeError(w, status, code)
			return
		}
		p.writeError(w, http.StatusBadRequest, "authorization_failed")
		return
	}

	if rawTarget == "/begin" {
		p.writeJSON(w, http.StatusOK, map[string]any{"url": result}, "", 0, false)
		return
	}
	p.writeJSON(w, http.StatusOK, map[string]any{"plan_authorized": result}, "", 0, true)
	p.completedOnce.Do(func() { close(p.completedCh) })
}

func parsePortalPOSTFields(r *http.Request, path string) (map[string]string, bool) {
	cts := r.Header.Values("Content-Type")
	if len(cts) != 1 || cts[0] != "application/json" {
		return nil, false
	}
	clVals := r.Header.Values("Content-Length")
	if len(clVals) != 1 || !posLenRe.MatchString(clVals[0]) {
		return nil, false
	}
	length, err := strconv.Atoi(clVals[0])
	if err != nil || length <= 0 || length > portalBodyLimit {
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(length)+1))
	if err != nil || len(body) != length {
		return nil, false
	}
	if err := config.ValidateJSONNoDuplicateKeys(body); err != nil {
		return nil, false
	}

	var rawMap map[string]any
	dec := json.NewDecoder(strings.NewReader(string(body)))
	if err := dec.Decode(&rawMap); err != nil || rawMap == nil {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}

	if path != "/finish" {
		if len(rawMap) != 0 {
			return nil, false
		}
		return map[string]string{}, true
	}

	fields := make(map[string]string, len(rawMap))
	for k, v := range rawMap {
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		fields[k] = s
	}
	if !allowedCallbackFieldSet(fields) {
		return nil, false
	}
	return fields, true
}

func extractPortalCookie(cookieHeaders []string) string {
	if len(cookieHeaders) != 1 {
		return ""
	}
	var matches []string
	for _, item := range strings.Split(cookieHeaders[0], ";") {
		name, val, hasEq := strings.Cut(strings.TrimSpace(item), "=")
		if hasEq && name == portalCookieName {
			matches = append(matches, val)
		}
	}
	if len(matches) == 1 && cookieSecret.MatchString(matches[0]) {
		return matches[0]
	}
	return ""
}

func (p *Portal) writeError(w http.ResponseWriter, status int, code string) {
	p.writeJSON(w, status, map[string]string{"error": code}, "", 0, false)
}

func (p *Portal) writeJSON(w http.ResponseWriter, status int, payload any, cookieVal string, maxAge int, setCookie bool) {
	b, err := json.Marshal(payload)
	if err != nil {
		b = []byte(`{"error":"authorization_failed"}`)
		status = http.StatusInternalServerError
	}
	p.writeReply(w, status, "application/json", b, cookieVal, maxAge, setCookie)
}

func (p *Portal) writeReply(w http.ResponseWriter, status int, contentType string, body []byte, cookieVal string, maxAge int, setCookie bool) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", p.policy)
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Connection", "close")
	if setCookie {
		h.Set("Set-Cookie", fmt.Sprintf("%s=%s; Path=/; Max-Age=%d; Secure; HttpOnly; SameSite=Strict", portalCookieName, cookieVal, maxAge))
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func isPrivateLAN(addr netip.Addr) bool {
	for _, cidr := range lanCIDRs {
		if cidr.Contains(addr) {
			return true
		}
	}
	return false
}

type lanFilterListener struct {
	net.Listener
	network netip.Prefix
	sem     chan struct{}
}

func (l *lanFilterListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		tcpAddr, ok := conn.RemoteAddr().(*net.TCPAddr)
		if !ok {
			_ = conn.Close()
			continue
		}
		ip, ok := netip.AddrFromSlice(tcpAddr.IP)
		if !ok {
			_ = conn.Close()
			continue
		}
		ip = ip.Unmap()
		if !ip.IsLoopback() && !l.network.Contains(ip) {
			_ = conn.Close()
			continue
		}
		select {
		case l.sem <- struct{}{}:
			return &semConn{Conn: conn, sem: l.sem}, nil
		default:
			_ = conn.Close()
		}
	}
}

type semConn struct {
	net.Conn
	sem       chan struct{}
	closeOnce sync.Once
}

func (c *semConn) Close() error {
	err := c.Conn.Close()
	c.closeOnce.Do(func() { <-c.sem })
	return err
}
