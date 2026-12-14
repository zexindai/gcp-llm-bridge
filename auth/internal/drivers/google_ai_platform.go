package drivers

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"llm-bridge/auth/internal/config"
	"llm-bridge/auth/internal/egress"
)

const defaultAIPlatformChatOrigin = "https://aiplatform.googleapis.com"

type googleAIPlatformDriver struct {
	upstream    *config.Upstream
	proxy       *egress.Proxy
	chatOrigin  *url.URL
	embedOrigin *url.URL
}

func newGoogleAIPlatformDriver(up *config.Upstream, proxy *egress.Proxy, overrides map[string]string) (*googleAIPlatformDriver, error) {
	chatOrigin, err := resolveOriginURL(defaultAIPlatformChatOrigin, overrides)
	if err != nil {
		return nil, err
	}
	defaultEmbedOrigin := fmt.Sprintf("https://%s-aiplatform.googleapis.com", up.EmbeddingLocation)
	embedOrigin, err := resolveOriginURL(defaultEmbedOrigin, overrides)
	if err != nil {
		return nil, err
	}
	return &googleAIPlatformDriver{
		upstream:    up,
		proxy:       proxy,
		chatOrigin:  chatOrigin,
		embedOrigin: embedOrigin,
	}, nil
}

func (d *googleAIPlatformDriver) Slot() string       { return d.upstream.Slot }
func (d *googleAIPlatformDriver) Protocol() string   { return d.upstream.Protocol }
func (d *googleAIPlatformDriver) AuthType() string   { return d.upstream.Auth.Type }
func (d *googleAIPlatformDriver) Visibility() string { return d.upstream.Visibility }

func (d *googleAIPlatformDriver) Status(context.Context) (any, error) {
	return APIKeyStatus{
		Slot:       d.upstream.Slot,
		AuthType:   config.AuthTypeAPIKey,
		Connection: "configured",
	}, nil
}

func (d *googleAIPlatformDriver) AdminStatus(context.Context) (any, error) {
	return APIKeyAdminStatus{
		Slot:       d.upstream.Slot,
		Protocol:   d.upstream.Protocol,
		Vendor:     d.upstream.Vendor,
		Visibility: d.upstream.Visibility,
		AuthType:   config.AuthTypeAPIKey,
		Connection: "configured",
		SecretEnv:  d.upstream.Auth.SecretEnv,
	}, nil
}

func (d *googleAIPlatformDriver) ServeEgress(w http.ResponseWriter, r *http.Request, upstreamPath string) {
	targetURL, ok := d.resolveTarget(upstreamPath)
	if !ok {
		egress.WriteJSONError(w, http.StatusNotFound, "path_not_allowed", "fix_request", "upstream path is not allowed for ai-platform")
		return
	}
	d.proxy.Serve(w, r, egress.Target{
		URL:          targetURL,
		InjectHeader: "x-goog-api-key",
		InjectValue:  d.upstream.Secret,
	})
}

func (d *googleAIPlatformDriver) resolveTarget(upstreamPath string) (*url.URL, bool) {
	if upstreamPath == "/chat/completions" {
		fixedPath := fmt.Sprintf("/v1/projects/%s/locations/global/endpoints/openapi/chat/completions", d.upstream.ProjectID)
		return buildTargetURL(d.chatOrigin, fixedPath), true
	}
	const embedPrefix = "/embeddings/models/"
	const embedSuffix = ":predict"
	if strings.HasPrefix(upstreamPath, embedPrefix) && strings.HasSuffix(upstreamPath, embedSuffix) {
		model := strings.TrimSuffix(strings.TrimPrefix(upstreamPath, embedPrefix), embedSuffix)
		if !isValidModelSegment(model) {
			return nil, false
		}
		fixedPath := fmt.Sprintf(
			"/v1/projects/%s/locations/%s/publishers/google/models/%s:predict",
			d.upstream.ProjectID,
			d.upstream.EmbeddingLocation,
			model,
		)
		return buildTargetURL(d.embedOrigin, fixedPath), true
	}
	return nil, false
}
