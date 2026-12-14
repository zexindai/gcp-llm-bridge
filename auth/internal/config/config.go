// Package config loads and strictly validates config.json and upstream secrets.
package config

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"sort"
	"strings"
)

const (
	VisibilityAll      = "all"
	VisibilityShared   = "shared"
	VisibilityPersonal = "personal"

	ProtocolAIPlatform    = "ai-platform"
	ProtocolAIStudio      = "ai-studio"
	ProtocolSIWCResponses = "siwc-responses"

	AuthTypeAPIKey = "api_key"
	AuthTypeOAuth  = "oauth"

	BillingPayg         = "payg"
	BillingSubscription = "subscription"
	BillingFree         = "free"

	DefaultEmbeddingLocation = "us-central1"
	DefaultMaxConcurrency    = 4
	MinMaxConcurrency        = 1
	MaxMaxConcurrency        = 16
	DefaultMaxBodyBytes      = 20 * 1024 * 1024
	MinMaxBodyBytes          = 1024
	MaxMaxBodyBytes          = 20 * 1024 * 1024
	DefaultMaxTextChars      = 200_000
	MinMaxTextChars          = 1
	MaxMaxTextChars          = 200_000
)

var (
	slotNameRe          = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	envNameRe           = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
	envFileKeyRe        = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	projectIDRe         = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	embeddingLocationRe = regexp.MustCompile(`^[a-z]+-[a-z]+[1-9]\d*$`)
	pricingNameRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	placeholderRe       = regexp.MustCompile(`(?i)change.?me|replace.?me|your[_-]|placeholder`)
)

// Options controls configuration loading and visibility filtering.
type Options struct {
	ConfigPath  string
	EnvFilePath string
	Visibility  string
	Slot        string
	EnvLookup   func(string) (string, bool)
}

// Config is the validated runtime configuration for llm-bridge-auth.
type Config struct {
	Visibility string
	Upstreams  map[string]*Upstream
	Order      []string
	secrets    []string
}

// Billing describes upstream cost attribution metadata.
type Billing struct {
	Mode    string `json:"mode"`
	Pricing string `json:"pricing,omitempty"`
}

// AuthSpec describes upstream authentication metadata without raw secrets.
type AuthSpec struct {
	Type      string `json:"type"`
	SecretEnv string `json:"secret_env,omitempty"`
	Provider  string `json:"provider,omitempty"`
	App       string `json:"app,omitempty"`
}

// Upstream holds validated metadata and resolved credential for one slot.
type Upstream struct {
	Slot              string   `json:"slot"`
	Vendor            string   `json:"vendor"`
	Protocol          string   `json:"protocol"`
	Visibility        string   `json:"visibility"`
	Auth              AuthSpec `json:"auth"`
	ProjectID         string   `json:"project_id,omitempty"`
	EmbeddingLocation string   `json:"embedding_location,omitempty"`
	Billing           Billing  `json:"billing"`
	MaxConcurrency    int      `json:"max_concurrency,omitempty"`
	MaxBodyBytes      int      `json:"max_body_bytes,omitempty"`
	MaxTextChars      int      `json:"max_text_chars,omitempty"`
	Secret            string   `json:"-"`
}

// AllSecrets returns unique configured upstream secrets ordered longest-first
// so error redaction masks longer keys before substrings.
func (c *Config) AllSecrets() []string {
	out := make([]string, len(c.secrets))
	copy(out, c.secrets)
	return out
}

type rawConfig struct {
	Version   *int                    `json:"version"`
	Upstreams map[string]*rawUpstream `json:"upstreams"`
	Clients   json.RawMessage         `json:"clients,omitempty"`
}

type rawUpstream struct {
	Vendor            string      `json:"vendor"`
	Protocol          string      `json:"protocol"`
	Auth              *rawAuth    `json:"auth"`
	ProjectID         *string     `json:"project_id"`
	EmbeddingLocation *string     `json:"embedding_location"`
	Visibility        string      `json:"visibility"`
	Billing           *rawBilling `json:"billing"`
	MaxConcurrency    *int        `json:"max_concurrency"`
	MaxBodyBytes      *int        `json:"max_body_bytes"`
	MaxTextChars      *int        `json:"max_text_chars"`
}

type rawAuth struct {
	Type      string  `json:"type"`
	SecretEnv *string `json:"secret_env"`
	Provider  *string `json:"provider"`
	App       *string `json:"app"`
}

type rawBilling struct {
	Mode    string  `json:"mode"`
	Pricing *string `json:"pricing"`
}

// ValidateJSONNoDuplicateKeys checks that raw JSON is well-formed, contains no
// duplicate object keys at any nesting depth, and has no trailing tokens.
func ValidateJSONNoDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := validateJSONValue(dec); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected trailing data after JSON document")
	}
	return nil
}

func validateJSONValue(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	return validateJSONToken(dec, tok)
}

func validateJSONToken(dec *json.Decoder, tok json.Token) error {
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return fmt.Errorf("expected JSON object key string, got %T", keyTok)
			}
			if _, dup := seen[key]; dup {
				return fmt.Errorf("duplicate JSON key %q", key)
			}
			seen[key] = struct{}{}
			if err := validateJSONValue(dec); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return err
		}
		if endTok != json.Delim('}') {
			return fmt.Errorf("expected closing brace, got %v", endTok)
		}
		return nil
	case '[':
		for dec.More() {
			if err := validateJSONValue(dec); err != nil {
				return err
			}
		}
		endTok, err := dec.Token()
		if err != nil {
			return err
		}
		if endTok != json.Delim(']') {
			return fmt.Errorf("expected closing bracket, got %v", endTok)
		}
		return nil
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
}

// DecodeStrictJSONObject decodes a JSON object strictly: no duplicate keys,
// no unknown fields, no trailing data, and top-level value must be an object.
func DecodeStrictJSONObject(data []byte, dst any) error {
	if err := ValidateJSONNoDuplicateKeys(data); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	probe := json.NewDecoder(bytes.NewReader(data))
	first, err := probe.Token()
	if err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	if first != json.Delim('{') {
		return errors.New("JSON root must be an object")
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON schema: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("unexpected trailing JSON token")
	}
	return nil
}

// Load parses and validates config.json and resolves enabled upstream secrets.
func Load(opts Options) (*Config, error) {
	if strings.TrimSpace(opts.ConfigPath) == "" {
		return nil, errors.New("config path is required")
	}
	vis := strings.TrimSpace(opts.Visibility)
	if vis == "" {
		vis = VisibilityAll
	}
	switch vis {
	case VisibilityAll, VisibilityShared, VisibilityPersonal:
	default:
		return nil, fmt.Errorf("invalid visibility filter %q: must be all, shared, or personal", vis)
	}

	rawBytes, err := os.ReadFile(opts.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}

	var envFile map[string]string
	if strings.TrimSpace(opts.EnvFilePath) != "" {
		envFile, err = LoadEnvFile(opts.EnvFilePath)
		if err != nil {
			return nil, fmt.Errorf("read env file: %w", err)
		}
	}

	lookup := opts.EnvLookup
	if lookup == nil {
		lookup = os.LookupEnv
	}
	resolveEnv := func(name string) (string, bool) {
		if v, ok := lookup(name); ok {
			return v, true
		}
		if envFile != nil {
			v, ok := envFile[name]
			return v, ok
		}
		return "", false
	}

	return loadFromBytesWithSlot(rawBytes, vis, strings.TrimSpace(opts.Slot), resolveEnv)
}

// LoadFromBytes parses config.json bytes and validates secrets via envLookup.
func LoadFromBytes(data []byte, visibilityFilter string, envLookup func(string) (string, bool)) (*Config, error) {
	return loadFromBytesWithSlot(data, visibilityFilter, "", envLookup)
}

func loadFromBytesWithSlot(data []byte, visibilityFilter, slotFilter string, envLookup func(string) (string, bool)) (*Config, error) {
	if visibilityFilter == "" {
		visibilityFilter = VisibilityAll
	}
	switch visibilityFilter {
	case VisibilityAll, VisibilityShared, VisibilityPersonal:
	default:
		return nil, fmt.Errorf("invalid visibility filter %q", visibilityFilter)
	}
	if envLookup == nil {
		envLookup = os.LookupEnv
	}

	var raw rawConfig
	if err := DecodeStrictJSONObject(data, &raw); err != nil {
		return nil, err
	}
	if raw.Version == nil || *raw.Version != 1 {
		return nil, errors.New("config.json version must be 1")
	}
	if len(raw.Upstreams) == 0 {
		return nil, errors.New("config.json must define at least one upstream")
	}

	slotNames := make([]string, 0, len(raw.Upstreams))
	for slot := range raw.Upstreams {
		slotNames = append(slotNames, slot)
	}
	sort.Strings(slotNames)

	enabled := make(map[string]*Upstream)
	order := make([]string, 0, len(slotNames))
	secretSet := make(map[string]struct{})

	for _, slot := range slotNames {
		item := raw.Upstreams[slot]
		if item == nil {
			return nil, fmt.Errorf("upstream %q must be an object", slot)
		}
		up, err := validateUpstream(slot, item)
		if err != nil {
			return nil, err
		}
		if visibilityFilter != VisibilityAll && up.Visibility != visibilityFilter {
			continue
		}
		if slotFilter != "" && slot != slotFilter {
			continue
		}
		if up.Auth.Type == AuthTypeAPIKey {
			rawSecret, ok := envLookup(up.Auth.SecretEnv)
			if !ok {
				return nil, fmt.Errorf("upstream %q missing required secret env %s", slot, up.Auth.SecretEnv)
			}
			sec, err := ValidateSecret(up.Auth.SecretEnv, rawSecret)
			if err != nil {
				return nil, fmt.Errorf("upstream %q: %w", slot, err)
			}
			up.Secret = sec
			secretSet[sec] = struct{}{}
		}
		enabled[slot] = up
		order = append(order, slot)
	}

	if len(enabled) == 0 {
		return nil, fmt.Errorf("no upstreams match visibility filter %q", visibilityFilter)
	}

	secrets := make([]string, 0, len(secretSet))
	for sec := range secretSet {
		secrets = append(secrets, sec)
	}
	sort.Slice(secrets, func(i, j int) bool {
		if len(secrets[i]) != len(secrets[j]) {
			return len(secrets[i]) > len(secrets[j])
		}
		return secrets[i] < secrets[j]
	})

	return &Config{
		Visibility: visibilityFilter,
		Upstreams:  enabled,
		Order:      order,
		secrets:    secrets,
	}, nil
}

func validateUpstream(slot string, item *rawUpstream) (*Upstream, error) {
	if !slotNameRe.MatchString(slot) || strings.Contains(slot, "..") {
		return nil, fmt.Errorf("invalid upstream slot name %q", slot)
	}
	if item.Visibility != VisibilityShared && item.Visibility != VisibilityPersonal {
		return nil, fmt.Errorf("upstream %q visibility must be shared or personal", slot)
	}
	if item.Auth == nil {
		return nil, fmt.Errorf("upstream %q missing auth configuration", slot)
	}
	billing, err := validateBilling(slot, item.Billing)
	if err != nil {
		return nil, err
	}

	up := &Upstream{
		Slot:       slot,
		Vendor:     item.Vendor,
		Protocol:   item.Protocol,
		Visibility: item.Visibility,
		Billing:    billing,
	}

	switch item.Protocol {
	case ProtocolAIPlatform:
		if item.Vendor != "google" {
			return nil, fmt.Errorf("upstream %q protocol %s requires vendor google", slot, item.Protocol)
		}
		if err := validateAPIKeyAuth(slot, item.Auth); err != nil {
			return nil, err
		}
		if item.MaxConcurrency != nil || item.MaxBodyBytes != nil || item.MaxTextChars != nil {
			return nil, fmt.Errorf("upstream %q does not accept siwc limits", slot)
		}
		if item.ProjectID == nil || !projectIDRe.MatchString(*item.ProjectID) || len(*item.ProjectID) > 128 {
			return nil, fmt.Errorf("upstream %q requires a valid GCP project_id", slot)
		}
		loc := DefaultEmbeddingLocation
		if item.EmbeddingLocation != nil {
			loc = *item.EmbeddingLocation
			if !embeddingLocationRe.MatchString(loc) {
				return nil, fmt.Errorf("upstream %q invalid embedding_location %q", slot, loc)
			}
		}
		up.Auth = AuthSpec{Type: AuthTypeAPIKey, SecretEnv: *item.Auth.SecretEnv}
		up.ProjectID = *item.ProjectID
		up.EmbeddingLocation = loc

	case ProtocolAIStudio:
		if item.Vendor != "google" {
			return nil, fmt.Errorf("upstream %q protocol %s requires vendor google", slot, item.Protocol)
		}
		if err := validateAPIKeyAuth(slot, item.Auth); err != nil {
			return nil, err
		}
		if item.ProjectID != nil || item.EmbeddingLocation != nil {
			return nil, fmt.Errorf("upstream %q ai-studio cannot set project_id or embedding_location", slot)
		}
		if item.MaxConcurrency != nil || item.MaxBodyBytes != nil || item.MaxTextChars != nil {
			return nil, fmt.Errorf("upstream %q does not accept siwc limits", slot)
		}
		up.Auth = AuthSpec{Type: AuthTypeAPIKey, SecretEnv: *item.Auth.SecretEnv}

	case ProtocolSIWCResponses:
		if item.Vendor != "openai" {
			return nil, fmt.Errorf("upstream %q protocol %s requires vendor openai", slot, item.Protocol)
		}
		if item.Auth.Type != AuthTypeOAuth {
			return nil, fmt.Errorf("upstream %q requires auth.type oauth", slot)
		}
		if item.Auth.SecretEnv != nil {
			return nil, fmt.Errorf("upstream %q oauth cannot set auth.secret_env", slot)
		}
		if item.Auth.Provider == nil || *item.Auth.Provider != "openai-siwc" {
			return nil, fmt.Errorf("upstream %q requires auth.provider openai-siwc", slot)
		}
		if item.Auth.App == nil || !slotNameRe.MatchString(*item.Auth.App) || strings.Contains(*item.Auth.App, "..") {
			return nil, fmt.Errorf("upstream %q requires a valid auth.app", slot)
		}
		if item.ProjectID != nil || item.EmbeddingLocation != nil {
			return nil, fmt.Errorf("upstream %q cannot set project_id or embedding_location", slot)
		}
		maxConc := DefaultMaxConcurrency
		if item.MaxConcurrency != nil {
			if *item.MaxConcurrency < MinMaxConcurrency || *item.MaxConcurrency > MaxMaxConcurrency {
				return nil, fmt.Errorf("upstream %q max_concurrency must be between %d and %d", slot, MinMaxConcurrency, MaxMaxConcurrency)
			}
			maxConc = *item.MaxConcurrency
		}
		maxBody := DefaultMaxBodyBytes
		if item.MaxBodyBytes != nil {
			if *item.MaxBodyBytes < MinMaxBodyBytes || *item.MaxBodyBytes > MaxMaxBodyBytes {
				return nil, fmt.Errorf("upstream %q max_body_bytes must be between %d and %d", slot, MinMaxBodyBytes, MaxMaxBodyBytes)
			}
			maxBody = *item.MaxBodyBytes
		}
		maxChars := DefaultMaxTextChars
		if item.MaxTextChars != nil {
			if *item.MaxTextChars < MinMaxTextChars || *item.MaxTextChars > MaxMaxTextChars {
				return nil, fmt.Errorf("upstream %q max_text_chars must be between %d and %d", slot, MinMaxTextChars, MaxMaxTextChars)
			}
			maxChars = *item.MaxTextChars
		}
		up.Auth = AuthSpec{
			Type:     AuthTypeOAuth,
			Provider: *item.Auth.Provider,
			App:      *item.Auth.App,
		}
		up.MaxConcurrency = maxConc
		up.MaxBodyBytes = maxBody
		up.MaxTextChars = maxChars

	default:
		return nil, fmt.Errorf("upstream %q has unsupported protocol %q", slot, item.Protocol)
	}

	return up, nil
}

func validateAPIKeyAuth(slot string, auth *rawAuth) error {
	if auth.Type != AuthTypeAPIKey {
		return fmt.Errorf("upstream %q requires auth.type api_key", slot)
	}
	if auth.Provider != nil || auth.App != nil {
		return fmt.Errorf("upstream %q api_key auth cannot set oauth provider or app", slot)
	}
	if auth.SecretEnv == nil || !envNameRe.MatchString(*auth.SecretEnv) {
		return fmt.Errorf("upstream %q requires a valid uppercase auth.secret_env", slot)
	}
	return nil
}

func validateBilling(slot string, b *rawBilling) (Billing, error) {
	if b == nil {
		return Billing{Mode: BillingPayg}, nil
	}
	switch b.Mode {
	case BillingPayg, BillingSubscription, BillingFree:
	default:
		return Billing{}, fmt.Errorf("upstream %q invalid billing.mode %q", slot, b.Mode)
	}
	pricing := ""
	if b.Pricing != nil {
		pricing = *b.Pricing
		if b.Mode != BillingPayg {
			return Billing{}, fmt.Errorf("upstream %q billing.pricing is only valid with billing.mode payg", slot)
		}
		if !pricingNameRe.MatchString(pricing) || strings.Contains(pricing, "..") {
			return Billing{}, fmt.Errorf("upstream %q invalid billing.pricing %q", slot, pricing)
		}
	}
	return Billing{Mode: b.Mode, Pricing: pricing}, nil
}

// ValidateSecret checks that an upstream secret is non-empty, non-placeholder,
// and safe to send as an HTTP header value.
func ValidateSecret(envName, raw string) (string, error) {
	val := strings.TrimSpace(raw)
	if val == "" || placeholderRe.MatchString(val) {
		return "", fmt.Errorf("%s must contain a real key, not an example placeholder", envName)
	}
	for i := 0; i < len(val); i++ {
		b := val[i]
		if b < 0x21 || b > 0x7e || b == '<' || b == '>' {
			return "", fmt.Errorf("%s is not a valid HTTP header value", envName)
		}
	}
	return val, nil
}

// LoadEnvFile parses a simple dotenv file into a key/value map.
func LoadEnvFile(path string) (map[string]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%s is a directory", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	values := make(map[string]string)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 16*1024), 1024*1024)
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			return nil, fmt.Errorf("line %d: expected KEY=VALUE", lineNo)
		}
		key := strings.TrimSpace(line[:eq])
		if !envFileKeyRe.MatchString(key) {
			return nil, fmt.Errorf("line %d: invalid environment variable name %q", lineNo, key)
		}
		val := strings.TrimSpace(line[eq+1:])
		val, err = unquoteEnvValue(val)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", lineNo, err)
		}
		values[key] = val
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return values, nil
}

func unquoteEnvValue(raw string) (string, error) {
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		return raw[1 : len(raw)-1], nil
	}
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		inner := raw[1 : len(raw)-1]
		var b strings.Builder
		b.Grow(len(inner))
		for i := 0; i < len(inner); i++ {
			if inner[i] != '\\' {
				b.WriteByte(inner[i])
				continue
			}
			if i+1 >= len(inner) {
				return "", errors.New("unterminated escape sequence")
			}
			i++
			switch inner[i] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			case 't':
				b.WriteByte('\t')
			case '\\', '"':
				b.WriteByte(inner[i])
			default:
				b.WriteByte('\\')
				b.WriteByte(inner[i])
			}
		}
		return b.String(), nil
	}
	if strings.HasPrefix(raw, "'") || strings.HasPrefix(raw, "\"") {
		return "", errors.New("unterminated quoted value")
	}
	if idx := strings.Index(raw, " #"); idx >= 0 {
		raw = strings.TrimSpace(raw[:idx])
	}
	return raw, nil
}
