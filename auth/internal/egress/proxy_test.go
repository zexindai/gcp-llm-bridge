package egress

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse url %q: %v", raw, err)
	}
	return u
}

func TestProxyStripsSensitiveHeadersAndInjectsCredential(t *testing.T) {
	const realSecret = "AIzaSyRealSecretValue98765"
	var gotHeaders http.Header
	var gotHost string
	var gotBody string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders = r.Header.Clone()
		gotHost = r.Host
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Secret-Debug", "should-be-dropped")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer upstream.Close()

	proxy := NewProxy(Options{Secrets: []string{realSecret}})
	targetURL := mustURL(t, upstream.URL+"/v1/chat/completions")

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.Serve(w, r, Target{
			URL:          targetURL,
			InjectHeader: "x-goog-api-key",
			InjectValue:  realSecret,
		})
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/egress/gcp-ai-platform-1/chat/completions", strings.NewReader(`{"model":"x"}`))
	req.Host = "evil-spoof.local"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Request-Id", "req-123.abc")
	req.Header.Set("Authorization", "Bearer spoofed")
	req.Header.Set("Proxy-Authorization", "Basic spoofed")
	req.Header.Set("x-api-key", "spoofed-api-key")
	req.Header.Set("x-goog-api-key", "spoofed-goog-key")
	req.Header.Set("Forwarded", "for=1.2.3.4")
	req.Header.Set("X-Forwarded-For", "1.2.3.4")
	req.Header.Set("X-Forwarded-Host", "evil.example")
	req.Header.Set("X-Real-IP", "1.2.3.4")
	req.Header.Set("X-Host", "evil.example")
	req.Header.Set("X-Upstream-Token", "spoof")
	req.Header.Set("X-OpenAI-Org", "spoof")
	req.Header.Set("OpenAI-Organization", "spoof")
	req.Header.Set("X-Custom-Untrusted", "drop-me")

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if gotHost != targetURL.Host {
		t.Fatalf("expected upstream Host %q, got %q", targetURL.Host, gotHost)
	}
	if gotBody != `{"model":"x"}` {
		t.Fatalf("unexpected body %q", gotBody)
	}
	if gotHeaders.Get("x-goog-api-key") != realSecret {
		t.Fatalf("expected injected secret header, got %q", gotHeaders.Get("x-goog-api-key"))
	}
	for _, forbidden := range []string{
		"Authorization", "Proxy-Authorization", "X-Api-Key", "Forwarded",
		"X-Forwarded-For", "X-Forwarded-Host", "X-Real-Ip", "X-Host",
		"X-Upstream-Token", "X-Openai-Org", "Openai-Organization", "X-Custom-Untrusted",
	} {
		if gotHeaders.Get(forbidden) != "" {
			t.Fatalf("forbidden header %s leaked upstream: %q", forbidden, gotHeaders.Get(forbidden))
		}
	}
	if gotHeaders.Get("X-Request-Id") != "req-123.abc" {
		t.Fatalf("expected X-Request-Id forwarded, got %q", gotHeaders.Get("X-Request-Id"))
	}
	if rec.Header().Get("X-Secret-Debug") != "" {
		t.Fatalf("expected non-whitelisted upstream response header stripped")
	}
}

func TestProxyBlocksRedirects(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://attacker.invalid/steal", http.StatusFound)
	}))
	defer upstream.Close()

	proxy := NewProxy(Options{})
	req := httptest.NewRequest(http.MethodPost, "/v1/egress/slot/path", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	proxy.Serve(rec, req, Target{
		URL:          mustURL(t, upstream.URL+"/target"),
		InjectHeader: "x-goog-api-key",
		InjectValue:  "secret-1",
	})

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on redirect, got %d: %s", rec.Code, rec.Body.String())
	}
	var errBody ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &errBody); err != nil {
		t.Fatalf("decode error JSON: %v", err)
	}
	if errBody.Code != "upstream_redirect_blocked" {
		t.Fatalf("unexpected error code %q", errBody.Code)
	}
}

func TestProxyPreservesCompressedStreamsAndRedactsErrorBodies(t *testing.T) {
	const secretLong = "AIzaSyVeryLongSecretKeyForRedactionTest123456"
	const secretShort = "AIzaSyShort999"

	// 1. Compressed 200 stream passthrough (gzip and br bytes untouched).
	var gzipPayload bytes.Buffer
	gz := gzip.NewWriter(&gzipPayload)
	_, _ = gz.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
	_ = gz.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok-gzip":
			// Confirm proxy did not force Accept-Encoding: gzip when client sent br.
			if r.Header.Get("Accept-Encoding") != "br" {
				t.Fatalf("expected client Accept-Encoding br preserved, got %q", r.Header.Get("Accept-Encoding"))
			}
			bodyBytes, _ := io.ReadAll(r.Body)
			if string(bodyBytes) != "raw-compressed-bytes" || r.Header.Get("Content-Encoding") != "br" {
				t.Fatalf("expected compressed request bytes and Content-Encoding=br preserved")
			}
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(gzipPayload.Bytes())
		case "/err-plain":
			w.Header().Set("Retry-After", "42")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"bad key `+secretLong+` encoded=`+url.QueryEscape(secretShort)+`"}}`)
		case "/err-gzip":
			var buf bytes.Buffer
			gw := gzip.NewWriter(&buf)
			_, _ = gw.Write([]byte(`{"error":{"message":"leaked `+secretLong+`"}}`))
			_ = gw.Close()
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write(buf.Bytes())
		case "/err-deflate":
			var buf zlib.Writer
			var raw bytes.Buffer
			buf.Reset(&raw)
			_, _ = buf.Write([]byte(`{"error":"bad `+secretShort+`"}`))
			_ = buf.Close()
			w.Header().Set("Content-Encoding", "deflate")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write(raw.Bytes())
		case "/err-br":
			w.Header().Set("Content-Encoding", "br")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "opaque-br-could-contain-"+secretLong)
		}
	}))
	defer upstream.Close()

	proxy := NewProxy(Options{Secrets: []string{secretLong, secretShort}})

	// Test raw compressed request + response passthrough.
	req := httptest.NewRequest(http.MethodPost, "/ok-gzip", strings.NewReader("raw-compressed-bytes"))
	req.Header.Set("Content-Encoding", "br")
	req.Header.Set("Accept-Encoding", "br")
	rec := httptest.NewRecorder()
	proxy.Serve(rec, req, Target{URL: mustURL(t, upstream.URL+"/ok-gzip"), InjectHeader: "x-goog-api-key", InjectValue: secretLong})
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" || !bytes.Equal(rec.Body.Bytes(), gzipPayload.Bytes()) {
		t.Fatalf("expected compressed gzip response preserved verbatim, code=%d enc=%q", rec.Code, rec.Header().Get("Content-Encoding"))
	}

	// Test 429 + Retry-After + plain/query-escaped redaction.
	reqErr := httptest.NewRequest(http.MethodPost, "/err-plain", strings.NewReader(`{}`))
	recErr := httptest.NewRecorder()
	proxy.Serve(recErr, reqErr, Target{URL: mustURL(t, upstream.URL+"/err-plain"), InjectHeader: "x-goog-api-key", InjectValue: secretLong})
	if recErr.Code != http.StatusTooManyRequests || recErr.Header().Get("Retry-After") != "42" {
		t.Fatalf("expected 429 and Retry-After=42, got %d %q", recErr.Code, recErr.Header().Get("Retry-After"))
	}
	if strings.Contains(recErr.Body.String(), secretLong) || strings.Contains(recErr.Body.String(), secretShort) {
		t.Fatalf("secret leaked in plain error body: %s", recErr.Body.String())
	}

	// Test gzip error body decompression & redaction.
	reqGz := httptest.NewRequest(http.MethodPost, "/err-gzip", strings.NewReader(`{}`))
	recGz := httptest.NewRecorder()
	proxy.Serve(recGz, reqGz, Target{URL: mustURL(t, upstream.URL+"/err-gzip"), InjectHeader: "x-goog-api-key", InjectValue: secretLong})
	if recGz.Code != http.StatusUnauthorized || recGz.Header().Get("Content-Encoding") != "" {
		t.Fatalf("expected 401 with stripped Content-Encoding, got %d %q", recGz.Code, recGz.Header().Get("Content-Encoding"))
	}
	if strings.Contains(recGz.Body.String(), secretLong) || !strings.Contains(recGz.Body.String(), "[REDACTED]") {
		t.Fatalf("expected redacted gzip error body, got %s", recGz.Body.String())
	}

	// Test deflate error body decompression & redaction.
	reqDef := httptest.NewRequest(http.MethodPost, "/err-deflate", strings.NewReader(`{}`))
	recDef := httptest.NewRecorder()
	proxy.Serve(recDef, reqDef, Target{URL: mustURL(t, upstream.URL+"/err-deflate"), InjectHeader: "x-goog-api-key", InjectValue: secretShort})
	if recDef.Code != http.StatusForbidden || strings.Contains(recDef.Body.String(), secretShort) || !strings.Contains(recDef.Body.String(), "[REDACTED]") {
		t.Fatalf("expected redacted deflate error body, got %d %s", recDef.Code, recDef.Body.String())
	}

	// Test opaque br error body replaced safely.
	reqBr := httptest.NewRequest(http.MethodPost, "/err-br", strings.NewReader(`{}`))
	recBr := httptest.NewRecorder()
	proxy.Serve(recBr, reqBr, Target{URL: mustURL(t, upstream.URL+"/err-br"), InjectHeader: "x-goog-api-key", InjectValue: secretLong})
	if recBr.Code != http.StatusForbidden || recBr.Header().Get("Content-Encoding") != "" || strings.Contains(recBr.Body.String(), secretLong) {
		t.Fatalf("expected safe replacement for opaque br error, got %d %s", recBr.Code, recBr.Body.String())
	}
}

func TestProxyBodyLimitContentLengthAndChunked(t *testing.T) {
	if DefaultMaxBodyBytes != 64*1024*1024 {
		t.Fatalf("expected DefaultMaxBodyBytes 64 MiB, got %d", DefaultMaxBodyBytes)
	}
	if string(RedactSecrets([]byte(`{"msg":"bad \u0026key123"}`), []string{"&key123"})) != `{"msg":"bad [REDACTED]"}` {
		t.Fatalf("expected JSON-escaped ampersand secret to be redacted")
	}
	var upstreamHits int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	proxy := NewProxy(Options{MaxBodyBytes: 16})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.Serve(w, r, Target{URL: mustURL(t, upstream.URL+"/ok"), InjectHeader: "x-goog-api-key", InjectValue: "k"})
	}))
	defer srv.Close()

	// 1. Content-Length over limit does not dial upstream.
	resp, err := http.Post(srv.URL, "application/json", strings.NewReader(strings.Repeat("a", 17)))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge || upstreamHits != 0 {
		t.Fatalf("expected 413 with 0 upstream hits, got %d hits=%d", resp.StatusCode, upstreamHits)
	}

	// 2. Chunked stream (ContentLength = -1) over limit aborts with 413.
	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte(strings.Repeat("b", 10)))
		time.Sleep(10 * time.Millisecond)
		_, _ = pw.Write([]byte(strings.Repeat("c", 10)))
		_ = pw.Close()
	}()
	req, _ := http.NewRequest(http.MethodPost, srv.URL, pr)
	req.ContentLength = -1
	resp2, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on oversized chunked stream, got %d", resp2.StatusCode)
	}
}

func TestProxyStreamsSSEChunksAndPropagatesDisconnect(t *testing.T) {
	firstChunkSent := make(chan struct{})
	releaseSecond := make(chan struct{})
	upstreamCanceled := make(chan struct{})

	var mu sync.Mutex
	var closed bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: chunk1\n\n")
		if flusher != nil {
			flusher.Flush()
		}
		select {
		case <-firstChunkSent:
		default:
			close(firstChunkSent)
		}
		select {
		case <-r.Context().Done():
			mu.Lock()
			if !closed {
				closed = true
				close(upstreamCanceled)
			}
			mu.Unlock()
		case <-releaseSecond:
			_, _ = io.WriteString(w, "data: chunk2\n\n")
		}
	}))
	defer upstream.Close()
	defer func() {
		select {
		case <-releaseSecond:
		default:
			close(releaseSecond)
		}
	}()

	proxy := NewProxy(Options{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxy.Serve(w, r, Target{URL: mustURL(t, upstream.URL+"/sse"), InjectHeader: "x-goog-api-key", InjectValue: "k"})
	}))
	defer srv.Close()

	resp, err := http.Post(srv.URL, "application/json", strings.NewReader(`{"stream":true}`))
	if err != nil {
		t.Fatal(err)
	}

	<-firstChunkSent
	buf := make([]byte, 64)
	n, err := resp.Body.Read(buf)
	if err != nil || !strings.Contains(string(buf[:n]), "data: chunk1") {
		t.Fatalf("expected first SSE chunk immediately before stream end, n=%d err=%v body=%q", n, err, string(buf[:n]))
	}

	// Disconnect client before second chunk arrives; upstream context must cancel promptly.
	_ = resp.Body.Close()

	select {
	case <-upstreamCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream request was not canceled on client disconnect")
	}
}
