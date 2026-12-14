package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"llm-bridge/auth/internal/drivers"
	"llm-bridge/auth/internal/egress"
)

// RouterOptions configures HTTP routing for app.sock and admin.sock.
type RouterOptions struct {
	Registry    *drivers.Registry
	HealthCheck func(context.Context) error
}

// NewAppHandler builds the HTTP handler exposed on app.sock.
func NewAppHandler(opts RouterOptions) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawTarget, ok := validateRawTarget(r)
		if !ok {
			egress.WriteJSONError(w, http.StatusBadRequest, "invalid_request", "fix_request", "invalid request target")
			return
		}
		if rawTarget == "/healthz" {
			handleHealthz(w, r, opts.HealthCheck)
			return
		}
		if strings.HasPrefix(rawTarget, "/v1/upstreams/") && strings.HasSuffix(rawTarget, "/status") {
			slot := strings.TrimSuffix(strings.TrimPrefix(rawTarget, "/v1/upstreams/"), "/status")
			if slot == "" || strings.Contains(slot, "/") {
				egress.WriteJSONError(w, http.StatusNotFound, "not_found", "fix_request", "route not found")
				return
			}
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				egress.WriteJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "fix_request", "method not allowed")
				return
			}
			drv, found := lookupDriver(opts.Registry, slot)
			if !found {
				egress.WriteJSONError(w, http.StatusNotFound, "unknown_upstream", "fix_request", "unknown upstream slot")
				return
			}
			st, err := drv.Status(r.Context())
			if err != nil {
				egress.WriteJSONError(w, http.StatusInternalServerError, "status_error", "check_storage", "unable to inspect upstream status")
				return
			}
			writeJSON(w, http.StatusOK, st)
			return
		}
		if strings.HasPrefix(rawTarget, "/v1/upstreams/") && strings.HasSuffix(rawTarget, "/models") {
			slot := strings.TrimSuffix(strings.TrimPrefix(rawTarget, "/v1/upstreams/"), "/models")
			if slot == "" || strings.Contains(slot, "/") {
				egress.WriteJSONError(w, http.StatusNotFound, "not_found", "fix_request", "route not found")
				return
			}
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				egress.WriteJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "fix_request", "method not allowed")
				return
			}
			drv, found := lookupDriver(opts.Registry, slot)
			if !found {
				egress.WriteJSONError(w, http.StatusNotFound, "unknown_upstream", "fix_request", "unknown upstream slot")
				return
			}
			cat, ok := drv.(drivers.ModelCatalogDriver)
			if !ok {
				egress.WriteJSONError(w, http.StatusBadRequest, "unsupported_operation", "fix_request", "upstream does not expose a dynamic model catalog")
				return
			}
			models, err := cat.ListModels(r.Context())
			if err != nil {
				if r.Context().Err() != nil {
					return
				}
				code, status, action, _ := drivers.MapSIWCError(err, false)
				egress.WriteJSONError(w, status, code, action, "unable to fetch upstream models")
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"models": models})
			return
		}
		if strings.HasPrefix(rawTarget, "/v1/egress/") {
			rest := strings.TrimPrefix(rawTarget, "/v1/egress/")
			slot, tail, hasTail := strings.Cut(rest, "/")
			if !hasTail || slot == "" || tail == "" {
				egress.WriteJSONError(w, http.StatusNotFound, "not_found", "fix_request", "route not found")
				return
			}
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", http.MethodPost)
				egress.WriteJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "fix_request", "method not allowed")
				return
			}
			drv, found := lookupDriver(opts.Registry, slot)
			if !found {
				egress.WriteJSONError(w, http.StatusNotFound, "unknown_upstream", "fix_request", "unknown upstream slot")
				return
			}
			drv.ServeEgress(w, r, "/"+tail)
			return
		}

		egress.WriteJSONError(w, http.StatusNotFound, "not_found", "fix_request", "route not found")
	})
}

// NewAdminHandler builds the HTTP handler exposed exclusively on admin.sock.
func NewAdminHandler(opts RouterOptions) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawTarget, ok := validateRawTarget(r)
		if !ok {
			egress.WriteJSONError(w, http.StatusBadRequest, "invalid_request", "fix_request", "invalid request target")
			return
		}
		if rawTarget == "/healthz" {
			handleHealthz(w, r, opts.HealthCheck)
			return
		}
		if strings.HasPrefix(rawTarget, "/admin/upstreams/") {
			rest := strings.TrimPrefix(rawTarget, "/admin/upstreams/")
			slot, action, hasAction := strings.Cut(rest, "/")
			if !hasAction || slot == "" || action == "" || strings.Contains(action, "/") {
				egress.WriteJSONError(w, http.StatusNotFound, "not_found", "fix_request", "route not found")
				return
			}
			switch action {
			case "status":
				if r.Method != http.MethodGet {
					w.Header().Set("Allow", http.MethodGet)
					egress.WriteJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "fix_request", "method not allowed")
					return
				}
				drv, found := lookupDriver(opts.Registry, slot)
				if !found {
					egress.WriteJSONError(w, http.StatusNotFound, "unknown_upstream", "fix_request", "unknown upstream slot")
					return
				}
				st, err := drv.AdminStatus(r.Context())
				if err != nil {
					egress.WriteJSONError(w, http.StatusInternalServerError, "status_error", "check_storage", "unable to inspect upstream status")
					return
				}
				writeJSON(w, http.StatusOK, st)
				return
			case "refresh":
				if r.Method != http.MethodPost {
					w.Header().Set("Allow", http.MethodPost)
					egress.WriteJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "fix_request", "method not allowed")
					return
				}
				drv, found := lookupDriver(opts.Registry, slot)
				if !found {
					egress.WriteJSONError(w, http.StatusNotFound, "unknown_upstream", "fix_request", "unknown upstream slot")
					return
				}
				adm, ok := drv.(drivers.AdminLifecycleDriver)
				if !ok {
					egress.WriteJSONError(w, http.StatusBadRequest, "unsupported_operation", "fix_request", "static api_key upstreams do not support OAuth management operations")
					return
				}
				st, err := adm.AdminRefresh(r.Context())
				if err != nil {
					code, status, action, _ := drivers.MapSIWCError(err, false)
					egress.WriteJSONError(w, status, code, action, "unable to refresh upstream credentials")
					return
				}
				writeJSON(w, http.StatusOK, st)
				return
			case "revoke":
				if r.Method != http.MethodPost {
					w.Header().Set("Allow", http.MethodPost)
					egress.WriteJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "fix_request", "method not allowed")
					return
				}
				drv, found := lookupDriver(opts.Registry, slot)
				if !found {
					egress.WriteJSONError(w, http.StatusNotFound, "unknown_upstream", "fix_request", "unknown upstream slot")
					return
				}
				adm, ok := drv.(drivers.AdminLifecycleDriver)
				if !ok {
					egress.WriteJSONError(w, http.StatusBadRequest, "unsupported_operation", "fix_request", "static api_key upstreams do not support OAuth management operations")
					return
				}
				res, err := adm.AdminRevoke(r.Context())
				if err != nil {
					code, status, action, _ := drivers.MapSIWCError(err, false)
					egress.WriteJSONError(w, status, code, action, "unable to revoke upstream credentials")
					return
				}
				writeJSON(w, http.StatusOK, res)
				return
			}
		}

		egress.WriteJSONError(w, http.StatusNotFound, "not_found", "fix_request", "route not found")
	})
}

func validateRawTarget(r *http.Request) (string, bool) {
	if r.URL == nil || r.URL.RawQuery != "" || r.URL.ForceQuery || r.URL.Fragment != "" {
		return "", false
	}
	raw := r.RequestURI
	if raw == "" {
		raw = r.URL.EscapedPath()
	}
	if !strings.HasPrefix(raw, "/") {
		return "", false
	}
	if strings.ContainsAny(raw, "?#\\") || strings.Contains(raw, "%") || strings.Contains(raw, "//") || strings.Contains(raw, "..") {
		return "", false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] >= 0x7f {
			return "", false
		}
	}
	return raw, true
}

func handleHealthz(w http.ResponseWriter, r *http.Request, check func(context.Context) error) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		egress.WriteJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "fix_request", "method not allowed")
		return
	}
	if check != nil {
		if err := check(r.Context()); err != nil {
			egress.WriteJSONError(w, http.StatusServiceUnavailable, "unhealthy", "check_storage", "storage health check failed")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func lookupDriver(reg *drivers.Registry, slot string) (drivers.Driver, bool) {
	if reg == nil {
		return nil, false
	}
	return reg.Get(slot)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	payload, err := json.Marshal(v)
	if err != nil {
		egress.WriteJSONError(w, http.StatusInternalServerError, "internal_error", "retry_later", "failed to encode response")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}
