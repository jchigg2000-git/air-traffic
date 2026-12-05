package policy

import (
	"strings"
	"testing"
	"time"

	"github.com/jchigg2000-git/air-traffic/internal/model"
	"github.com/jchigg2000-git/air-traffic/internal/store"
)

func pickRow(rep model.CoverageReport, vendor, capability string) (model.CoverageRow, bool) {
	for _, row := range rep.Rows {
		if row.Vendor == vendor && row.Capability == capability {
			return row, true
		}
	}
	return model.CoverageRow{}, false
}

// The honesty flip: proxy_enforced classifies as applied_proxy only while a
// fresh heartbeat lists the capability; otherwise it stays proxy_needed.
func TestApplyFlipsProxyEnforcedOnFreshHeartbeat(t *testing.T) {
	st := store.New()

	rep := Apply(st, model.Policy{Baseline: "healthcare"})
	row, ok := pickRow(rep, "anthropic", "pii_redaction")
	if !ok {
		t.Fatal("anthropic pii_redaction row missing")
	}
	if row.Outcome != "proxy_needed" {
		t.Errorf("without heartbeat outcome = %q, want proxy_needed", row.Outcome)
	}

	st.SetGatewayEnforcement(model.EnforcementReport{
		GatewayID: "gw@test", Vendors: map[string][]string{"anthropic": {"pii_redaction"}},
	})
	rep = Apply(st, model.Policy{Baseline: "healthcare"})
	row, _ = pickRow(rep, "anthropic", "pii_redaction")
	if row.Outcome != "applied_proxy" || row.Signal.Code != "success" {
		t.Errorf("with heartbeat outcome = %q signal %+v, want applied_proxy/success", row.Outcome, row.Signal)
	}

	// Other proxy_enforced capabilities the gateway does NOT enforce stay honest.
	row, _ = pickRow(rep, "anthropic", "hard_spend_cap")
	if row.Outcome != "proxy_needed" {
		t.Errorf("hard_spend_cap outcome = %q, want proxy_needed (gateway never claimed it)", row.Outcome)
	}
}

func TestGatewayDriftOnStaleHeartbeat(t *testing.T) {
	st := store.New()
	Apply(st, model.Policy{Baseline: "healthcare"})

	// Enforcement seen, then gone stale.
	st.SetGatewayEnforcement(model.EnforcementReport{
		GatewayID: "gw@test", Vendors: map[string][]string{"anthropic": {"pii_redaction"}},
		At: time.Now().UTC().Add(-10 * time.Minute),
	})
	RefreshDrift(st, time.Now().UTC())

	foundStale := false
	for _, d := range st.ListDrift() {
		if d.Vendor == "anthropic" && d.Capability == "pii_redaction" && d.Severity == "error" {
			foundStale = true
			if d.Actual != "unenforced (gateway stale)" {
				t.Errorf("actual = %q", d.Actual)
			}
		}
	}
	if !foundStale {
		t.Error("stale gateway heartbeat did not raise error-severity drift")
	}
}

func TestGatewayDriftWarnsWhenPolicyExpectsGateway(t *testing.T) {
	st := store.New()
	Apply(st, model.Policy{Baseline: "healthcare"}) // pii_redaction on+phi, no gateway at all
	RefreshDrift(st, time.Now().UTC())

	found := false
	for _, d := range st.ListDrift() {
		if d.Vendor == "anthropic" && d.Capability == "pii_redaction" && d.Severity == "warning" {
			found = true
		}
	}
	if !found {
		t.Error("policy expecting PII redaction with no gateway should warn")
	}
}

func TestNoGatewayDriftUnderGeneralSaaS(t *testing.T) {
	st := store.New()
	Apply(st, model.Policy{Baseline: "general_saas"}) // pii_redaction off
	RefreshDrift(st, time.Now().UTC())
	for _, d := range st.ListDrift() {
		if d.Capability == "pii_redaction" {
			t.Errorf("general_saas should not raise pii_redaction drift: %+v", d)
		}
	}
}

// splitBrainDrift returns the PIVOT-13 records: the control plane has no policy
// while a gateway still enforces one it pulled earlier.
func splitBrainDrift(st *store.Store) []model.DriftRecord {
	var out []model.DriftRecord
	for _, d := range st.ListDrift() {
		if d.Surface == model.DispProxyEnforced && d.Declared == "no policy applied" {
			out = append(out, d)
		}
	}
	return out
}

func enforcingHeartbeat(baseline string, at time.Time) model.EnforcementReport {
	return model.EnforcementReport{
		GatewayID: "gw@test", Action: "block", PolicyBaseline: baseline, At: at,
		Vendors: map[string][]string{"anthropic": {"pii_redaction"}},
	}
}

func TestGatewayDriftWarnsOnSplitBrain(t *testing.T) {
	st := store.New() // no policy applied
	st.SetGatewayEnforcement(enforcingHeartbeat("healthcare", time.Now().UTC()))
	RefreshDrift(st, time.Now().UTC())

	got := splitBrainDrift(st)
	if len(got) != 1 {
		t.Fatalf("split-brain records = %+v, want exactly one", got)
	}
	d := got[0]
	if d.Vendor != "anthropic" || d.Capability != "pii_redaction" || d.Severity != "warning" {
		t.Errorf("record = %+v, want anthropic/pii_redaction warning", d)
	}
}

func TestNoSplitBrainDriftWhenGatewayHasNoPulledBaseline(t *testing.T) {
	st := store.New()
	// Action pinned by GATEWAY_REDACT_ACTION: the heartbeat carries no baseline.
	st.SetGatewayEnforcement(enforcingHeartbeat("", time.Now().UTC()))
	RefreshDrift(st, time.Now().UTC())
	if got := splitBrainDrift(st); len(got) != 0 {
		t.Errorf("pinned gateway raised split-brain drift: %+v", got)
	}
}

// PIVOT-13's restart leg: a gateway that holds no policy either is enforcing
// its built-in default, which the control plane, saying nothing is applied,
// cannot see. The heartbeat says so, and that is the same disagreement.
func TestGatewayDriftWarnsWhenGatewayEnforcesItsDefault(t *testing.T) {
	st := store.New() // no policy applied
	rep := enforcingHeartbeat("", time.Now().UTC())
	rep.Action, rep.ActionDefaulted = "mask", true
	st.SetGatewayEnforcement(rep)
	RefreshDrift(st, time.Now().UTC())

	got := splitBrainDrift(st)
	if len(got) != 1 {
		t.Fatalf("split-brain records = %+v, want exactly one", got)
	}
	if d := got[0]; d.Severity != "warning" || d.Actual != "gateway enforcing its built-in default (action mask)" ||
		!strings.Contains(d.Message, "neither side chose") {
		t.Errorf("record = %+v", d)
	}

	// Once a policy is applied the gateway pulls it; until then the control
	// plane already expects enforcement, so no split brain is raised.
	Apply(st, model.Policy{Baseline: "healthcare"})
	RefreshDrift(st, time.Now().UTC())
	if got := splitBrainDrift(st); len(got) != 0 {
		t.Errorf("defaulted gateway raised split-brain drift with a policy applied: %+v", got)
	}
}

// notTakingDrift returns the PIVOT-13b records: a policy is applied and a
// gateway is still on its built-in default.
func notTakingDrift(st *store.Store) []model.DriftRecord {
	var out []model.DriftRecord
	for _, d := range st.ListDrift() {
		if d.Surface == model.DispProxyEnforced && strings.HasPrefix(d.Declared, "policy applied") {
			out = append(out, d)
		}
	}
	return out
}

// defaultedHeartbeats sends a defaulted gateway's heartbeats every 15s over
// the span ending at end.
func defaultedHeartbeats(st *store.Store, span time.Duration, end time.Time) {
	for at := end.Add(-span); !at.After(end); at = at.Add(15 * time.Second) {
		rep := enforcingHeartbeat("", at)
		rep.Action, rep.ActionDefaulted = "mask", true
		st.SetGatewayEnforcement(rep)
	}
}

// The regression test for PIVOT-13b. A policy is applied, and a gateway
// whose pulls keep failing (a baseline it cannot find, say) stays on its
// built-in mask. Once that has lasted past the grace, it is drift; inside the
// grace — a boot, or the first pull after an apply — it is not.
func TestGatewayDriftWarnsWhenGatewayNeverTakesThePolicy(t *testing.T) {
	st := store.New()
	Apply(st, model.Policy{Baseline: "healthcare"})
	now := time.Now().UTC()
	defaultedHeartbeats(st, time.Minute, now)

	RefreshDrift(st, now.Add(30*time.Second))
	if got := notTakingDrift(st); len(got) != 0 {
		t.Fatalf("inside the grace: %+v", got)
	}

	RefreshDrift(st, now.Add(policyTakeGrace+time.Second))
	got := notTakingDrift(st)
	if len(got) != 1 {
		t.Fatalf("past the grace: records = %+v, want exactly one", got)
	}
	if d := got[0]; d.Vendor != "anthropic" || d.Capability != "pii_redaction" || d.Severity != "warning" ||
		d.Declared != "policy applied (baseline healthcare)" || !strings.Contains(d.Message, "gw@test") {
		t.Errorf("record = %+v", d)
	}
	if got := splitBrainDrift(st); len(got) != 0 {
		t.Errorf("a policy is applied, so this is not split brain: %+v", got)
	}

	// The gateway takes the policy: the warning goes, and a later defaulted
	// run (a restart) starts its own clock.
	st.SetGatewayEnforcement(enforcingHeartbeat("healthcare", now))
	RefreshDrift(st, now.Add(policyTakeGrace+time.Second))
	if got := notTakingDrift(st); len(got) != 0 {
		t.Errorf("after the policy was taken: %+v", got)
	}
	defaultedHeartbeats(st, 0, now)
	RefreshDrift(st, now.Add(policyTakeGrace-time.Second))
	if got := notTakingDrift(st); len(got) != 0 {
		t.Errorf("a fresh defaulted run inside its grace: %+v", got)
	}
}

// The grace counts from the later of the defaulted run's start and the
// apply: a gateway that held no policy because none was applied gets a full
// grace to pull the one just applied.
func TestNotTakingPolicyCountsFromTheApply(t *testing.T) {
	st := store.New()
	now := time.Now().UTC()
	defaultedHeartbeats(st, 10*time.Minute, now)
	Apply(st, model.Policy{Baseline: "healthcare"}) // applied now, ten minutes into the run
	if got := notTakingPolicy(st, st.GetPolicy().AppliedAt, now.Add(time.Minute)); len(got) != 0 {
		t.Errorf("one minute after the apply: %+v", got)
	}
	if got := notTakingPolicy(st, st.GetPolicy().AppliedAt, now.Add(policyTakeGrace+time.Minute)); len(got) != 1 {
		t.Errorf("past the grace after the apply: %+v", got)
	}
}

// A policy applied with an empty baseline is one the gateway treats as "none
// applied" (spine_pull.go): it stays on its built-in default by design, and
// its pulls are not failing. That must not raise the not-taking warning; a
// non-empty baseline applied afterwards still must, once its grace passes.
func TestNotTakingIgnoresAnEmptyBaseline(t *testing.T) {
	st := store.New()
	now := time.Now().UTC()
	clock := now
	st.SetNow(func() time.Time { return clock })
	Apply(st, model.Policy{Baseline: ""})
	defaultedHeartbeats(st, 10*time.Minute, now)
	RefreshDrift(st, now.Add(policyTakeGrace+time.Minute))
	if got := notTakingDrift(st); len(got) != 0 {
		t.Fatalf("empty baseline applied, gateway defaulted by design: %+v", got)
	}

	Apply(st, model.Policy{Baseline: "healthcare"})
	RefreshDrift(st, now.Add(policyTakeGrace+time.Second))
	if got := notTakingDrift(st); len(got) != 1 {
		t.Errorf("non-empty baseline not taken past its grace: %+v, want one", got)
	}
}

// The grace runs from the FIRST apply of the revision the gateway has not
// taken. A control plane that re-applies the same policy more often than the
// grace must not keep restarting it; a different revision does restart it.
func TestNotTakingGraceSurvivesReapplyingTheSameRevision(t *testing.T) {
	st := store.New()
	now := time.Now().UTC()
	clock := now
	st.SetNow(func() time.Time { return clock })
	pol := model.Policy{Baseline: "healthcare", Vendors: map[string]map[string]any{"anthropic": {"zdr_attested": true}}}
	Apply(st, pol)
	defaultedHeartbeats(st, time.Minute, now)
	for _, step := range []time.Duration{90 * time.Second, 3 * time.Minute} {
		clock = now.Add(step)
		Apply(st, pol) // the same revision, re-applied on a 90s timer
	}
	RefreshDrift(st, now.Add(policyTakeGrace+time.Second))
	if got := notTakingDrift(st); len(got) != 1 {
		t.Fatalf("re-applying the same revision hid the warning: %+v, want one", got)
	}

	// A different revision gets a full grace from its own apply.
	clock = now.Add(3 * time.Minute)
	Apply(st, model.Policy{Baseline: "fintech"})
	RefreshDrift(st, clock.Add(time.Minute))
	if got := notTakingDrift(st); len(got) != 0 {
		t.Errorf("a new revision inside its grace: %+v", got)
	}
	RefreshDrift(st, clock.Add(policyTakeGrace+time.Second))
	if got := notTakingDrift(st); len(got) != 1 {
		t.Errorf("a new revision past its grace: %+v, want one", got)
	}
}

func TestNoSplitBrainDriftWhenPolicyApplied(t *testing.T) {
	st := store.New()
	Apply(st, model.Policy{Baseline: "healthcare"})
	st.SetGatewayEnforcement(enforcingHeartbeat("healthcare", time.Now().UTC()))
	RefreshDrift(st, time.Now().UTC())
	if got := splitBrainDrift(st); len(got) != 0 {
		t.Errorf("applied policy raised split-brain drift: %+v", got)
	}
}

func TestNoSplitBrainDriftOnStaleHeartbeat(t *testing.T) {
	st := store.New()
	st.SetGatewayEnforcement(enforcingHeartbeat("healthcare", time.Now().UTC().Add(-10*time.Minute)))
	RefreshDrift(st, time.Now().UTC())
	if got := splitBrainDrift(st); len(got) != 0 {
		t.Errorf("stale heartbeat raised split-brain drift: %+v", got)
	}
}
