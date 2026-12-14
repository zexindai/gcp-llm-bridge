package authorize

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"llm-bridge/auth/internal/oidc"
	"llm-bridge/auth/internal/store"
)

func genRSA(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func signIDToken(t *testing.T, key *rsa.PrivateKey, issuer, clientID, sub, nonce string, exp int64) string {
	t.Helper()
	hb, _ := json.Marshal(map[string]any{"alg": "RS256", "kid": "k1"})
	cb, _ := json.Marshal(map[string]any{
		"iss":   issuer,
		"aud":   clientID,
		"sub":   sub,
		"nonce": nonce,
		"iat":   exp - 600,
		"exp":   exp,
	})
	in := base64.RawURLEncoding.EncodeToString(hb) + "." + base64.RawURLEncoding.EncodeToString(cb)
	sum := sha256.Sum256([]byte(in))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func TestTemporaryTLSCertificateProperties(t *testing.T) {
	if _, _, err := TemporaryTLS("not-an-ip"); err == nil {
		t.Fatal("expected error for invalid IP")
	}
	if _, _, err := TemporaryTLS("::1"); err == nil {
		t.Fatal("expected error for IPv6 address")
	}

	tlsCfg, fp, err := TemporaryTLS("192.168.1.50")
	if err != nil {
		t.Fatal(err)
	}
	if len(fp) != 64 {
		t.Fatalf("expected 64-hex SHA-256 fingerprint, got %q", fp)
	}
	cert, err := x509.ParseCertificate(tlsCfg.Certificates[0].Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if cert.IsCA {
		t.Fatal("expected leaf certificate with IsCA=false")
	}
	if len(cert.IPAddresses) != 1 || cert.IPAddresses[0].String() != "192.168.1.50" {
		t.Fatalf("unexpected SAN IPAddresses: %v", cert.IPAddresses)
	}
	dur := cert.NotAfter.Sub(cert.NotBefore)
	if dur != 2*time.Hour {
		t.Fatalf("expected 2h validity, got %v", dur)
	}
	sum := sha256.Sum256(cert.Raw)
	if hex.EncodeToString(sum[:]) != fp {
		t.Fatal("fingerprint mismatch")
	}
}

func TestServeRejectsLoopbackAndPublicWithoutTestFlag(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "slot")
	rtDir := filepath.Join(t.TempDir(), "op")
	_ = os.Mkdir(rtDir, 0o700)
	st, _ := store.New("chatgpt-personal", dir, "chatgpt-oauth", nil)

	for _, badIP := range []string{"127.0.0.1", "8.8.8.8", "invalid"} {
		_, err := Serve(context.Background(), ServeOptions{
			IP:         badIP,
			Port:       18769,
			RuntimeDir: rtDir,
			Store:      st,
		})
		if code, ok := oidc.FailureCode(err); !ok || code != "invalid_address" {
			t.Fatalf("expected invalid_address for %q, got %v", badIP, err)
		}
	}
}

func TestEndToEndPairingReauthorizeAndSecurityRejections(t *testing.T) {
	priv := genRSA(t)
	now := time.Unix(1_800_000_000, 0)

	var tokenCalls atomic.Int32
	var nextSubject = "sub-user-1"
	var nextNonce atomic.Value
	nextNonce.Store("")

	var oauthSrv *httptest.Server
	oauthSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/jwks.json":
			eBytes := big.NewInt(int64(priv.E)).Bytes()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"keys": []any{map[string]any{
					"kty": "RSA", "kid": "k1", "use": "sig", "alg": "RS256",
					"n": base64.RawURLEncoding.EncodeToString(priv.N.Bytes()),
					"e": base64.RawURLEncoding.EncodeToString(eBytes),
				}},
			})
		case "/api/accounts/oauth/token":
			tokenCalls.Add(1)
			_ = r.ParseForm()
			cid := r.PostForm.Get("client_id")
			nonce := nextNonce.Load().(string)
			idTok := signIDToken(t, priv, oauthSrv.URL, cid, nextSubject, nonce, now.Unix()+3600)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id_token":      idTok,
				"access_token":  "acc_" + nextSubject,
				"refresh_token": "ref_" + nextSubject,
				"token_type":    "Bearer",
				"expires_in":    3600,
				"scope":         "openid offline_access " + oidc.PlanScope,
			})
		}
	}))
	defer oauthSrv.Close()

	oidcClient := oidc.NewClient(nil)
	oidcClient.Now = func() time.Time { return now }
	oidcClient.Endpoints = oidc.Endpoints{
		Issuer:       oauthSrv.URL,
		AuthorizeURL: oauthSrv.URL + "/api/accounts/authorize",
		TokenURL:     oauthSrv.URL + "/api/accounts/oauth/token",
		JWKSURL:      oauthSrv.URL + "/.well-known/jwks.json",
		DiscoveryURL: oauthSrv.URL + "/.well-known/openid-configuration",
		Resource:     oidc.DefaultResource,
	}

	slotDir := filepath.Join(t.TempDir(), "slot")
	rtDir := filepath.Join(t.TempDir(), "op")
	if err := os.Mkdir(rtDir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.New("chatgpt-personal", slotDir, "chatgpt-oauth", oidcClient)
	if err != nil {
		t.Fatal(err)
	}

	runBrowserSession := func(reauth bool, fn func(portalURL string, client *http.Client, origin string)) *bool {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		urlCh := make(chan string, 1)
		type outcome struct {
			res *bool
			err error
		}
		doneCh := make(chan outcome, 1)
		go func() {
			res, err := Serve(ctx, ServeOptions{
				IP:                   "127.0.0.1",
				Port:                 0,
				RuntimeDir:           rtDir,
				Store:                st,
				OIDC:                 oidcClient,
				Reauthorize:          reauth,
				AllowLoopbackForTest: true,
				Announce:             func(u string) { urlCh <- u },
			})
			doneCh <- outcome{res: res, err: err}
		}()

		portalURL := <-urlCh
		// Pin client trust strictly to the observed leaf SHA-256 fingerprint from OperatorStatus!
		var opSt OperatorStatusResult
		for i := 0; i < 20; i++ {
			var serr error
			opSt, serr = OperatorStatus(rtDir)
			if serr == nil {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if opSt.SHA256 == "" {
			t.Fatal("unable to query OperatorStatus")
		}

		var gotCertFP string
		httpClient := &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					InsecureSkipVerify: true, // Verified explicitly via VerifyPeerCertificate against OperatorStatus SHA256.
					VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
						sum := sha256.Sum256(rawCerts[0])
						gotCertFP = hex.EncodeToString(sum[:])
						return nil
					},
				},
			},
			Timeout: 5 * time.Second,
		}

		fn(portalURL, httpClient, portalURL)
		if gotCertFP != opSt.SHA256 {
			t.Fatalf("TLS cert fingerprint %q != operator fingerprint %q", gotCertFP, opSt.SHA256)
		}

		select {
		case out := <-doneCh:
			if out.err != nil {
				t.Fatalf("Serve returned error: %v", out.err)
			}
			return out.res
		case <-time.After(3 * time.Second):
			cancel()
			<-doneCh
			t.Fatal("Serve did not exit after completion")
			return nil
		}
	}

	// 1. Initial registration flow + security negative tests.
	pageKey := strings.Repeat("a", 64)
	postJSON := func(client *http.Client, urlStr, origin, key, cookie, body string) (*http.Response, map[string]any) {
		req, _ := http.NewRequest(http.MethodPost, urlStr, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		req.Header.Set("X-Portal", "1")
		if key != "" {
			req.Header.Set("X-Page-Key", key)
		}
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("post %s: %v", urlStr, err)
		}
		defer resp.Body.Close()
		var doc map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&doc)
		return resp, doc
	}

	res1 := runBrowserSession(false, func(portalURL string, client *http.Client, origin string) {
		// GET / returns CSP & HTML.
		getResp, err := client.Get(portalURL + "/")
		if err != nil {
			t.Fatal(err)
		}
		htmlBytes, _ := io.ReadAll(getResp.Body)
		getResp.Body.Close()
		csp := getResp.Header.Get("Content-Security-Policy")
		if getResp.StatusCode != 200 || !strings.Contains(csp, "script-src 'sha256-") ||
			getResp.Header.Get("X-Frame-Options") != "DENY" ||
			!strings.Contains(string(htmlBytes), "llm-bridge · ChatGPT OAuth") {
			t.Fatalf("unexpected portal GET response: code=%d csp=%q", getResp.StatusCode, csp)
		}

		// Bad Origin rejected 403.
		rBadOrg, _ := postJSON(client, portalURL+"/pair", "https://evil.invalid", pageKey, "", `{}`)
		if rBadOrg.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for bad Origin, got %d", rBadOrg.StatusCode)
		}

		// Bad PageKey rejected 403.
		rBadKey, _ := postJSON(client, portalURL+"/pair", origin, "short", "", `{}`)
		if rBadKey.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 for bad X-Page-Key, got %d", rBadKey.StatusCode)
		}

		// /pair succeeds and issues __Host-portal cookie + 16-hex label.
		rPair, pairDoc := postJSON(client, portalURL+"/pair", origin, pageKey, "", `{}`)
		if rPair.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 on /pair, got %d (%v)", rPair.StatusCode, pairDoc)
		}
		label, _ := pairDoc["label"].(string)
		if !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(label) {
			t.Fatalf("invalid pair label %q", label)
		}
		var cookieHeader string
		for _, c := range rPair.Cookies() {
			if c.Name == portalCookieName {
				cookieHeader = c.Name + "=" + c.Value
			}
		}
		if cookieHeader == "" {
			t.Fatal("missing __Host-portal cookie")
		}

		// /begin before approval fails with 403 not_paired.
		rPre, preDoc := postJSON(client, portalURL+"/begin", origin, pageKey, cookieHeader, `{}`)
		if rPre.StatusCode != http.StatusForbidden || preDoc["error"] != "not_paired" {
			t.Fatalf("expected 403 not_paired before approval, got %d %v", rPre.StatusCode, preDoc)
		}

		// Operator inspects status=pending and approves label.
		opSt, err := OperatorStatus(rtDir)
		if err != nil || opSt.Authorize != "pending" {
			t.Fatalf("expected pending status, got %+v err=%v", opSt, err)
		}
		approved, err := OperatorApprove(rtDir, label)
		if err != nil || !approved {
			t.Fatalf("expected approve=true, got %v err=%v", approved, err)
		}

		// /begin with wrong cookie fails 403.
		rWrongCookie, _ := postJSON(client, portalURL+"/begin", origin, pageKey, "__Host-portal="+strings.Repeat("x", 43), `{}`)
		if rWrongCookie.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 403 on wrong cookie, got %d", rWrongCookie.StatusCode)
		}

		// /begin succeeds and encodes dynamic_agent_client + agent_name_hint.
		rBegin, beginDoc := postJSON(client, portalURL+"/begin", origin, pageKey, cookieHeader, `{}`)
		if rBegin.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 on /begin, got %d (%v)", rBegin.StatusCode, beginDoc)
		}
		authURL, _ := url.Parse(beginDoc["url"].(string))
		q := authURL.Query()
		if q.Get("client_id") != oidc.DynamicClientID || q.Get("agent_name_hint") != "chatgpt-oauth" {
			t.Fatalf("unexpected initial authorize query: %v", q)
		}
		redirectURI := q.Get("redirect_uri")
		state := q.Get("state")
		nextNonce.Store(q.Get("nonce"))

		// Callback code omitting iss is rejected (400 invalid_request).
		rNoIss, _ := postJSON(client, portalURL+"/finish", origin, pageKey, cookieHeader,
			`{"redirect_uri":"`+redirectURI+`","state":"`+state+`","code":"c1","client_id":"issued_client_1"}`)
		if rNoIss.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 when code callback omits iss, got %d", rNoIss.StatusCode)
		}

		// Error callback omitting iss IS accepted, clears pending attempt, and NEVER calls /token.
		callsBeforeErr := tokenCalls.Load()
		rDenied, deniedDoc := postJSON(client, portalURL+"/finish", origin, pageKey, cookieHeader,
			`{"redirect_uri":"`+redirectURI+`","state":"`+state+`","error":"access_denied"}`)
		if rDenied.StatusCode != http.StatusBadRequest || deniedDoc["error"] != "access_denied" || tokenCalls.Load() != callsBeforeErr {
			t.Fatalf("unexpected access_denied handling: code=%d doc=%v calls=%d", rDenied.StatusCode, deniedDoc, tokenCalls.Load())
		}

		// Re-run /begin after access_denied and finish with valid iss + code + client_id.
		rBegin2, beginDoc2 := postJSON(client, portalURL+"/begin", origin, pageKey, cookieHeader, `{}`)
		if rBegin2.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 on second /begin, got %d", rBegin2.StatusCode)
		}
		authURL2, _ := url.Parse(beginDoc2["url"].(string))
		q2 := authURL2.Query()
		nextNonce.Store(q2.Get("nonce"))

		finishBody, _ := json.Marshal(map[string]string{
			"redirect_uri": q2.Get("redirect_uri"),
			"iss":          oauthSrv.URL,
			"state":        q2.Get("state"),
			"code":         "auth_code_1",
			"client_id":    "issued_client_1",
		})
		rFin, finDoc := postJSON(client, portalURL+"/finish", origin, pageKey, cookieHeader, string(finishBody))
		if rFin.StatusCode != http.StatusOK || finDoc["plan_authorized"] != true {
			t.Fatalf("expected /finish plan_authorized=true, got %d %v", rFin.StatusCode, finDoc)
		}
	})
	if res1 == nil || !*res1 {
		t.Fatalf("expected Serve result true, got %v", res1)
	}

	// 2. Non-reauthorize Serve refuses once registered (already_registered).
	if _, err := Serve(context.Background(), ServeOptions{
		IP: "127.0.0.1", Port: 0, RuntimeDir: rtDir, Store: st, OIDC: oidcClient, AllowLoopbackForTest: true,
	}); err == nil {
		t.Fatal("expected already_registered error")
	} else if code, _ := oidc.FailureCode(err); code != "already_registered" {
		t.Fatalf("expected already_registered, got %v", err)
	}

	// 3. Reauthorize with DIFFERENT sub fails identity_mismatch and preserves original session;
	//    then reauthorize with SAME sub and callback omitting client_id succeeds & reuses client_id.
	nextSubject = "sub-different-user"
	ctxMismatch, cancelMismatch := context.WithCancel(context.Background())
	defer cancelMismatch()
	urlChM := make(chan string, 1)
	doneM := make(chan error, 1)
	go func() {
		_, err := Serve(ctxMismatch, ServeOptions{
			IP: "127.0.0.1", Port: 0, RuntimeDir: rtDir, Store: st, OIDC: oidcClient,
			Reauthorize: true, AllowLoopbackForTest: true, Announce: func(u string) { urlChM <- u },
		})
		doneM <- err
	}()
	pURL := <-urlChM
	insecClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	rPairM, pairDocM := postJSON(insecClient, pURL+"/pair", pURL, pageKey, "", `{}`)
	cM := portalCookieName + "=" + rPairM.Cookies()[0].Value
	_, _ = OperatorApprove(rtDir, pairDocM["label"].(string))
	_, bDocM := postJSON(insecClient, pURL+"/begin", pURL, pageKey, cM, `{}`)
	auM, _ := url.Parse(bDocM["url"].(string))
	qM := auM.Query()
	if qM.Get("client_id") != "issued_client_1" || qM.Has("agent_name_hint") || qM.Has("id_token_hint") {
		t.Fatalf("reauthorize query must reuse client_id and omit hints: %v", qM)
	}
	nextNonce.Store(qM.Get("nonce"))
	finBodyM, _ := json.Marshal(map[string]string{
		"redirect_uri": qM.Get("redirect_uri"),
		"iss":          oauthSrv.URL,
		"state":        qM.Get("state"),
		"code":         "auth_code_mismatch",
	})
	rFinM, finDocM := postJSON(insecClient, pURL+"/finish", pURL, pageKey, cM, string(finBodyM))
	if rFinM.StatusCode != http.StatusBadRequest || finDocM["error"] != "identity_mismatch" {
		t.Fatalf("expected 400 identity_mismatch, got %d %v", rFinM.StatusCode, finDocM)
	}
	cancelMismatch()
	<-doneM

	// Verify original session preserved after mismatch, then reauthorize with original subject.
	tokBefore, err := st.AccessToken(context.Background())
	if err != nil || tokBefore != "acc_sub-user-1" {
		t.Fatalf("expected original access token preserved, got %q err=%v", tokBefore, err)
	}

	nextSubject = "sub-user-1"
	resReauth := runBrowserSession(true, func(portalURL string, client *http.Client, origin string) {
		rPairR, pairDocR := postJSON(client, portalURL+"/pair", origin, pageKey, "", `{}`)
		cR := portalCookieName + "=" + rPairR.Cookies()[0].Value
		_, _ = OperatorApprove(rtDir, pairDocR["label"].(string))
		_, bDocR := postJSON(client, portalURL+"/begin", origin, pageKey, cR, `{}`)
		auR, _ := url.Parse(bDocR["url"].(string))
		qR := auR.Query()
		nextNonce.Store(qR.Get("nonce"))
		finBodyR, _ := json.Marshal(map[string]string{
			"redirect_uri": qR.Get("redirect_uri"),
			"iss":          oauthSrv.URL,
			"state":        qR.Get("state"),
			"code":         "auth_code_reauth",
		})
		rFinR, finDocR := postJSON(client, portalURL+"/finish", origin, pageKey, cR, string(finBodyR))
		if rFinR.StatusCode != http.StatusOK || finDocR["plan_authorized"] != true {
			t.Fatalf("expected reauth success, got %d %v", rFinR.StatusCode, finDocR)
		}
	})
	if resReauth == nil || !*resReauth {
		t.Fatalf("expected reauthorize result true")
	}
}
