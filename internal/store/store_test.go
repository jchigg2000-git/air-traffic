package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/jchigg2000-git/air-traffic/internal/model"
)

func TestNew_SeedsCatalog(t *testing.T) {
	s := New()
	if got := len(s.ListAdapters()); got < 16 {
		t.Fatalf("expected >=16 seeded adapters, got %d", got)
	}
	if _, ok := s.GetAdapter("openai"); !ok {
		t.Error("expected openai adapter seeded")
	}
}

func TestPatchAdapter(t *testing.T) {
	s := New()
	proxy := model.ModeProxy
	a, err := s.PatchAdapter("openai", model.AdapterPatch{Mode: &proxy})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if a.Mode != model.ModeProxy {
		t.Errorf("mode not applied: %s", a.Mode)
	}
	bad := model.Mode("nonsense")
	if _, err := s.PatchAdapter("openai", model.AdapterPatch{Mode: &bad}); err != ErrInvalid {
		t.Errorf("expected ErrInvalid for bad mode, got %v", err)
	}
	if _, err := s.PatchAdapter("ghost", model.AdapterPatch{}); err != ErrNotFound {
		t.Errorf("expected ErrNotFound, got %v", err)
	}
}

func TestRingBufferEviction(t *testing.T) {
	s := New()
	for i := 0; i < ringMax+25; i++ {
		s.RecordCall(model.CallRecord{AdapterID: "openai", Method: "GET", Path: "/x"})
	}
	if got := len(s.ListCalls("openai", ringMax+100)); got != ringMax {
		t.Errorf("expected calls capped at %d, got %d", ringMax, got)
	}
}

func TestCredentials(t *testing.T) {
	s := New()
	c := s.AddCredential(model.Credential{Name: "vault-openai", SecretRef: "vault://kv/openai"})
	if c.ID == "" {
		t.Error("expected generated credential id")
	}
	if len(s.ListCredentials()) != 1 {
		t.Error("expected one credential")
	}
}

func TestObservationsAndDrift(t *testing.T) {
	s := New()
	s.AddObservation(model.ObservationRecord{ConnectorInstance: "openai", Contract: model.ObservationContract})
	if len(s.ListObservations(10)) != 1 {
		t.Error("expected one observation")
	}
	s.ReplaceDrift([]model.DriftRecord{{Vendor: "openai", Capability: "mcp_allow_deny"}})
	if len(s.ListDrift()) != 1 {
		t.Error("expected one drift record")
	}
}

// A spine-key holder can mint gateway IDs at will; the heartbeat map must not
// grow without bound, and the real gateway's stable ID must never be locked
// out by a flood of forged ones.
// The defaulted clock runs across an unbroken run of defaulted heartbeats,
// stops when one is not, and starts over after a gap long enough to call the
// gateway stale (it came back as a new boot). Evicting a gateway drops it.
func TestGatewayDefaultedSince(t *testing.T) {
	s := New()
	t0 := time.Now().UTC().Add(-time.Hour)
	beat := func(id string, at time.Time, defaulted bool) {
		s.SetGatewayEnforcement(model.EnforcementReport{GatewayID: id, At: at, ActionDefaulted: defaulted})
	}
	beat("gw", t0, true)
	beat("gw", t0.Add(15*time.Second), true)
	if since, ok := s.GatewayDefaultedSince("gw"); !ok || !since.Equal(t0) {
		t.Errorf("unbroken run: since %v, %v; want %v", since, ok, t0)
	}
	gap := t0.Add(15*time.Second + model.GatewayStaleAfter + time.Second)
	beat("gw", gap, true)
	if since, _ := s.GatewayDefaultedSince("gw"); !since.Equal(gap) {
		t.Errorf("after a stale gap: since %v, want %v", since, gap)
	}
	beat("gw", gap.Add(15*time.Second), false)
	if _, ok := s.GatewayDefaultedSince("gw"); ok {
		t.Error("a heartbeat that is not defaulted did not stop the clock")
	}
	beat("gw", gap.Add(30*time.Second), true)
	if since, _ := s.GatewayDefaultedSince("gw"); !since.Equal(gap.Add(30 * time.Second)) {
		t.Errorf("a new defaulted run: since %v", since)
	}

	for i := 0; i < maxGatewayEnforce; i++ {
		beat(fmt.Sprintf("other-%d", i), time.Now().UTC(), true)
	}
	if _, ok := s.GatewayDefaultedSince("gw"); ok {
		t.Error("an evicted gateway kept its defaulted clock")
	}
}

func TestSetGatewayEnforcementEvictsOldestWhenFull(t *testing.T) {
	s := New()
	base := time.Now().UTC().Add(-time.Hour)
	s.SetGatewayEnforcement(model.EnforcementReport{GatewayID: "gw@real", BaseURL: "http://127.0.0.1:8125", At: base})
	for i := 0; i < maxGatewayEnforce*2; i++ {
		s.SetGatewayEnforcement(model.EnforcementReport{
			GatewayID: fmt.Sprintf("forged-%d", i), BaseURL: "http://attacker:9",
			At: base.Add(time.Duration(i+1) * time.Second),
		})
	}
	// The real gateway keeps updating in place, so it always has a slot.
	s.SetGatewayEnforcement(model.EnforcementReport{GatewayID: "gw@real", BaseURL: "http://127.0.0.1:8125"})
	reps := s.ListGatewayEnforcement()
	if len(reps) != maxGatewayEnforce {
		t.Fatalf("heartbeat map holds %d, want %d", len(reps), maxGatewayEnforce)
	}
	found := false
	for _, r := range reps {
		if r.GatewayID == "gw@real" {
			found = true
		}
	}
	if !found {
		t.Fatal("real gateway evicted by forged heartbeats")
	}
}
