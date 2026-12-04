package model

import "time"

// GatewayRedaction locates one gateway detection: offsets into the named
// request field. No value, ever.
type GatewayRedaction struct {
	Path       string  `json:"path"`
	Type       string  `json:"type"`
	Start      int     `json:"start"`
	End        int     `json:"end"`
	Detector   string  `json:"detector"`
	Confidence float64 `json:"confidence"`
}

// GatewayRequestReport is the gateway's per-request redaction audit record —
// types, offsets, counts, never values. Shared contract: the gateway emits
// it, the control plane ingests it at POST /api/gateway/leaks, the harness
// joins it against ground truth by RequestID.
type GatewayRequestReport struct {
	RequestID string `json:"request_id"`
	Route     string `json:"route"`
	Action    string `json:"action"` // pass | mask | block | detect
	Model     string `json:"model,omitempty"`
	// Principal attribution, from the keystore key that authenticated the
	// request. Legacy GATEWAY_CLIENT_KEYS callers report app_id "env".
	//
	// Subject is the one field here that can hold a human identifier, and it
	// is the first such field in this type — everything else is types,
	// offsets and counts. It is safe in a different way than the rest: the
	// owner authored it at issuance, so it is a deliberate label rather than
	// content extracted from traffic. Treat it as such when choosing what to
	// put in it.
	AppID   string `json:"app_id,omitempty"`
	KeyID   string `json:"key_id,omitempty"`
	Subject string `json:"subject,omitempty"`
	// Baseline names which baseline decided Action, so a per-app posture is
	// visible in the feed rather than having to be inferred from app_id.
	Baseline string `json:"baseline,omitempty"`
	// RequestedBaseline is set only when the caller's app names a baseline
	// the gateway has not pulled: it names that baseline, and Baseline then
	// carries the global one that was applied in its place. Empty means no
	// substitution happened.
	RequestedBaseline string             `json:"requested_baseline,omitempty"`
	Redactions        []GatewayRedaction `json:"redactions,omitempty"`
	DetectorErrors    []string           `json:"detector_errors,omitempty"`
	FailModeTripped   bool               `json:"fail_mode_tripped,omitempty"`
	Stream            bool               `json:"stream,omitempty"`
	UpstreamStatus    int                `json:"upstream_status,omitempty"`
	// GatewayStatus is the HTTP status the gateway wrote itself, set on every
	// exit that answered the caller without relaying an upstream response
	// (policy block, fail-closed trip, a reply the response guard refused, and
	// every Error below). Exactly one of UpstreamStatus and GatewayStatus is
	// set on a report.
	GatewayStatus int `json:"gateway_status,omitempty"`
	// Error names why the gateway could not complete the request — one of the
	// GatewayErr* codes, never free text. Empty on a relayed response and on a
	// deliberate refusal (block, fail-closed), which Action already names.
	// Without it a route failing every request looks idle: the failure leaves
	// no report and no metric.
	Error string `json:"error,omitempty"`
	// TokensIn/TokensOut are what the vendor reported for THIS request, not a
	// gateway estimate: absent usage stays zero rather than being guessed at.
	// There is deliberately no cost field — see docs/plans/TODO-gateway-deferred.md;
	// pricing belongs to whoever owns the contract, not to the proxy.
	TokensIn       int64 `json:"tokens_in,omitempty"`
	TokensOut      int64 `json:"tokens_out,omitempty"`
	LatencyMS      int64 `json:"latency_ms"`
	AddedLatencyMS int64 `json:"added_latency_ms"`
	// The response-side half, set only by a gateway running the response
	// guard (GATEWAY_RESPONSE_GUARD=on). All four are omitted otherwise, so a
	// report from a guard-less gateway is byte-identical to what it was before
	// these fields existed.
	//
	// ResponseGuard says what the guard did with the reply: ResponseScanned
	// (every text field went through the detector) or ResponseUnguardable (the
	// body could not be parsed, an event or a tool call's input was too large
	// to hold, so part or all of it was not scanned — refused under
	// fail-closed, relayed and flagged under fail-open; or a streamed reply
	// held so much behind its text that its run of text was cut and scanned in
	// two halves — relayed and flagged under either mode, whether fail-closed
	// should refuse it being an open question). Empty means the guard
	// did not run on this response: it is off, the request never reached the
	// vendor, or the vendor answered with a non-2xx error envelope.
	ResponseGuard string `json:"response_guard,omitempty"`
	// ResponseAction is what the guard did about a detection in the reply —
	// mask, block or detect — and empty when it found nothing. Action above
	// stays the request-side verdict; the two are independent.
	ResponseAction string `json:"response_action,omitempty"`
	// ResponseRedactions locates each detection in the reply: Path names the
	// response field (content[0].text, choices[0].message.content) and the
	// offsets are into that field's full text as the vendor sent it,
	// reassembled across stream deltas. Same rule as Redactions: no value.
	ResponseRedactions []GatewayRedaction `json:"response_redactions,omitempty"`
	// ResponseAddedLatencyMS is the time spent scanning the reply. It is not
	// the streaming cost — that is the holdback, a fixed number of bytes the
	// heartbeat reports — only the detector's own CPU time.
	ResponseAddedLatencyMS int64     `json:"response_added_latency_ms,omitempty"`
	At                     time.Time `json:"at"`
}

// Values of GatewayRequestReport.ResponseGuard.
const (
	ResponseScanned     = "scanned"
	ResponseUnguardable = "unguardable"
)

// Error codes a GatewayRequestReport can carry: the ways a proxied request
// fails inside the gateway after the caller authenticated. Authentication
// failures are counted, not reported — see the gateway's metrics.
const (
	GatewayErrNoUpstream          = "no_upstream"
	GatewayErrBodyUnreadable      = "body_unreadable"
	GatewayErrInvalidJSON         = "invalid_json"
	GatewayErrRewriteFailed       = "rewrite_failed"
	GatewayErrCredential          = "credential_unavailable"
	GatewayErrUpstreamURL         = "upstream_url_unusable"
	GatewayErrRequestBuild        = "request_build_failed"
	GatewayErrUpstreamUnreachable = "upstream_unreachable"
	// GatewayErrResponseUnguardable: the response guard is on and the vendor's
	// 2xx reply could not be parsed for scanning (not JSON, compressed, or over
	// the size limit), so under fail-closed the gateway refused to relay it.
	GatewayErrResponseUnguardable = "response_unguardable"
)

// Bounds on a report's variable-size fields. Applied on both sides of the
// spine: the gateway clamps before a report enters its ring, so one oversized
// proxied request can never produce a push the control plane's 2 MB decoder
// rejects; the control plane clamps again on ingest, so a hostile or buggy
// gateway cannot balloon the ring. Truncation only — Clamp never adds, so the
// metadata-only guarantee is unaffected.
const (
	maxReportIDLen        = 128
	maxReportModelLen     = 256
	maxReportLabelLen     = 64  // route, app_id, key_id, baselines, error
	maxReportSubjectLen   = 200 // matches the keystore's issuance bound
	maxReportDetectorErrs = 5
	maxReportDetectorErr  = 300
	maxReportRedactions   = 500
	maxReportPathLen      = 200
)

// Clamp bounds string and slice growth in place.
func (r *GatewayRequestReport) Clamp() {
	r.RequestID = truncate(r.RequestID, maxReportIDLen)
	r.Model = truncate(r.Model, maxReportModelLen)
	r.Route = truncate(r.Route, maxReportLabelLen)
	r.AppID = truncate(r.AppID, maxReportLabelLen)
	r.KeyID = truncate(r.KeyID, maxReportLabelLen)
	r.Baseline = truncate(r.Baseline, maxReportLabelLen)
	r.RequestedBaseline = truncate(r.RequestedBaseline, maxReportLabelLen)
	r.Subject = truncate(r.Subject, maxReportSubjectLen)
	r.Error = truncate(r.Error, maxReportLabelLen)
	r.ResponseGuard = truncate(r.ResponseGuard, maxReportLabelLen)
	r.ResponseAction = truncate(r.ResponseAction, maxReportLabelLen)
	if len(r.ResponseRedactions) > maxReportRedactions {
		r.ResponseRedactions = r.ResponseRedactions[:maxReportRedactions]
	}
	for i := range r.ResponseRedactions {
		r.ResponseRedactions[i].Path = truncate(r.ResponseRedactions[i].Path, maxReportPathLen)
	}
	if len(r.DetectorErrors) > maxReportDetectorErrs {
		r.DetectorErrors = r.DetectorErrors[:maxReportDetectorErrs]
	}
	for i, e := range r.DetectorErrors {
		r.DetectorErrors[i] = truncate(e, maxReportDetectorErr)
	}
	if len(r.Redactions) > maxReportRedactions {
		r.Redactions = r.Redactions[:maxReportRedactions]
	}
	for i := range r.Redactions {
		r.Redactions[i].Path = truncate(r.Redactions[i].Path, maxReportPathLen)
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// GatewayHeartbeatInterval is how often a gateway announces itself, and
// GatewayStaleAfter is how old a heartbeat may be before the control plane
// stops believing it: one missed beat is jitter, three is an outage. Both
// halves of the spine and the harness read these, so the window the gateway
// promises and the window the control plane enforces cannot drift apart.
const (
	GatewayHeartbeatInterval = 15 * time.Second
	GatewayStaleAfter        = 3 * GatewayHeartbeatInterval
)

// EnforcementReport is the gateway's periodic heartbeat: which vendor
// capabilities it is actively enforcing right now. Freshness is what flips
// proxy_enforced from label to truth; staleness raises drift.
//
// Action is the effective default action (what a caller with no app-scoped
// baseline gets). The fields after Vendors say which pulled state produced
// it, so a gateway stuck on a stale snapshot can be told apart from a current
// one. All are optional: a heartbeat from an older gateway omits them, and a
// nil pointer means "not reported", never zero.
type EnforcementReport struct {
	GatewayID string              `json:"gateway_id"`
	BaseURL   string              `json:"base_url"`
	Action    string              `json:"action"`
	Detectors []string            `json:"detectors,omitempty"`
	Vendors   map[string][]string `json:"vendors"`
	// PolicyBaseline is the baseline id of the last policy pulled from the
	// control plane; empty when none is applied or the action is pinned by
	// GATEWAY_REDACT_ACTION.
	PolicyBaseline string `json:"policy_baseline,omitempty"`
	// ActionDefaulted is true when the gateway takes its action from policy
	// (GATEWAY_REDACT_ACTION=per_policy) but holds no pulled policy action, so
	// Action is its built-in default (mask) — chosen by neither the control
	// plane nor the gateway's config. A gateway restarted while the control
	// plane has no policy sits here; so does a fresh one before its first
	// pull. Distinguishes that posture from a pinned action, which also
	// reports no PolicyBaseline.
	ActionDefaulted bool `json:"action_defaulted,omitempty"`
	// PackVersion is the pattern-pack version the gateway last took, including
	// one it rejected (that version is recorded so it is not re-fetched).
	PackVersion *int `json:"pack_version,omitempty"`
	// KeystoreVersion is the pulled keystore snapshot version; nil until the
	// first successful keystore pull.
	KeystoreVersion *int `json:"keystore_version,omitempty"`
	// DetectorRan is whether every configured detector answered on the most
	// recent proxied request that ran the chain: false means at least one
	// errored (under fail-open that request went out unfiltered by it), nil
	// means no request has run the chain since the gateway started.
	DetectorRan *bool `json:"detector_ran,omitempty"`
	// ResponseGuard is whether this gateway scans what the vendor sends back,
	// and ResponseHoldbackBytes is the streaming window it holds to do so.
	// Reported, not inferred: the request-side claim in Vendors says nothing
	// about replies, and a gateway without the guard relays them untouched.
	ResponseGuard         bool      `json:"response_guard,omitempty"`
	ResponseHoldbackBytes int       `json:"response_holdback_bytes,omitempty"`
	At                    time.Time `json:"at,omitempty"`
}

// Pattern kinds: what shape of detector artifact a rule or proposal carries.
// An empty kind means regex (rules persisted before kinds existed).
const (
	KindRegex     = "regex"
	KindDenyList  = "deny_list"
	KindThreshold = "threshold"
	// KindAllowList suppresses a span whose exact text is a known false
	// positive for that type. It is the only kind that REMOVES a detection —
	// every other kind adds one — and it exists because score thresholds
	// cannot separate a real hit from a false one when the NER model returns
	// the same confidence for both (spaCy returns 0.85 for every PERSON and
	// LOCATION it finds, true or not).
	KindAllowList = "allow_list"
)

// PatternRule is one flywheel-approved detector addition, distributed to
// gateways via GET /api/gateway/patterns. Exactly one artifact is set,
// selected by Kind: Regex (with optional Context words for Presidio's
// context enhancer), DenyList terms, or a per-type score Threshold.
type PatternRule struct {
	ID         string    `json:"id"`
	Type       string    `json:"type"`
	Kind       string    `json:"kind,omitempty"` // "" = regex
	Regex      string    `json:"regex,omitempty"`
	DenyList   []string  `json:"deny_list,omitempty"`
	AllowList  []string  `json:"allow_list,omitempty"`
	Threshold  float64   `json:"threshold,omitempty"`
	Context    []string  `json:"context,omitempty"`
	Confidence float64   `json:"confidence,omitempty"`
	Rationale  string    `json:"rationale,omitempty"`
	AddedAt    time.Time `json:"added_at,omitempty"`
}

// PatternPack is the versioned active rule set; gateways hot-reload on a
// version bump, no restart.
type PatternPack struct {
	Version   int           `json:"version"`
	UpdatedAt time.Time     `json:"updated_at,omitempty"`
	Rules     []PatternRule `json:"rules"`
}

// InferenceCapture records one request that reached the synthetic inference
// upstream (/synthetic/{vendor}/v1/messages). Bodies are stored as received
// (bounded to the upstream's capture byte cap) because harness traffic is
// synthetic by construction — NEVER point real traffic at the synthetic
// upstream. The credential itself is never stored, only a SHA-256 fingerprint
// prefix for swap verification.
type InferenceCapture struct {
	ID               int64     `json:"id"`
	AdapterID        string    `json:"adapter_id"`
	GatewayRequestID string    `json:"gateway_request_id"`
	Path             string    `json:"path"`
	Body             string    `json:"body"`
	Truncated        bool      `json:"truncated,omitempty"` // Body was cut at the synthetic upstream's capture byte cap
	AuthFingerprint  string    `json:"auth_fingerprint"`
	Stream           bool      `json:"stream"`
	ReceivedAt       time.Time `json:"received_at"`
}
