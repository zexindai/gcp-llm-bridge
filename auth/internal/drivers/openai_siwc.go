package drivers

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"llm-bridge/auth/internal/config"
	"llm-bridge/auth/internal/egress"
	"llm-bridge/auth/internal/oidc"
	"llm-bridge/auth/internal/store"
)

const (
	defaultOpenAIAPIOrigin = "https://api.openai.com"
	siwcProbeText          = "Reply with the single word hello."
	maxSIWCErrorBytes      = 2 << 20
	maxSIWCSSELineBytes    = 16 << 20
)

var (
	siwcRequestIDRe     = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	quotedHeaderParamRe = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
	defaultSIWCRetries  = []time.Duration{250 * time.Millisecond, 500 * time.Millisecond}

	transientSIWC503Errors = map[string]struct{}{
		"subscription_sharing_usage_unavailable": {},
		"subscription_sharing_user_unavailable":  {},
	}
	retryableCatalog503Errors = map[string]struct{}{
		"subscription_sharing_usage_unavailable": {},
		"subscription_sharing_user_unavailable":  {},
		"upstream_unavailable":                   {},
	}
	knownPlanErrorCodes = map[string]struct{}{
		"chatpass_v2_invalid_authorization_context": {},
		"chatpass_v2_scope_not_authorized":          {},
		"subscription_sharing_invalid_user":         {},
		"subscription_sharing_route_not_supported":    {},
		"subscription_sharing_unsupported_capability": {},
		"subscription_sharing_usage_limit_exceeded":  {},
		"subscription_sharing_user_not_eligible":    {},
		"subscription_sharing_usage_unavailable":    {},
		"subscription_sharing_user_unavailable":     {},
	}
	siwcErrorMap = map[string]struct {
		status int
		action string
	}{
		"busy":                                      {http.StatusConflict, "retry_later"},
		"invalid_request":                           {http.StatusBadRequest, "fix_request"},
		"invalid_arguments":                         {http.StatusBadRequest, "fix_request"},
		"forbidden_header":                          {http.StatusBadRequest, "fix_request"},
		"payload_too_large":                         {http.StatusRequestEntityTooLarge, "fix_request"},
		"method_not_allowed":                        {http.StatusMethodNotAllowed, "fix_request"},
		"not_found":                                 {http.StatusNotFound, "fix_request"},
		"forbidden":                                 {http.StatusForbidden, "forbidden"},
		"model_not_available":                       {http.StatusBadRequest, "choose_model"},
		"not_connected":                             {http.StatusUnauthorized, "authorize"},
		"plan_not_authorized":                       {http.StatusForbidden, "authorize_plan"},
		"subscription_sharing_usage_limit_exceeded": {http.StatusTooManyRequests, "manage_usage"},
		"subscription_sharing_usage_unavailable":    {http.StatusServiceUnavailable, "retry_later"},
		"subscription_sharing_user_unavailable":     {http.StatusServiceUnavailable, "retry_later"},
		"upstream_unavailable":                      {http.StatusServiceUnavailable, "retry_later"},
		"subscription_sharing_user_not_eligible":    {http.StatusForbidden, "check_account"},
		"subscription_sharing_invalid_user":         {http.StatusForbidden, "check_account"},
		"upstream_forbidden":                        {http.StatusForbidden, "check_account"},
		"subscription_sharing_route_not_supported":  {http.StatusForbidden, "check_permissions"},
		"subscription_sharing_unsupported_capability": {http.StatusForbidden, "check_permissions"},
		"chatpass_v2_scope_not_authorized":            {http.StatusForbidden, "check_permissions"},
		"chatpass_v2_invalid_authorization_context":   {http.StatusForbidden, "check_permissions"},
		"upstream_unauthorized":                       {http.StatusUnauthorized, "check_auth"},
		"upstream_rate_limited":                       {http.StatusTooManyRequests, "retry_later"},
		"upstream_http_error":                         {http.StatusBadGateway, "retry_later"},
		"model_catalog_unavailable":                   {http.StatusBadGateway, "retry_later"},
		"invalid_model_catalog":                       {http.StatusBadGateway, "retry_later"},
		"invalid_response_stream":                     {http.StatusBadGateway, "check_result"},
		"response_error":                              {http.StatusBadGateway, "check_result"},
		"response_failed":                             {http.StatusBadGateway, "check_result"},
		"response_incomplete":                         {http.StatusBadGateway, "check_result"},
		"result_unknown":                              {http.StatusBadGateway, "check_result"},
		"invalid_grant":                               {http.StatusUnauthorized, "reauthorize"},
		"invalid_refresh_token":                       {http.StatusUnauthorized, "reauthorize"},
		"token_expired":                               {http.StatusUnauthorized, "reauthorize"},
		"refresh_token_expired":                       {http.StatusUnauthorized, "reauthorize"},
		"refresh_token_invalidated":                   {http.StatusUnauthorized, "reauthorize"},
		"refresh_token_reused":                        {http.StatusUnauthorized, "reauthorize"},
		"access_token_expired":                        {http.StatusUnauthorized, "reauthorize"},
		"invalid_client":                              {http.StatusUnauthorized, "check_client"},
		"signed_out":                                  {http.StatusUnauthorized, "reauthorize"},
		"refresh_uncertain":                           {http.StatusServiceUnavailable, "reauthorize"},
		"service_running":                             {http.StatusConflict, "use_admin_socket"},
		"insecure_storage":                            {http.StatusServiceUnavailable, "check_storage"},
		"invalid_storage":                             {http.StatusServiceUnavailable, "check_storage"},
		"storage_error":                               {http.StatusServiceUnavailable, "check_storage"},
		"invalid_app":                                 {http.StatusServiceUnavailable, "check_storage"},
	}
)

type concurrencyGate struct {
	max         int
	mu          sync.Mutex
	activeInf   int
	adminActive bool
}

func newConcurrencyGate(maxConc int) *concurrencyGate {
	return &concurrencyGate{max: maxConc}
}

func (g *concurrencyGate) TryAcquireInference() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.adminActive || g.activeInf >= g.max {
		return false
	}
	g.activeInf++
	return true
}

func (g *concurrencyGate) ReleaseInference() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.activeInf > 0 {
		g.activeInf--
	}
}

func (g *concurrencyGate) TryAcquireAdmin() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.adminActive || g.activeInf > 0 {
		return false
	}
	g.adminActive = true
	return true
}

func (g *concurrencyGate) ReleaseAdmin() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.adminActive = false
}

type openAISIWCDriver struct {
	upstream    *config.Upstream
	store       *store.Store
	gate        *concurrencyGate
	httpClient  *http.Client
	apiOrigin   *url.URL
	retryDelays []time.Duration
}

func newOpenAISIWCDriver(up *config.Upstream, slotDir string, opts RegistryOptions) (*openAISIWCDriver, error) {
	origin, err := resolveOriginURL(defaultOpenAIAPIOrigin, opts.OriginOverride)
	if err != nil {
		return nil, err
	}
	st, err := store.New(up.Slot, slotDir, up.Auth.App, opts.OIDCClient)
	if err != nil {
		return nil, err
	}
	transport := opts.SIWCTransport
	if transport == nil {
		transport = &http.Transport{
			Proxy:                 nil,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 300 * time.Second,
			ForceAttemptHTTP2:     true,
		}
	}
	client := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return egress.ErrRedirectDisallowed
		},
	}
	retries := defaultSIWCRetries
	if opts.SIWCRetryDelays != nil {
		retries = opts.SIWCRetryDelays
		if len(retries) > 2 {
			retries = retries[:2]
		}
	}

	return &openAISIWCDriver{
		upstream:    up,
		store:       st,
		gate:        newConcurrencyGate(up.MaxConcurrency),
		httpClient:  client,
		apiOrigin:   origin,
		retryDelays: retries,
	}, nil
}

func (d *openAISIWCDriver) Slot() string       { return d.upstream.Slot }
func (d *openAISIWCDriver) Protocol() string   { return d.upstream.Protocol }
func (d *openAISIWCDriver) AuthType() string   { return d.upstream.Auth.Type }
func (d *openAISIWCDriver) Visibility() string { return d.upstream.Visibility }
func (d *openAISIWCDriver) Store() *store.Store { return d.store }

func (d *openAISIWCDriver) CheckStorage() error {
	return d.store.CheckStorage()
}

func (d *openAISIWCDriver) AcquireServiceLock() (*store.ServiceLock, error) {
	return d.store.AcquireServiceLock()
}

func (d *openAISIWCDriver) Status(context.Context) (any, error) {
	return d.store.ServiceStatus()
}

func (d *openAISIWCDriver) AdminStatus(context.Context) (any, error) {
	return d.store.Status()
}

func (d *openAISIWCDriver) AdminRefresh(ctx context.Context) (any, error) {
	if !d.gate.TryAcquireAdmin() {
		return nil, oidc.NewFailure("busy")
	}
	defer d.gate.ReleaseAdmin()
	return d.store.AdminRefresh(ctx)
}

func (d *openAISIWCDriver) AdminRevoke(ctx context.Context) (any, error) {
	if !d.gate.TryAcquireAdmin() {
		return nil, oidc.NewFailure("busy")
	}
	defer d.gate.ReleaseAdmin()
	return d.store.Revoke(ctx, false)
}

// MapSIWCError maps a Failure error code to (code, httpStatus, action).
func MapSIWCError(err error, midStream bool) (string, int, string, string) {
	upstreamID := ""
	var f *oidc.Failure
	code := ""
	if errors.As(err, &f) && f != nil {
		code = f.Code
		upstreamID = f.UpstreamRequestID
	}
	if entry, ok := siwcErrorMap[code]; ok {
		return code, entry.status, entry.action, upstreamID
	}
	if midStream {
		return "result_unknown", http.StatusBadGateway, "check_result", upstreamID
	}
	return "internal_error", http.StatusInternalServerError, "retry_later", upstreamID
}

// ListModels returns visible models (visibility == "list") for the slot's account.
func (d *openAISIWCDriver) ListModels(ctx context.Context) ([]ModelEntry, error) {
	token, err := d.store.AccessToken(ctx)
	if err != nil {
		return nil, err
	}
	return d.listModelsWithToken(ctx, token)
}

func (d *openAISIWCDriver) listModelsWithToken(ctx context.Context, accessToken string) ([]ModelEntry, error) {
	targetURL := buildTargetURL(d.apiOrigin, "/v1/models").String()
	maxAttempts := len(d.retryDelays) + 1
	var rawBody []byte

	for attempt := 0; attempt < maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return nil, oidc.NewFailure("model_catalog_unavailable")
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)

		resp, err := d.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, oidc.NewFailure("model_catalog_unavailable")
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxSIWCErrorBytes+1))
		_ = resp.Body.Close()
		if readErr != nil || len(body) > maxSIWCErrorBytes {
			return nil, oidc.NewFailure("model_catalog_unavailable")
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			rawBody = body
			break
		}
		failure := parseHTTPError(resp.StatusCode, resp.Header, body)
		code, _ := oidc.FailureCode(failure)
		_, retryable := retryableCatalog503Errors[code]
		if attempt+1 == maxAttempts || resp.StatusCode != http.StatusServiceUnavailable || !retryable {
			return nil, failure
		}
		if !sleepCtx(ctx, d.retryDelays[attempt]) {
			return nil, ctx.Err()
		}
	}

	if err := config.ValidateJSONNoDuplicateKeys(rawBody); err != nil {
		return nil, oidc.NewFailure("invalid_model_catalog")
	}
	var doc struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(rawBody, &doc); err != nil || doc.Models == nil {
		return nil, oidc.NewFailure("invalid_model_catalog")
	}

	out := make([]ModelEntry, 0, len(doc.Models))
	for _, m := range doc.Models {
		if m == nil {
			return nil, oidc.NewFailure("invalid_model_catalog")
		}
		vis, _ := m["visibility"].(string)
		if vis != "list" {
			continue
		}
		slug, ok1 := m["slug"].(string)
		name, ok2 := m["display_name"].(string)
		if !ok1 || !ok2 || strings.TrimSpace(slug) == "" || strings.TrimSpace(name) == "" {
			return nil, oidc.NewFailure("invalid_model_catalog")
		}
		out = append(out, ModelEntry{Slug: slug, DisplayName: name})
	}
	return out, nil
}

// Probe runs a fixed synthetic probe prompt without returning generated text.
func (d *openAISIWCDriver) Probe(ctx context.Context, slug string) error {
	if !d.gate.TryAcquireInference() {
		return oidc.NewFailure("busy")
	}
	defer d.gate.ReleaseInference()

	payload := map[string]any{
		"model": slug,
		"input": []map[string]any{
			{"role": "user", "content": siwcProbeText},
		},
		"store":  false,
		"stream": true,
	}
	token, err := d.store.AccessToken(ctx)
	if err != nil {
		return err
	}
	models, err := d.listModelsWithToken(ctx, token)
	if err != nil {
		return err
	}
	if !containsSlug(models, slug) {
		return oidc.NewFailure("model_not_available")
	}
	resp, upstreamID, err := d.openResponsesRequest(ctx, token, payload, false)
	if err != nil {
		d.recordAccountSignal(err)
		return err
	}
	defer resp.Body.Close()

	_, _, err = d.consumeStream(ctx, resp, upstreamID, nil)
	if err != nil {
		d.recordAccountSignal(err)
		return err
	}
	_ = d.store.ClearUsageLimit()
	return nil
}

// ServeEgress enforces SIWC validation, concurrency gating, H2 retry rules,
// streaming/non-streaming /v1/responses execution, and terminal status checks.
func (d *openAISIWCDriver) ServeEgress(w http.ResponseWriter, r *http.Request, upstreamPath string) {
	if upstreamPath != "/v1/responses" {
		egress.WriteJSONError(w, http.StatusNotFound, "path_not_allowed", "fix_request", "upstream path is not allowed for siwc-responses")
		return
	}

	reqID := extractClientRequestID(r.Header)
	if len(r.TransferEncoding) > 0 || len(r.Header.Values("Transfer-Encoding")) > 0 {
		writeSIWCError(w, http.StatusBadRequest, "invalid_request", "fix_request", reqID, "")
		return
	}
	if ceVals := r.Header.Values("Content-Encoding"); len(ceVals) > 1 ||
		(len(ceVals) == 1 && !strings.EqualFold(strings.TrimSpace(ceVals[0]), "identity") && strings.TrimSpace(ceVals[0]) != "") {
		writeSIWCError(w, http.StatusUnsupportedMediaType, "invalid_request", "fix_request", reqID, "")
		return
	}
	cts := r.Header.Values("Content-Type")
	if len(cts) != 1 || !isJSONContentType(cts[0]) {
		writeSIWCError(w, http.StatusBadRequest, "invalid_request", "fix_request", reqID, "")
		return
	}
	if clVals := r.Header.Values("Content-Length"); len(clVals) > 0 {
		cl, ok := parseStrictContentLength(clVals)
		if !ok {
			writeSIWCError(w, http.StatusBadRequest, "invalid_request", "fix_request", reqID, "")
			return
		}
		if cl > int64(d.upstream.MaxBodyBytes) {
			writeSIWCError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "fix_request", reqID, "")
			return
		}
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, int64(d.upstream.MaxBodyBytes)+1))
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		writeSIWCError(w, http.StatusBadRequest, "invalid_request", "fix_request", reqID, "")
		return
	}
	if len(rawBody) > d.upstream.MaxBodyBytes {
		writeSIWCError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "fix_request", reqID, "")
		return
	}

	validated, err := validateResponsesPayload(rawBody, d.upstream.MaxTextChars)
	if err != nil {
		code, status, action, _ := MapSIWCError(err, false)
		writeSIWCError(w, status, code, action, reqID, "")
		return
	}

	if !d.gate.TryAcquireInference() {
		writeSIWCError(w, http.StatusConflict, "busy", "retry_later", reqID, "")
		return
	}
	defer d.gate.ReleaseInference()

	token, err := d.store.AccessToken(r.Context())
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		code, status, action, _ := MapSIWCError(err, false)
		writeSIWCError(w, status, code, action, reqID, "")
		return
	}

	models, err := d.listModelsWithToken(r.Context(), token)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		d.recordAccountSignal(err)
		code, status, action, uid := MapSIWCError(err, false)
		writeSIWCError(w, status, code, action, reqID, uid)
		return
	}
	if !containsSlug(models, validated.Model) {
		writeSIWCError(w, http.StatusBadRequest, "model_not_available", "choose_model", reqID, "")
		return
	}

	resp, upstreamID, err := d.openResponsesRequest(r.Context(), token, validated.UpstreamBody, true)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		d.recordAccountSignal(err)
		code, status, action, uid := MapSIWCError(err, false)
		writeSIWCError(w, status, code, action, reqID, uid)
		return
	}
	defer resp.Body.Close()

	if !validated.ClientStream {
		finalResp, _, err := d.consumeStream(r.Context(), resp, upstreamID, nil)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			d.recordAccountSignal(err)
			code, status, action, uid := MapSIWCError(err, true)
			if uid == "" {
				uid = upstreamID
			}
			writeSIWCError(w, status, code, action, reqID, uid)
			return
		}
		_ = d.store.ClearUsageLimit()
		outBytes, merr := json.Marshal(finalResp)
		if merr != nil {
			writeSIWCError(w, http.StatusBadGateway, "result_unknown", "check_result", reqID, upstreamID)
			return
		}
		if upstreamID != "" {
			w.Header().Set("X-Upstream-Request-Id", upstreamID)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Length", strconv.Itoa(len(outBytes)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(outBytes)
		return
	}

	// Streaming SSE mode: validate media type (and first event if Content-Type is missing)
	// before sending downstream 200 SSE headers.
	headersSent := false
	rc := http.NewResponseController(w)
	_, _, err = d.consumeStream(r.Context(), resp, upstreamID, func(kind string, rawJSON []byte) error {
		if !headersSent {
			if upstreamID != "" {
				w.Header().Set("X-Upstream-Request-Id", upstreamID)
			}
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
			_ = rc.Flush()
			headersSent = true
		}
		if kind == "response.completed" {
			_ = d.store.ClearUsageLimit()
		}
		var frame bytes.Buffer
		frame.WriteString("event: ")
		frame.WriteString(kind)
		frame.WriteString("\ndata: ")
		frame.Write(rawJSON)
		frame.WriteString("\n\n")
		if _, werr := w.Write(frame.Bytes()); werr != nil {
			return werr
		}
		_ = rc.Flush()
		return nil
	})
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		d.recordAccountSignal(err)
		code, status, action, uid := MapSIWCError(err, true)
		if uid == "" {
			uid = upstreamID
		}
		if !headersSent {
			writeSIWCError(w, status, code, action, reqID, uid)
			return
		}
		writeMidStreamSSEError(w, rc, code, action, reqID, uid)
	}
}

func (d *openAISIWCDriver) openResponsesRequest(ctx context.Context, accessToken string, payload map[string]any, allowRetry bool) (*http.Response, string, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, "", oidc.NewFailure("invalid_request")
	}
	targetURL := buildTargetURL(d.apiOrigin, "/v1/responses").String()

	maxAttempts := 1
	if allowRetry {
		maxAttempts = len(d.retryDelays) + 1
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, "", oidc.NewFailure("result_unknown")
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")

		resp, err := d.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			// Never replay generation POST on ambiguous network failure (H2).
			return nil, "", oidc.NewFailure("result_unknown")
		}
		upstreamID := extractUpstreamRequestID(resp.Header)
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp, upstreamID, nil
		}

		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxSIWCErrorBytes+1))
		_ = resp.Body.Close()
		failure := parseHTTPError(resp.StatusCode, resp.Header, errBody)
		code, _ := oidc.FailureCode(failure)
		_, transient := transientSIWC503Errors[code]
		// H2: Retry ONLY explicit unaccepted transient 503 codes, NEVER generic upstream_unavailable.
		if attempt+1 == maxAttempts || resp.StatusCode != http.StatusServiceUnavailable || !transient {
			return nil, upstreamID, failure
		}
		if !sleepCtx(ctx, d.retryDelays[attempt]) {
			return nil, upstreamID, ctx.Err()
		}
	}
	return nil, "", oidc.NewFailure("result_unknown")
}

func (d *openAISIWCDriver) consumeStream(
	ctx context.Context,
	resp *http.Response,
	upstreamID string,
	onEvent func(kind string, rawJSON []byte) error,
) (map[string]any, map[string]any, error) {
	missingContentType, err := validateSSEHeaders(resp, upstreamID)
	if err != nil {
		return nil, nil, err
	}

	reader := bufio.NewReaderSize(resp.Body, 32*1024)
	first := true
	for {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		evName, dataBytes, hasEv, readErr := readNextSSEEvent(reader)
		if readErr != nil {
			return nil, nil, oidc.NewFailureWithUpstreamID("result_unknown", upstreamID)
		}
		if !hasEv {
			// Upstream ended without response.completed terminal event.
			return nil, nil, oidc.NewFailureWithUpstreamID("result_unknown", upstreamID)
		}

		if err := config.ValidateJSONNoDuplicateKeys(dataBytes); err != nil {
			return nil, nil, oidc.NewFailureWithUpstreamID("invalid_response_stream", upstreamID)
		}
		var dataMap map[string]any
		if err := json.Unmarshal(dataBytes, &dataMap); err != nil || dataMap == nil {
			return nil, nil, oidc.NewFailureWithUpstreamID("invalid_response_stream", upstreamID)
		}
		kind, _ := dataMap["type"].(string)
		if kind == "" {
			return nil, nil, oidc.NewFailureWithUpstreamID("invalid_response_stream", upstreamID)
		}

		if first {
			first = false
			if missingContentType {
				if evName != "response.created" || kind != "response.created" {
					return nil, nil, oidc.NewFailureWithUpstreamID("invalid_response_stream", upstreamID)
				}
				if _, ok := dataMap["response"].(map[string]any); !ok {
					return nil, nil, oidc.NewFailureWithUpstreamID("invalid_response_stream", upstreamID)
				}
			}
		}

		if evName != kind && (missingContentType || evName != "message") {
			return nil, nil, oidc.NewFailureWithUpstreamID("invalid_response_stream", upstreamID)
		}

		switch kind {
		case "error":
			errObj := dataMap["error"]
			if errObj == nil {
				errObj = dataMap
			}
			return nil, nil, extractPlanFailure(errObj, "response_error", upstreamID)

		case "response.incomplete":
			return nil, nil, oidc.NewFailureWithUpstreamID("response_incomplete", upstreamID)

		case "response.failed":
			respObj, ok := dataMap["response"].(map[string]any)
			if !ok {
				return nil, nil, oidc.NewFailureWithUpstreamID("invalid_response_stream", upstreamID)
			}
			return nil, nil, extractPlanFailure(respObj["error"], "response_failed", upstreamID)

		case "response.output_text.delta":
			if _, ok := dataMap["delta"].(string); !ok {
				return nil, nil, oidc.NewFailureWithUpstreamID("invalid_response_stream", upstreamID)
			}
			if onEvent != nil {
				if err := onEvent(kind, dataBytes); err != nil {
					return nil, nil, err
				}
			}

		case "response.completed":
			respObj, ok := dataMap["response"].(map[string]any)
			if !ok {
				return nil, nil, oidc.NewFailureWithUpstreamID("invalid_response_stream", upstreamID)
			}
			status, _ := respObj["status"].(string)
			if status != "completed" || respObj["error"] != nil {
				return nil, nil, oidc.NewFailureWithUpstreamID("invalid_response_stream", upstreamID)
			}
			if onEvent != nil {
				if err := onEvent(kind, dataBytes); err != nil {
					return nil, nil, err
				}
			}
			usage, _ := respObj["usage"].(map[string]any)
			return respObj, usage, nil

		default:
			if onEvent != nil {
				if err := onEvent(kind, dataBytes); err != nil {
					return nil, nil, err
				}
			}
		}
	}
}

func validateSSEHeaders(resp *http.Response, upstreamID string) (bool, error) {
	cts := resp.Header.Values("Content-Type")
	if len(cts) > 1 {
		return false, oidc.NewFailureWithUpstreamID("invalid_response_stream", upstreamID)
	}
	ct := ""
	if len(cts) == 1 {
		ct = strings.Trim(cts[0], " \t")
	}
	if ct == "" {
		if resp.StatusCode != http.StatusOK {
			return false, oidc.NewFailureWithUpstreamID("invalid_response_stream", upstreamID)
		}
		return true, nil
	}
	media, _, _ := strings.Cut(ct, ";")
	if strings.Trim(media, " \t") != "text/event-stream" {
		return false, oidc.NewFailureWithUpstreamID("invalid_response_stream", upstreamID)
	}
	stripped := quotedHeaderParamRe.ReplaceAllString(ct, "")
	if strings.Contains(stripped, ",") {
		return false, oidc.NewFailureWithUpstreamID("invalid_response_stream", upstreamID)
	}
	return false, nil
}

func readNextSSEEvent(r *bufio.Reader) (eventName string, data []byte, ok bool, err error) {
	eventName = "message"
	var dataBuf bytes.Buffer
	hasData := false
	hasFields := false

	for {
		line, rerr := readLineLimited(r, maxSIWCSSELineBytes)
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return "", nil, false, rerr
		}
		isEOF := errors.Is(rerr, io.EOF)
		line = strings.TrimSuffix(line, "\n")
		line = strings.TrimSuffix(line, "\r")

		if line == "" {
			if hasData {
				return eventName, dataBuf.Bytes(), true, nil
			}
			if hasFields {
				// Event block had no data lines; reset for next event.
				eventName = "message"
				hasFields = false
			}
			if isEOF {
				return "", nil, false, nil
			}
			continue
		}

		hasFields = true
		if strings.HasPrefix(line, ":") {
			if isEOF {
				return "", nil, false, nil
			}
			continue
		}
		field, val, hasColon := strings.Cut(line, ":")
		if !hasColon {
			field = line
			val = ""
		} else if strings.HasPrefix(val, " ") {
			val = val[1:]
		}
		switch field {
		case "event":
			eventName = val
		case "data":
			if hasData {
				dataBuf.WriteByte('\n')
			}
			dataBuf.WriteString(val)
			hasData = true
		}

		if isEOF {
			if hasData {
				return eventName, dataBuf.Bytes(), true, nil
			}
			return "", nil, false, nil
		}
	}
}

func readLineLimited(r *bufio.Reader, maxBytes int) (string, error) {
	var buf bytes.Buffer
	for {
		frag, err := r.ReadSlice('\n')
		if buf.Len()+len(frag) > maxBytes {
			return "", errors.New("sse line exceeds limit")
		}
		buf.Write(frag)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return buf.String(), err
		}
	}
}

func (d *openAISIWCDriver) recordAccountSignal(err error) {
	code, ok := oidc.FailureCode(err)
	if !ok {
		return
	}
	switch code {
	case store.UsageLimitReason:
		_ = d.store.RecordUsageLimit(code)
	case store.IneligibleReason:
		_ = d.store.RecordIneligible(code)
	}
}

func parseHTTPError(status int, hdr http.Header, body []byte) error {
	upstreamID := extractUpstreamRequestID(hdr)
	def := "upstream_http_error"
	switch status {
	case http.StatusUnauthorized:
		def = "upstream_unauthorized"
	case http.StatusForbidden:
		def = "upstream_forbidden"
	case http.StatusTooManyRequests:
		def = "upstream_rate_limited"
	case http.StatusServiceUnavailable:
		def = "upstream_unavailable"
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
		return oidc.NewFailureWithUpstreamID(def, upstreamID)
	}
	return extractPlanFailure(doc["error"], def, upstreamID)
}

func extractPlanFailure(raw any, fallback, upstreamID string) error {
	if m, ok := raw.(map[string]any); ok {
		if code, ok := m["code"].(string); ok {
			if _, known := knownPlanErrorCodes[code]; known {
				return oidc.NewFailureWithUpstreamID(code, upstreamID)
			}
		}
	}
	return oidc.NewFailureWithUpstreamID(fallback, upstreamID)
}

func extractUpstreamRequestID(h http.Header) string {
	vals := h.Values("X-Request-Id")
	if len(vals) != 1 || !siwcRequestIDRe.MatchString(vals[0]) {
		return ""
	}
	return vals[0]
}

func extractClientRequestID(h http.Header) string {
	vals := h.Values("X-Request-Id")
	if len(vals) == 1 && siwcRequestIDRe.MatchString(vals[0]) {
		return vals[0]
	}
	id, err := oidc.RandomHex(16)
	if err != nil {
		return "req-fallback"
	}
	return id
}

func isJSONContentType(val string) bool {
	media, rest, _ := strings.Cut(val, ";")
	if !strings.EqualFold(strings.TrimSpace(media), "application/json") {
		return false
	}
	rest = strings.TrimSpace(rest)
	if rest == "" {
		return true
	}
	rest = strings.ReplaceAll(strings.ToLower(rest), `"`, "")
	return rest == "charset=utf-8"
}

func containsSlug(models []ModelEntry, slug string) bool {
	for _, m := range models {
		if m.Slug == slug {
			return true
		}
	}
	return false
}

func writeSIWCError(w http.ResponseWriter, status int, code, action, requestID, upstreamID string) {
	errObj := map[string]any{
		"request_id": requestID,
		"code":       code,
		"action":     action,
	}
	if upstreamID != "" {
		errObj["upstream_request_id"] = upstreamID
		w.Header().Set("X-Upstream-Request-Id", upstreamID)
	}
	payload, err := json.Marshal(map[string]any{"error": errObj})
	if err != nil {
		payload = []byte(`{"error":{"code":"internal_error","action":"retry_later"}}`)
		status = http.StatusInternalServerError
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

func writeMidStreamSSEError(w http.ResponseWriter, rc *http.ResponseController, code, action, requestID, upstreamID string) {
	errObj := map[string]any{
		"request_id": requestID,
		"code":       code,
		"action":     action,
	}
	if upstreamID != "" {
		errObj["upstream_request_id"] = upstreamID
	}
	var evName string
	var payloadObj map[string]any
	if code == "response_incomplete" {
		evName = "response.incomplete"
		payloadObj = map[string]any{
			"type":     "response.incomplete",
			"response": map[string]any{"status": "incomplete", "error": errObj},
		}
	} else {
		evName = "error"
		payloadObj = map[string]any{
			"type":  "error",
			"error": errObj,
		}
	}
	dataBytes, err := json.Marshal(payloadObj)
	if err != nil {
		return
	}
	var frame bytes.Buffer
	frame.WriteString("event: ")
	frame.WriteString(evName)
	frame.WriteString("\ndata: ")
	frame.Write(dataBytes)
	frame.WriteString("\n\n")
	_, _ = w.Write(frame.Bytes())
	_ = rc.Flush()
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
