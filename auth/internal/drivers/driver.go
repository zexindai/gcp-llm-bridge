// Package drivers implements per-vendor upstream routing, allowlisting, and credential injection.
package drivers

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"llm-bridge/auth/internal/config"
	"llm-bridge/auth/internal/egress"
	"llm-bridge/auth/internal/oidc"
	"llm-bridge/auth/internal/store"
)

const DefaultCredentialsDir = "/var/lib/llm-bridge-auth"

var modelSegmentRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,127}$`)

// Driver handles status reporting and constrained egress for a configured upstream slot.
type Driver interface {
	Slot() string
	Protocol() string
	AuthType() string
	Visibility() string
	Status(ctx context.Context) (any, error)
	AdminStatus(ctx context.Context) (any, error)
	ServeEgress(w http.ResponseWriter, r *http.Request, upstreamPath string)
}

// ModelEntry represents one listable upstream model in an OAuth catalog.
type ModelEntry struct {
	Slug        string `json:"slug"`
	DisplayName string `json:"display_name"`
}

// ModelCatalogDriver is implemented by upstreams that expose dynamic model discovery.
type ModelCatalogDriver interface {
	ListModels(ctx context.Context) ([]ModelEntry, error)
}

// AdminLifecycleDriver is implemented by OAuth upstreams supporting storage checks,
// locking, refresh, revoke, and synthetic probing.
type AdminLifecycleDriver interface {
	AdminRefresh(ctx context.Context) (any, error)
	AdminRevoke(ctx context.Context) (any, error)
	CheckStorage() error
	AcquireServiceLock() (*store.ServiceLock, error)
	Probe(ctx context.Context, slug string) error
	Store() *store.Store
}

// APIKeyStatus is the sanitized status response on app.sock for static API key slots.
type APIKeyStatus struct {
	Slot       string `json:"slot"`
	AuthType   string `json:"auth_type"`
	Connection string `json:"connection"`
}

// APIKeyAdminStatus is the administrative status response on admin.sock for static API key slots.
type APIKeyAdminStatus struct {
	Slot       string `json:"slot"`
	Protocol   string `json:"protocol"`
	Vendor     string `json:"vendor"`
	Visibility string `json:"visibility"`
	AuthType   string `json:"auth_type"`
	Connection string `json:"connection"`
	SecretEnv  string `json:"secret_env"`
}

// RegistryOptions configures driver construction; OriginOverride and SIWCRetryDelays
// are Go-test-only hooks and are never populated from files, flags, or environment variables.
type RegistryOptions struct {
	Proxy           *egress.Proxy
	OriginOverride  map[string]string
	CredentialsDir  string
	OIDCClient      *oidc.Client
	SIWCTransport   http.RoundTripper
	SIWCRetryDelays []time.Duration
}

// Registry maps configured slot names to drivers.
type Registry struct {
	drivers map[string]Driver
	order   []string
}

// NewRegistry builds drivers for all enabled upstreams in cfg.
func NewRegistry(cfg *config.Config, opts RegistryOptions) (*Registry, error) {
	if cfg == nil {
		return nil, fmt.Errorf("nil config")
	}
	proxy := opts.Proxy
	if proxy == nil {
		proxy = egress.NewProxy(egress.Options{Secrets: cfg.AllSecrets()})
	}
	credsRoot := strings.TrimSpace(opts.CredentialsDir)
	if credsRoot == "" {
		credsRoot = DefaultCredentialsDir
	}

	drivers := make(map[string]Driver, len(cfg.Upstreams))
	order := make([]string, 0, len(cfg.Order))
	for _, slot := range cfg.Order {
		up := cfg.Upstreams[slot]
		var (
			drv Driver
			err error
		)
		switch up.Protocol {
		case config.ProtocolAIPlatform:
			drv, err = newGoogleAIPlatformDriver(up, proxy, opts.OriginOverride)
		case config.ProtocolAIStudio:
			drv, err = newGoogleAIStudioDriver(up, proxy, opts.OriginOverride)
		case config.ProtocolSIWCResponses:
			slotDir := filepath.Join(credsRoot, "slots", up.Slot)
			drv, err = newOpenAISIWCDriver(up, slotDir, opts)
		default:
			return nil, fmt.Errorf("unsupported protocol %q for slot %q", up.Protocol, slot)
		}
		if err != nil {
			return nil, err
		}
		drivers[slot] = drv
		order = append(order, slot)
	}

	return &Registry{drivers: drivers, order: order}, nil
}

// Get looks up a driver by slot name.
func (r *Registry) Get(slot string) (Driver, bool) {
	drv, ok := r.drivers[slot]
	return drv, ok
}

// Drivers returns all registered drivers in deterministic slot order.
func (r *Registry) Drivers() []Driver {
	out := make([]Driver, 0, len(r.order))
	for _, slot := range r.order {
		out = append(out, r.drivers[slot])
	}
	return out
}

func isValidModelSegment(model string) bool {
	return modelSegmentRe.MatchString(model) && !strings.Contains(model, "..")
}

func resolveOriginURL(defaultOrigin string, overrides map[string]string) (*url.URL, error) {
	raw := defaultOrigin
	if overrides != nil {
		if ov, ok := overrides[defaultOrigin]; ok && ov != "" {
			raw = ov
		}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("invalid origin URL %q", raw)
	}
	u.Path = ""
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return u, nil
}

func buildTargetURL(origin *url.URL, fixedPath string) *url.URL {
	u := *origin
	u.Path = fixedPath
	u.RawPath = ""
	u.RawQuery = ""
	u.Fragment = ""
	return &u
}
