package policy

import (
	"sort"
	"time"

	"github.com/jchigg2000-git/air-traffic/internal/envconfig"
	"github.com/jchigg2000-git/air-traffic/internal/model"
	"github.com/jchigg2000-git/air-traffic/internal/store"
)

// RefreshDrift re-reads the effective state of every env_managed surface, compares
// it to declared intent, replaces the drift set in the store, and emits a drift
// observation for each divergence. Deterministic so tests can assert on it.
func RefreshDrift(st *store.Store, ts time.Time) {
	var records []model.DriftRecord
	for _, a := range st.ListAdapters() {
		if !a.Enabled || a.Mode == model.ModeDisabled {
			continue
		}
		for _, c := range a.Capabilities {
			if c.Disposition != model.DispEnvManaged {
				continue
			}
			overridden := overrideHeuristic(a.ID, c.Key)
			platform := platformFor(c.Enforcement)
			art := envconfig.Render(platform, a.ID, nil, c.Enforcement)
			state := envconfig.ReadState(platform, a.ID, art, overridden)
			if !state.DriftDetected {
				continue
			}
			records = append(records, model.DriftRecord{
				Vendor: a.ID, Capability: c.Key, Plane: c.Plane, Surface: c.Disposition,
				Declared: "locked", Actual: state.Source, Severity: "warning",
				Message: state.DriftMessage, DetectedAt: ts,
			})
			emitDriftObs(st, a, c, state, ts)
		}
	}
	records = append(records, gatewayDrift(st, ts)...)
	st.ReplaceDrift(records)
}

// gatewayDrift surfaces proxy_enforced divergence: a capability a gateway was
// enforcing whose heartbeat went stale is an error (enforcement silently
// stopped); a policy that expects PII redaction with no gateway reporting at
// all is a warning (the label is aspirational); and a fresh gateway still
// enforcing a pulled baseline while the control plane has no policy applied is
// a warning (split brain, PIVOT-13 — the two halves disagree about what is in
// force, and a restart of that gateway would drop to a third posture). That
// third posture — a gateway enforcing its built-in default because it holds
// no policy either — is the same warning: the control plane says nothing is
// applied while traffic is still being gated. With a policy applied, a gateway
// still on that built-in default after policyTakeGrace is a warning too
// (PIVOT-13b): its pulls keep failing, so the policy is not what it enforces.
func gatewayDrift(st *store.Store, ts time.Time) []model.DriftRecord {
	expected := false
	pol, revisionSince := st.PolicyRevision()
	if pol != nil {
		if b, ok := BaselineByID(pol.Baseline); ok {
			expected = b.PIIRedaction != "off"
		}
	}
	var splitBrain, notTaking []model.EnforcementReport
	switch {
	case pol == nil:
		splitBrain = enforcingWithoutPolicy(st)
	case pol.Baseline != "":
		// An applied policy with an empty baseline gives the gateway nothing
		// to take: it treats it as none applied and stays on its default by
		// design (internal/gateway/spine_pull.go), so that is not a failing
		// pull. Neither did it raise anything before PIVOT-13b.
		notTaking = notTakingPolicy(st, revisionSince, ts)
	}
	var records []model.DriftRecord
	for _, a := range st.ListAdapters() {
		if !a.Enabled || a.Mode == model.ModeDisabled {
			continue
		}
		for _, c := range a.Capabilities {
			if c.Disposition != model.DispProxyEnforced {
				continue
			}
			_, fresh, everSeen := st.GatewayEnforcement(a.ID, c.Key, model.GatewayStaleAfter)
			if fresh {
				if rep, ok := firstListing(splitBrain, a.ID, c.Key); ok {
					d := model.DriftRecord{
						Vendor: a.ID, Capability: c.Key, Plane: c.Plane, Surface: c.Disposition,
						Declared: "no policy applied", Actual: "gateway enforcing baseline " + rep.PolicyBaseline + " (action " + rep.Action + ")",
						Severity: "warning",
						Message: "control plane has no applied policy but gateway " + rep.GatewayID + " is still enforcing " + c.Key +
							" under previously pulled baseline " + rep.PolicyBaseline + "; a restart of that gateway would fall back to its default action",
						DetectedAt: ts,
					}
					if rep.PolicyBaseline == "" { // ActionDefaulted
						d.Actual = "gateway enforcing its built-in default (action " + rep.Action + ")"
						d.Message = "control plane has no applied policy and gateway " + rep.GatewayID + " holds none either; it is enforcing " +
							c.Key + ", and callers without an app baseline get its built-in default action " + rep.Action +
							", which neither side chose. Apply a policy to set it"
					}
					records = append(records, d)
					emitGatewayDriftObs(st, a, c, "amber", "warning", ts)
				}
				if rep, ok := firstListing(notTaking, a.ID, c.Key); ok {
					records = append(records, model.DriftRecord{
						Vendor: a.ID, Capability: c.Key, Plane: c.Plane, Surface: c.Disposition,
						Declared: "policy applied (baseline " + pol.Baseline + ")",
						Actual:   "gateway enforcing its built-in default (action " + rep.Action + ")",
						Severity: "warning",
						Message: "gateway " + rep.GatewayID + " has not taken the applied policy (baseline " + pol.Baseline +
							") for over " + policyTakeGrace.String() + "; it is enforcing " + c.Key + " with its built-in default action " +
							rep.Action + ", which neither side chose. Its policy pulls are failing: check that gateway's log",
						DetectedAt: ts,
					})
					emitGatewayDriftObs(st, a, c, "amber", "warning", ts)
				}
				continue
			}
			switch {
			case everSeen:
				records = append(records, model.DriftRecord{
					Vendor: a.ID, Capability: c.Key, Plane: c.Plane, Surface: c.Disposition,
					Declared: "proxy_enforced", Actual: "unenforced (gateway stale)", Severity: "error",
					Message:    "gateway enforcement heartbeat for " + c.Key + " went stale; requests are no longer filtered",
					DetectedAt: ts,
				})
				emitGatewayDriftObs(st, a, c, "red", "error", ts)
			case expected && c.Key == "pii_redaction":
				records = append(records, model.DriftRecord{
					Vendor: a.ID, Capability: c.Key, Plane: c.Plane, Surface: c.Disposition,
					Declared: "proxy_enforced (policy intent)", Actual: "no gateway reporting", Severity: "warning",
					Message:    "applied baseline expects PII redaction but no gateway has reported enforcement",
					DetectedAt: ts,
				})
				emitGatewayDriftObs(st, a, c, "amber", "warning", ts)
			}
		}
	}
	return records
}

// enforcingWithoutPolicy returns the fresh heartbeats that still carry a
// pulled policy baseline, or that report their action as the gateway's
// built-in default (ActionDefaulted), sorted by gateway id so drift output is
// stable. A heartbeat with neither has its action pinned by
// GATEWAY_REDACT_ACTION, which does not disagree with a control plane that
// has no policy: the operator chose it in the gateway's config. Freshness uses wall-clock time, matching
// store.GatewayEnforcement, because heartbeats are stamped in real time.
func enforcingWithoutPolicy(st *store.Store) []model.EnforcementReport {
	cutoff := time.Now().UTC().Add(-model.GatewayStaleAfter)
	var out []model.EnforcementReport
	for _, rep := range st.ListGatewayEnforcement() {
		if (rep.PolicyBaseline != "" || rep.ActionDefaulted) && rep.At.After(cutoff) {
			out = append(out, rep)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GatewayID < out[j].GatewayID })
	return out
}

// policyTakeGrace is how long a gateway may report ActionDefaulted while a
// policy is applied before that is drift (PIVOT-13b). A gateway is briefly
// in that state by design: from boot until its first pull, and from a first
// apply until its next pull (GATEWAY_POLICY_PULL_INTERVAL, 15s by default; a
// failed pull retries within 2s), plus up to one heartbeat interval before
// the heartbeat says so. Two minutes is eight default pull intervals.
// CLAUDE-ORIGIN: a gateway configured to pull less often than this can raise
// the warning for up to one interval after a policy is first applied.
const policyTakeGrace = 2 * time.Minute

// notTakingPolicy returns the fresh heartbeats that have reported
// ActionDefaulted for longer than policyTakeGrace, counted from when the
// policy's current revision was FIRST applied if that is later (re-applying
// the same revision does not restart it; store.PolicyRevision), sorted by
// gateway id. Freshness is wall-clock, as in enforcingWithoutPolicy; the
// grace is measured against ts, the time drift is computed for.
func notTakingPolicy(st *store.Store, appliedAt, ts time.Time) []model.EnforcementReport {
	cutoff := time.Now().UTC().Add(-model.GatewayStaleAfter)
	var out []model.EnforcementReport
	for _, rep := range st.ListGatewayEnforcement() {
		if !rep.ActionDefaulted || !rep.At.After(cutoff) {
			continue
		}
		since, ok := st.GatewayDefaultedSince(rep.GatewayID)
		if !ok {
			continue
		}
		if appliedAt.After(since) {
			since = appliedAt
		}
		if ts.Sub(since) > policyTakeGrace {
			out = append(out, rep)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GatewayID < out[j].GatewayID })
	return out
}

// firstListing returns the first report whose vendor list names capability.
func firstListing(reps []model.EnforcementReport, vendor, capability string) (model.EnforcementReport, bool) {
	for _, rep := range reps {
		for _, k := range rep.Vendors[vendor] {
			if k == capability {
				return rep, true
			}
		}
	}
	return model.EnforcementReport{}, false
}

func emitGatewayDriftObs(st *store.Store, a model.Adapter, c model.Capability, status, severity string, ts time.Time) {
	obs := model.Obs("state", c.Key+"_gateway_drift", 0, "bool", status, severity, c.Plane, a.ID, c.Disposition,
		map[string]any{"source": "gateway_heartbeat"}, "gateway", "")
	body := model.BuildBatch(a, ts, time.Minute, []any{obs}, nil)
	st.AddObservation(model.ObservationRecord{
		ReceivedAt: ts, Contract: model.ObservationContract, ConnectorType: "ai-vendor",
		ConnectorInstance: a.ID, Complete: true, ObservationCount: 1, ErrorCount: 0, Body: body,
	})
}

// overrideHeuristic is a stable pseudo-random selector so drift is deterministic.
func overrideHeuristic(adapterID, capKey string) bool {
	h := 0
	for _, r := range adapterID + "|" + capKey {
		h = h*31 + int(r)
	}
	if h < 0 {
		h = -h
	}
	return h%5 == 0
}

func platformFor(enf model.Enforcement) string {
	switch enf {
	case model.EnforcementServerSide:
		return "github"
	case model.EnforcementMDMLocked:
		return "claude_code"
	default:
		return "cursor"
	}
}

func emitDriftObs(st *store.Store, a model.Adapter, c model.Capability, state model.EnvState, ts time.Time) {
	obs := model.Obs("state", c.Key+"_drift", 0, "bool", "amber", "warning", c.Plane, a.ID, c.Disposition,
		map[string]any{"source": state.Source, "enforcement": string(c.Enforcement)}, "env_managed", "")
	body := model.BuildBatch(a, ts, time.Minute, []any{obs}, nil)
	st.AddObservation(model.ObservationRecord{
		ReceivedAt: ts, Contract: model.ObservationContract, ConnectorType: "ai-vendor",
		ConnectorInstance: a.ID, Complete: true, ObservationCount: 1, ErrorCount: 0, Body: body,
	})
}
