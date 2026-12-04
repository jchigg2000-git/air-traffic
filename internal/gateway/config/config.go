// Package config loads and validates the inference gateway's environment
// configuration. Secrets are accepted by reference only (env:NAME; vault:/kms:
// recognized for later slices) — an inline credential anywhere in the config
// kills the boot before the gateway binds a port.
package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jchigg2000-git/air-traffic/internal/redact"
)

// Upstream is one proxied vendor route: where to forward, which credential
// reference to resolve at call time, and how that credential is presented.
type Upstream struct {
	BaseURL       string `json:"base_url"`
	CredentialRef string `json:"credential_ref"`
	// Auth selects the header the resolved credential goes into: "x-api-key"
	// (Anthropic's native header) or "bearer" (Authorization: Bearer, what
	// OpenAI-compatible routers expect). Empty means the route's dialect
	// default, so existing single-route configs keep working untouched.
	Auth string `json:"auth,omitempty"`
}

// Auth modes an upstream may request.
const (
	AuthAPIKey = "x-api-key"
	AuthBearer = "bearer"
)

// Config is the gateway's full runtime configuration.
type Config struct {
	ListenAddr string
	// AdvertiseURL is the base URL peers should use to reach this gateway
	// (heartbeats carry it; the harness sends traffic to it). Defaults to
	// http://<ListenAddr>, which is wrong inside a container listening on
	// 0.0.0.0 — set GATEWAY_ADVERTISE_URL there.
	AdvertiseURL string
	// AllowedHosts are the extra hostnames accepted in a request's Host header
	// (internal/hostguard); loopback and localhost always pass. The hostname
	// of AdvertiseURL is always included so peers that reach this gateway by
	// that name are never refused. GATEWAY_ALLOWED_HOSTS adds more.
	AllowedHosts  []string
	Upstreams     map[string]Upstream
	ClientKeysRef string
	// ControlPlaneKeyRef resolves the shared key this gateway presents on the
	// control plane's spine routes. Optional: an unset secret leaves the
	// gateway unauthenticated, which the control plane accepts only from
	// loopback callers.
	ControlPlaneKeyRef string
	Detectors          []string
	PresidioURL        string
	DetectorTimeout    time.Duration
	RedactAction       string // mask | block | per_policy
	FailMode           string // open | closed
	ControlPlaneURL    string
	ObsPushInterval    time.Duration
	PolicyPullInterval time.Duration
	MaxBodyBytes       int64
	// ResponseGuard turns on response-side enforcement: the model's reply is
	// scanned by the in-process detectors and masked/blocked under the same
	// action the request resolved to. Off by default — responses then relay
	// byte-faithfully, exactly as before the guard existed.
	ResponseGuard bool
	// ResponseHoldback is how many bytes of streamed text the guard keeps back
	// so a value split across SSE deltas is seen whole before any of it is
	// released. It is the guard's guarantee and its cost in one number: any
	// detectable value no longer than this is caught, and streamed text
	// reaches the caller this many bytes late.
	ResponseHoldback int
}

// Bounds on GATEWAY_RESPONSE_HOLDBACK_BYTES. Below the floor an IBAN (up to
// 34 characters) no longer fits and the guarantee would be weaker than the
// detector; the ceiling keeps "streaming" meaning something.
const (
	MinResponseHoldback     = 48
	MaxResponseHoldback     = 4096
	DefaultResponseHoldback = 64
)

var (
	// The raw-credential shapes (redact.LooksLikeRawSecret) embedded mid-value,
	// for the places a credential rides inside a larger string instead of
	// being one: a base_url's userinfo or
	// query. The leading boundary keeps ordinary hostnames and paths out of it
	// ("risk-engine.example.com" contains "sk-" but not at a boundary).
	embeddedSecret = regexp.MustCompile(`(^|[^A-Za-z0-9])(sk-|sk_live_|ghp_|gho_|github_pat_|AKIA|ASIA|xoxb-|ya29\.)`)
)

// Load reads and validates the gateway configuration from the environment.
func Load() (Config, error) {
	cfg := Config{
		ListenAddr:         env("GATEWAY_LISTEN_ADDR", "127.0.0.1:8125"),
		ClientKeysRef:      env("GATEWAY_CLIENT_KEYS_REF", "env:GATEWAY_CLIENT_KEYS"),
		ControlPlaneKeyRef: env("GATEWAY_CONTROL_PLANE_KEY_REF", "env:GATEWAY_CONTROL_PLANE_KEY"),
		PresidioURL:        env("GATEWAY_PRESIDIO_URL", "http://127.0.0.1:8126"),
		RedactAction:       env("GATEWAY_REDACT_ACTION", "mask"),
		FailMode:           env("GATEWAY_FAIL_MODE", "closed"),
		ControlPlaneURL:    env("GATEWAY_CONTROL_PLANE_URL", "http://127.0.0.1:8122"),
	}

	cfg.AdvertiseURL = env("GATEWAY_ADVERTISE_URL", "http://"+cfg.ListenAddr)
	adv, err := url.Parse(cfg.AdvertiseURL)
	if err != nil || adv.Scheme == "" || adv.Host == "" {
		return Config{}, fmt.Errorf("GATEWAY_ADVERTISE_URL %q is not an absolute URL", cfg.AdvertiseURL)
	}
	for _, h := range strings.Split(os.Getenv("GATEWAY_ALLOWED_HOSTS"), ",") {
		if h = strings.TrimSpace(h); h != "" {
			cfg.AllowedHosts = append(cfg.AllowedHosts, h)
		}
	}
	cfg.AllowedHosts = append(cfg.AllowedHosts, adv.Hostname())

	upstreams, err := parseUpstreams(os.Getenv("GATEWAY_UPSTREAMS"))
	if err != nil {
		return Config{}, err
	}
	cfg.Upstreams = upstreams

	if !redact.IsSecretRef(cfg.ClientKeysRef) {
		return Config{}, fmt.Errorf("GATEWAY_CLIENT_KEYS_REF %q is not a secret reference (want env:NAME)", cfg.ClientKeysRef)
	}
	if !redact.IsSecretRef(cfg.ControlPlaneKeyRef) {
		return Config{}, fmt.Errorf("GATEWAY_CONTROL_PLANE_KEY_REF %q is not a secret reference (want env:NAME)", cfg.ControlPlaneKeyRef)
	}

	for _, d := range strings.Split(env("GATEWAY_DETECTORS", "regex"), ",") {
		d = strings.TrimSpace(d)
		if d == "" {
			continue
		}
		if d != "regex" && d != "presidio" {
			return Config{}, fmt.Errorf("GATEWAY_DETECTORS: unknown detector %q (want regex, presidio)", d)
		}
		cfg.Detectors = append(cfg.Detectors, d)
	}
	if len(cfg.Detectors) == 0 {
		return Config{}, fmt.Errorf("GATEWAY_DETECTORS resolved to an empty chain")
	}

	switch cfg.RedactAction {
	case "mask", "block", "per_policy":
	default:
		return Config{}, fmt.Errorf("GATEWAY_REDACT_ACTION %q (want mask, block, per_policy)", cfg.RedactAction)
	}
	switch cfg.FailMode {
	case "open", "closed":
	default:
		return Config{}, fmt.Errorf("GATEWAY_FAIL_MODE %q (want open, closed)", cfg.FailMode)
	}

	cfg.DetectorTimeout, err = envMillis("GATEWAY_DETECTOR_TIMEOUT_MS", 800)
	if err != nil {
		return Config{}, err
	}
	cfg.ObsPushInterval, err = envDuration("GATEWAY_OBS_PUSH_INTERVAL", 5*time.Second)
	if err != nil {
		return Config{}, err
	}
	cfg.PolicyPullInterval, err = envDuration("GATEWAY_POLICY_PULL_INTERVAL", 15*time.Second)
	if err != nil {
		return Config{}, err
	}
	cfg.MaxBodyBytes, err = envInt64("GATEWAY_MAX_BODY_BYTES", 10<<20)
	if err != nil {
		return Config{}, err
	}

	switch guard := env("GATEWAY_RESPONSE_GUARD", "off"); guard {
	case "off":
	case "on":
		cfg.ResponseGuard = true
		// The guard runs in-process engines only (detect.Chain.RunLocal). A
		// chain without one would boot, report the guard as on, and scan
		// nothing — refuse instead of shipping an enforcement claim with no
		// detector behind it.
		hasRegex := false
		for _, d := range cfg.Detectors {
			hasRegex = hasRegex || d == "regex"
		}
		if !hasRegex {
			return Config{}, fmt.Errorf("GATEWAY_RESPONSE_GUARD=on needs regex in GATEWAY_DETECTORS: the response guard runs in-process detectors only")
		}
	default:
		return Config{}, fmt.Errorf("GATEWAY_RESPONSE_GUARD %q (want off, on)", guard)
	}
	holdback, err := envInt64("GATEWAY_RESPONSE_HOLDBACK_BYTES", DefaultResponseHoldback)
	if err != nil {
		return Config{}, err
	}
	if holdback < MinResponseHoldback || holdback > MaxResponseHoldback {
		return Config{}, fmt.Errorf("GATEWAY_RESPONSE_HOLDBACK_BYTES %d is out of range (want %d..%d)", holdback, MinResponseHoldback, MaxResponseHoldback)
	}
	cfg.ResponseHoldback = int(holdback)
	return cfg, nil
}

func parseUpstreams(raw string) (map[string]Upstream, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("GATEWAY_UPSTREAMS is required: JSON route → {base_url, credential_ref}")
	}
	// First pass untyped, so inline-secret keys are caught even when the typed
	// decode would reject them as unknown fields with a less pointed message.
	var loose map[string]map[string]any
	if err := json.Unmarshal([]byte(raw), &loose); err != nil {
		return nil, fmt.Errorf("GATEWAY_UPSTREAMS is not valid JSON: %w", err)
	}
	for route, obj := range loose {
		if redact.HasPlaintextSecretKey(obj) {
			return nil, fmt.Errorf("GATEWAY_UPSTREAMS[%s] carries an inline secret; store the credential elsewhere and pass a reference (credential_ref: env:NAME)", route)
		}
	}

	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var upstreams map[string]Upstream
	if err := dec.Decode(&upstreams); err != nil {
		return nil, fmt.Errorf("GATEWAY_UPSTREAMS: %w", err)
	}
	if len(upstreams) == 0 {
		return nil, fmt.Errorf("GATEWAY_UPSTREAMS is empty")
	}
	for route, up := range upstreams {
		u, err := url.Parse(up.BaseURL)
		if err != nil || u.Scheme == "" || u.Host == "" {
			return nil, fmt.Errorf("GATEWAY_UPSTREAMS[%s].base_url %q is not an absolute URL", route, up.BaseURL)
		}
		// A base_url is a credential slot too: userinfo (https://svc:sk-…@host)
		// and query parameters (?api_key=sk-…) both carry one past a check that
		// only looks at credential_ref. Userinfo is rejected outright — the
		// gateway presents credentials as headers, so there is no legitimate
		// reason for one to be in the URL, secret-shaped or not.
		if u.User != nil {
			return nil, fmt.Errorf("GATEWAY_UPSTREAMS[%s].base_url carries userinfo credentials; pass them as credential_ref (env:NAME)", route)
		}
		if embeddedSecret.MatchString(up.BaseURL) || embeddedSecret.MatchString(decodedQuery(u)) {
			return nil, fmt.Errorf("GATEWAY_UPSTREAMS[%s].base_url carries an inline credential; refusing to start (want credential_ref: env:NAME)", route)
		}
		if redact.LooksLikeRawSecret(up.CredentialRef) {
			return nil, fmt.Errorf("GATEWAY_UPSTREAMS[%s].credential_ref looks like a raw credential; refusing to start (want env:NAME)", route)
		}
		if !redact.IsSecretRef(up.CredentialRef) {
			return nil, fmt.Errorf("GATEWAY_UPSTREAMS[%s].credential_ref %q is not a secret reference (want env:NAME)", route, up.CredentialRef)
		}
		switch up.Auth {
		case "", AuthAPIKey, AuthBearer:
		default:
			return nil, fmt.Errorf("GATEWAY_UPSTREAMS[%s].auth %q (want %s, %s, or omit for the route default)", route, up.Auth, AuthAPIKey, AuthBearer)
		}
	}
	return upstreams, nil
}

// decodedQuery flattens a URL's query values after percent-decoding, so a
// credential hidden as %73k-live-… is checked in the form it will be sent.
func decodedQuery(u *url.URL) string {
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return u.RawQuery
	}
	var b strings.Builder
	for k, vs := range q {
		for _, v := range vs {
			b.WriteString(k)
			b.WriteByte('=')
			b.WriteString(v)
			b.WriteByte('&')
		}
	}
	return b.String()
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envMillis(key string, fallback int) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return time.Duration(fallback) * time.Millisecond, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s %q is not a positive integer of milliseconds", key, v)
	}
	return time.Duration(n) * time.Millisecond, nil
}

func envDuration(key string, fallback time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s %q is not a positive Go duration (e.g. 5s)", key, v)
	}
	return d, nil
}

func envInt64(key string, fallback int64) (int64, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s %q is not a positive integer", key, v)
	}
	return n, nil
}
