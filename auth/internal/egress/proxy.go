// Package egress implements a constrained, streaming HTTP reverse proxy
// that strips client auth/forwarding headers, injects server-side credentials,
// disables redirects, enforces body limits, and redacts upstream secrets.
package egress

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	DefaultMaxBodyBytes  int64 = 64 << 20 // 64 MiB
	DefaultMaxErrorBytes int64 = 2 << 20  // 2 MiB
	copyBufSize                = 32 * 1024
)

var (
	// ErrRedirectDisallowed is returned by CheckRedirect so 3xx responses are never followed.
	ErrRedirectDisallowed = errors.New("upstream redirect disallowed")
	errBodyTooLarge       = errors.New("request body exceeded maximum allowed bytes")
	requestIDRe           = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
)

var hopByHopHeaders = map[string]struct{}{
	"connection":          {},
	"keep-alive":          {},
	"proxy-authenticate":  {},
	"proxy-authorization": {},
	"te":                  {},
	"trailer":             {},
	"transfer-encoding":   {},
	"upgrade":             {},
}

var allowedRequestHeaders = []string{
	"Content-Type",
	"Accept",
	"Content-Encoding",
	"Accept-Encoding",
	"X-Request-Id",
}

var allowedResponseHeaders = []string{
	"Content-Type",
	"Content-Length",
	"Content-Encoding",
	"Content-Language",
	"Retry-After",
	"Cache-Control",
	"Vary",
	"X-Upstream-Request-Id",
}

// Target describes the fixed upstream URL and injected credential header.
type Target struct {
	URL          *url.URL
	InjectHeader string
	InjectValue  string
}

// Options configures a Proxy instance.
type Options struct {
	Transport             http.RoundTripper
	MaxBodyBytes          int64
	MaxErrorBytes         int64
	Secrets               []string
	DialTimeout           time.Duration
	TLSHandshakeTimeout   time.Duration
	ResponseHeaderTimeout time.Duration
}

// Proxy forwards authorized requests to fixed upstream endpoints.
type Proxy struct {
	client       *http.Client
	maxBodyBytes int64
	maxErrBytes  int64
	secrets      []string
}

// ErrorBody is the sanitized JSON error envelope returned by auth endpoints.
type ErrorBody struct {
	Code    string `json:"code"`
	Action  string `json:"action"`
	Message string `json:"message,omitempty"`
}

// WriteJSONError writes a JSON error payload with Content-Type application/json.
func WriteJSONError(w http.ResponseWriter, status int, code, action, message string) {
	payload, err := json.Marshal(ErrorBody{
		Code:    code,
		Action:  action,
		Message: message,
	})
	if err != nil {
		payload = []byte(`{"code":"internal_error","action":"retry_later"}`)
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

// NewProxy constructs a hardened streaming egress proxy.
func NewProxy(opts Options) *Proxy {
	maxBody := opts.MaxBodyBytes
	if maxBody <= 0 {
		maxBody = DefaultMaxBodyBytes
	}
	maxErr := opts.MaxErrorBytes
	if maxErr <= 0 {
		maxErr = DefaultMaxErrorBytes
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	tlsTimeout := opts.TLSHandshakeTimeout
	if tlsTimeout <= 0 {
		tlsTimeout = 10 * time.Second
	}
	respTimeout := opts.ResponseHeaderTimeout
	if respTimeout <= 0 {
		respTimeout = 10 * time.Minute
	}

	transport := opts.Transport
	if transport == nil {
		transport = &http.Transport{
			Proxy:                 nil, // Ignore HTTP_PROXY / HTTPS_PROXY environment variables.
			DisableCompression:    true,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
			DialContext:           (&net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   tlsTimeout,
			ResponseHeaderTimeout: respTimeout,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          64,
			IdleConnTimeout:       90 * time.Second,
		}
	}

	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return ErrRedirectDisallowed
		},
	}

	secrets := make([]string, len(opts.Secrets))
	copy(secrets, opts.Secrets)

	return &Proxy{
		client:       client,
		maxBodyBytes: maxBody,
		maxErrBytes:  maxErr,
		secrets:      secrets,
	}
}

// Serve proxies r to target without buffering large bodies or leaking secrets.
func (p *Proxy) Serve(w http.ResponseWriter, r *http.Request, target Target) {
	if target.URL == nil {
		WriteJSONError(w, http.StatusInternalServerError, "internal_error", "check_config", "missing upstream target URL")
		return
	}
	if r.ContentLength > p.maxBodyBytes {
		WriteJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "fix_request", "request body exceeds maximum allowed size")
		return
	}

	ceValues := r.Header.Values("Content-Encoding")
	if len(ceValues) > 1 {
		WriteJSONError(w, http.StatusUnsupportedMediaType, "unsupported_encoding", "fix_request", "multiple Content-Encoding headers are not supported")
		return
	}
	if len(ceValues) == 1 {
		ce := strings.ToLower(strings.TrimSpace(ceValues[0]))
		switch ce {
		case "", "identity", "gzip", "deflate", "br":
		default:
			WriteJSONError(w, http.StatusUnsupportedMediaType, "unsupported_encoding", "fix_request", "unsupported Content-Encoding")
			return
		}
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var tooLarge atomic.Bool
	var body io.Reader = http.NoBody
	if r.Body != nil && r.ContentLength != 0 {
		body = &limitReader{
			rc:       r.Body,
			limit:    p.maxBodyBytes,
			tooLarge: &tooLarge,
			cancel:   cancel,
		}
	}

	nominated := parseConnectionHeaders(r.Header)
	if _, bad := nominated["content-type"]; bad {
		WriteJSONError(w, http.StatusBadRequest, "invalid_connection_headers", "fix_request", "Connection header cannot nominate Content-Type")
		return
	}
	if _, bad := nominated["content-encoding"]; bad {
		WriteJSONError(w, http.StatusBadRequest, "invalid_connection_headers", "fix_request", "Connection header cannot nominate Content-Encoding")
		return
	}

	outReq, err := http.NewRequestWithContext(ctx, r.Method, target.URL.String(), body)
	if err != nil {
		WriteJSONError(w, http.StatusInternalServerError, "internal_error", "check_config", "failed to construct upstream request")
		return
	}
	outReq.Host = target.URL.Host
	if r.ContentLength >= 0 {
		outReq.ContentLength = r.ContentLength
	} else {
		outReq.ContentLength = -1
	}
	for _, name := range allowedRequestHeaders {
		lower := strings.ToLower(name)
		if _, isHop := hopByHopHeaders[lower]; isHop {
			continue
		}
		if _, isNom := nominated[lower]; isNom {
			continue
		}
		vals := r.Header.Values(name)
		if len(vals) == 0 {
			continue
		}
		if name == "X-Request-Id" {
			v := strings.TrimSpace(vals[0])
			if len(vals) == 1 && requestIDRe.MatchString(v) {
				outReq.Header.Set(name, v)
			}
			continue
		}
		for _, v := range vals {
			outReq.Header.Add(name, v)
		}
	}
	if target.InjectHeader != "" {
		outReq.Header.Set(target.InjectHeader, target.InjectValue)
	}

	resp, err := p.client.Do(outReq)
	if err != nil {
		if tooLarge.Load() || errors.Is(err, errBodyTooLarge) {
			WriteJSONError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "fix_request", "request body exceeds maximum allowed size")
			return
		}
		if errors.Is(err, ErrRedirectDisallowed) {
			WriteJSONError(w, http.StatusBadGateway, "upstream_redirect_blocked", "check_upstream", "upstream attempted an HTTP redirect")
			return
		}
		if r.Context().Err() != nil {
			// Downstream disconnected; abort silently without writing to dead socket.
			return
		}
		if isTimeout(err) {
			WriteJSONError(w, http.StatusGatewayTimeout, "upstream_timeout", "retry_later", "upstream request timed out")
			return
		}
		WriteJSONError(w, http.StatusBadGateway, "upstream_network_error", "retry_later", "unable to reach upstream")
		return
	}
	defer resp.Body.Close()

	respNominated := parseConnectionHeaders(resp.Header)
	if resp.StatusCode >= 400 {
		p.writeRedactedError(w, resp, respNominated)
		return
	}

	copyWhitelistedHeaders(w.Header(), resp.Header, respNominated, true)
	w.WriteHeader(resp.StatusCode)
	rc := http.NewResponseController(w)
	_ = rc.Flush()

	buf := make([]byte, copyBufSize)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			_ = rc.Flush()
		}
		if readErr != nil {
			return
		}
	}
}

func (p *Proxy) writeRedactedError(w http.ResponseWriter, resp *http.Response, nominated map[string]struct{}) {
	copyWhitelistedHeaders(w.Header(), resp.Header, nominated, false)

	raw, err := io.ReadAll(io.LimitReader(resp.Body, p.maxErrBytes+1))
	if err != nil || int64(len(raw)) > p.maxErrBytes {
		writeOpaqueErrorFallback(w, resp.StatusCode)
		return
	}

	ce := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	var plain []byte
	switch ce {
	case "", "identity":
		plain = raw
		if ce == "identity" {
			w.Header().Set("Content-Encoding", "identity")
		}
	case "gzip":
		gr, gerr := gzip.NewReader(bytes.NewReader(raw))
		if gerr != nil {
			writeOpaqueErrorFallback(w, resp.StatusCode)
			return
		}
		plain, gerr = io.ReadAll(io.LimitReader(gr, p.maxErrBytes+1))
		_ = gr.Close()
		if gerr != nil || int64(len(plain)) > p.maxErrBytes {
			writeOpaqueErrorFallback(w, resp.StatusCode)
			return
		}
	case "deflate":
		decoded, derr := decodeDeflate(raw, p.maxErrBytes)
		if derr != nil {
			writeOpaqueErrorFallback(w, resp.StatusCode)
			return
		}
		plain = decoded
	default:
		// Cannot inspect unsupported encodings (e.g. brotli) safely for secret leaks.
		writeOpaqueErrorFallback(w, resp.StatusCode)
		return
	}

	redacted := RedactSecrets(plain, p.secrets)
	w.Header().Set("Content-Length", strconv.Itoa(len(redacted)))
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(redacted)
}

func writeOpaqueErrorFallback(w http.ResponseWriter, status int) {
	const body = `{"error":{"message":"Upstream rejected the request."}}`
	w.Header().Del("Content-Encoding")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func decodeDeflate(raw []byte, maxBytes int64) ([]byte, error) {
	zr, err := zlib.NewReader(bytes.NewReader(raw))
	if err == nil {
		out, readErr := io.ReadAll(io.LimitReader(zr, maxBytes+1))
		_ = zr.Close()
		if readErr == nil && int64(len(out)) <= maxBytes {
			return out, nil
		}
		return nil, errors.New("invalid zlib deflate stream")
	}
	fr := flate.NewReader(bytes.NewReader(raw))
	defer fr.Close()
	out, readErr := io.ReadAll(io.LimitReader(fr, maxBytes+1))
	if readErr != nil || int64(len(out)) > maxBytes {
		return nil, errors.New("invalid raw deflate stream")
	}
	return out, nil
}

func copyWhitelistedHeaders(dst, src http.Header, nominated map[string]struct{}, includeEncoding bool) {
	for _, name := range allowedResponseHeaders {
		lower := strings.ToLower(name)
		if !includeEncoding && (lower == "content-length" || lower == "content-encoding") {
			continue
		}
		if _, isHop := hopByHopHeaders[lower]; isHop {
			continue
		}
		if _, isNom := nominated[lower]; isNom {
			continue
		}
		for _, v := range src.Values(name) {
			dst.Add(name, v)
		}
	}
}

func parseConnectionHeaders(h http.Header) map[string]struct{} {
	vals := h.Values("Connection")
	if len(vals) == 0 {
		return nil
	}
	out := make(map[string]struct{})
	for _, v := range vals {
		for _, part := range strings.Split(v, ",") {
			name := strings.ToLower(strings.TrimSpace(part))
			if name != "" {
				out[name] = struct{}{}
			}
		}
	}
	return out
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// RedactSecrets masks literal, URL-escaped, and JSON-escaped variants of secrets.
func RedactSecrets(data []byte, secrets []string) []byte {
	if len(data) == 0 || len(secrets) == 0 {
		return data
	}
	needleSet := make(map[string]struct{})
	for _, sec := range secrets {
		if sec == "" {
			continue
		}
		needleSet[sec] = struct{}{}
		if esc := url.QueryEscape(sec); esc != "" {
			needleSet[esc] = struct{}{}
		}
		if jb, err := json.Marshal(sec); err == nil && len(jb) >= 2 {
			needleSet[string(jb[1:len(jb)-1])] = struct{}{}
		}
	}
	if len(needleSet) == 0 {
		return data
	}
	needles := make([][]byte, 0, len(needleSet))
	for n := range needleSet {
		needles = append(needles, []byte(n))
	}
	sort.Slice(needles, func(i, j int) bool {
		if len(needles[i]) != len(needles[j]) {
			return len(needles[i]) > len(needles[j])
		}
		return bytes.Compare(needles[i], needles[j]) < 0
	})

	out := data
	mask := []byte("[REDACTED]")
	for _, needle := range needles {
		if bytes.Contains(out, needle) {
			out = bytes.ReplaceAll(out, needle, mask)
		}
	}
	return out
}

type limitReader struct {
	rc       io.ReadCloser
	limit    int64
	read     int64
	tooLarge *atomic.Bool
	cancel   context.CancelFunc
}

func (l *limitReader) Read(p []byte) (int, error) {
	rem := l.limit - l.read
	if rem <= 0 {
		var probe [1]byte
		n, err := l.rc.Read(probe[:])
		if n > 0 {
			l.tooLarge.Store(true)
			l.cancel()
			return 0, errBodyTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := l.rc.Read(p)
	l.read += int64(n)
	return n, err
}

func (l *limitReader) Close() error {
	return l.rc.Close()
}
