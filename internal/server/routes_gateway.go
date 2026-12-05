package server

// Gateway ingest + config surfaces. Ingest is metadata-only by construction:
// the shared report types carry offsets/types/counts and the strict decoder
// (DisallowUnknownFields) rejects any payload smuggling a value field.

import (
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/jchigg2000-git/air-traffic/internal/model"
)

func (s *Server) handleGatewayLeaks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "use POST")
		return
	}
	var body struct {
		Reports []model.GatewayRequestReport `json:"reports"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid reports: "+err.Error())
		return
	}
	if len(body.Reports) == 0 {
		writeError(w, http.StatusBadRequest, "reports is empty")
		return
	}
	if len(body.Reports) > 1000 {
		writeError(w, http.StatusBadRequest, "max 1000 reports per push")
		return
	}
	for i := range body.Reports {
		body.Reports[i].Clamp()
	}
	s.store.AddGatewayReports(body.Reports)

	// Blocks, leaks, and fail-mode trips surface on the Audit screen; routine
	// mask/pass traffic stays in the report ring (the harness's join source)
	// so a 2000-request run doesn't drown the audit stream.
	for _, rep := range body.Reports {
		if rep.Action == "block" || rep.FailModeTripped {
			s.store.AddAudit(model.AuditEvent{
				Actor: "air-traffic:gateway", Action: "gateway." + rep.Action,
				Resource: rep.Route, Plane: model.PlaneDataPolicy, Vendor: rep.Route,
				ControlSurface: model.DispProxyEnforced,
				After: map[string]any{
					"redaction_count":   len(rep.Redactions),
					"fail_mode_tripped": rep.FailModeTripped,
					"stream":            rep.Stream,
				},
				RequestID: rep.RequestID,
			})
		}
		// A refused reply is its own event: the request may have been clean
		// (Action "pass") and still ended with the caller getting nothing.
		if rep.ResponseAction == "block" {
			s.store.AddAudit(model.AuditEvent{
				Actor: "air-traffic:gateway", Action: "gateway.response_block",
				Resource: rep.Route, Plane: model.PlaneDataPolicy, Vendor: rep.Route,
				ControlSurface: model.DispProxyEnforced,
				After: map[string]any{
					"redaction_count": len(rep.ResponseRedactions),
					"stream":          rep.Stream,
				},
				RequestID: rep.RequestID,
			})
		}
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"accepted": len(body.Reports)})
}

// maxGatewayIDLen bounds the map key a heartbeat can create in the store.
const maxGatewayIDLen = 128

func (s *Server) handleGatewayEnforcement(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "use POST")
		return
	}
	var rep model.EnforcementReport
	if err := decodeJSON(r, &rep); err != nil {
		writeError(w, http.StatusBadRequest, "invalid report: "+err.Error())
		return
	}
	if rep.GatewayID == "" {
		writeError(w, http.StatusBadRequest, "gateway_id is required")
		return
	}
	if len(rep.GatewayID) > maxGatewayIDLen {
		writeError(w, http.StatusBadRequest, "gateway_id too long")
		return
	}
	// The harness sends the gateway client key and every prompt body to
	// whatever base_url the freshest heartbeat names, so the field is
	// validated rather than trusted: absolute http(s), a host, no userinfo.
	// (AIRTRAFFIC_GATEWAY_URL pins the target outright; see harness.SetGatewayURL.)
	if u, err := url.Parse(rep.BaseURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		writeError(w, http.StatusBadRequest, "base_url must be an absolute http(s) URL without userinfo")
		return
	}
	rep.At = time.Now().UTC()
	s.store.SetGatewayEnforcement(rep)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleGatewayPatterns(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "use GET")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pack": s.store.GetPatternPack()})
}

// maxGatewayRequestPage bounds one page of the traffic feed. The ring itself
// holds more; a caller that wants everything pages for it.
const maxGatewayRequestPage = 1000

// handleGatewayRequests is the per-request traffic feed: what actually went
// through the proxy, newest first. Until this existed the reports the gateway
// pushed were only ever read by the harness scorer, so real application
// traffic left no visible trace anywhere in the UI.
//
// Metadata only, by construction — the reports carry redaction types, field
// paths, offsets and counts, never a redacted value. There is deliberately no
// cost field: the gateway reports the tokens the vendor billed and stops
// there (docs/plans/TODO-gateway-deferred.md).
func (s *Server) handleGatewayRequests(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "use GET")
		return
	}
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		limit = min(n, maxGatewayRequestPage)
	}
	reports := s.store.ListGatewayReports(limit)
	if reports == nil {
		reports = []model.GatewayRequestReport{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"requests": reports,
		"limit":    limit,
	})
}

// handleGatewayStatus is the UI's gateway liveness view — the browser never
// talks to the gateway port directly.
func (s *Server) handleGatewayStatus(w http.ResponseWriter, r *http.Request) {
	type gatewayStatus struct {
		GatewayID string `json:"gateway_id"`
		BaseURL   string `json:"base_url"`
		Action    string `json:"action"`
		// Detectors is the chain the gateway reports it is running — reported,
		// not assumed. A heartbeat from an older build carries none, and the UI
		// says so rather than defaulting to the regex floor.
		Detectors []string            `json:"detectors,omitempty"`
		Vendors   map[string][]string `json:"vendors"`
		// The pulled state behind Action, as the gateway reported it. Absent
		// from an older gateway's heartbeat; see model.EnforcementReport.
		PolicyBaseline  string `json:"policy_baseline,omitempty"`
		ActionDefaulted bool   `json:"action_defaulted,omitempty"`
		PackVersion     *int   `json:"pack_version,omitempty"`
		KeystoreVersion *int   `json:"keystore_version,omitempty"`
		DetectorRan     *bool  `json:"detector_ran,omitempty"`
		// Whether this gateway scans replies, and the streaming window it
		// holds to do it — as reported. Absent means replies are relayed
		// untouched (or the gateway predates the guard).
		ResponseGuard         bool      `json:"response_guard,omitempty"`
		ResponseHoldbackBytes int       `json:"response_holdback_bytes,omitempty"`
		LastSeen              time.Time `json:"last_seen"`
		Fresh                 bool      `json:"fresh"`
	}
	cutoff := time.Now().UTC().Add(-model.GatewayStaleAfter)
	out := []gatewayStatus{}
	for _, rep := range s.store.ListGatewayEnforcement() {
		out = append(out, gatewayStatus{
			GatewayID: rep.GatewayID, BaseURL: rep.BaseURL, Action: rep.Action,
			Detectors:      rep.Detectors,
			Vendors:        rep.Vendors,
			PolicyBaseline: rep.PolicyBaseline, ActionDefaulted: rep.ActionDefaulted, PackVersion: rep.PackVersion,
			KeystoreVersion: rep.KeystoreVersion, DetectorRan: rep.DetectorRan,
			ResponseGuard: rep.ResponseGuard, ResponseHoldbackBytes: rep.ResponseHoldbackBytes,
			LastSeen: rep.At, Fresh: rep.At.After(cutoff),
		})
	}
	// The auth posture is reported, not assumed: the honesty model applies to
	// our own control surface too — a viewer should be able to see that the
	// spine is loopback-gated or running an unrotated dev key.
	// A keystore that has silently stopped persisting looks healthy right up
	// until a restart drops every issued key, so its durability is reported
	// alongside the auth posture rather than left to be discovered.
	keystoreErr := ""
	if err := s.store.KeystorePersistError(); err != nil {
		keystoreErr = err.Error()
	}
	// Same reasoning for the applied policy: an apply that succeeded in memory
	// but failed to reach disk looks identical to one that worked, until the
	// restart that loses it.
	policyErr := ""
	if err := s.store.PolicyPersistError(); err != nil {
		policyErr = err.Error()
	}
	// And the pattern pack, whose failure mode is the same shape: the approved
	// rules are live in memory and on every gateway, and gone at the next
	// restart. Empty when no harness is attached — there is then nothing that
	// persists packs to fail.
	patternErr := ""
	if s.harness != nil {
		if err := s.harness.PatternPersistError(); err != nil {
			patternErr = err.Error()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"gateways":             out,
		"pattern_pack_version": s.store.GetPatternPack().Version,
		"pattern_error":        patternErr,
		"spine_auth":           s.spineAuthMode(),
		"spine_key_unrotated":  devSpineKeys[s.spineKey],
		"admin_auth":           s.adminAuthMode(),
		"keystore_version":     s.store.KeySnapshot().Version,
		"keystore_error":       keystoreErr,
		"policy_error":         policyErr,
		"drift_status":         s.driftStatus(),
	})
}
