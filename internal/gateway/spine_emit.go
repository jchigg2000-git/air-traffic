package gateway

// The upward half of the spine contract (build plan §4.2): observations and
// request reports push to the control plane, enforcement heartbeats announce
// what this gateway actually enforces. Fire-and-forget with re-queue — a down
// control plane never blocks the data plane.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"time"

	"github.com/jchigg2000-git/air-traffic/internal/model"
)

// RunSpine drives the push loops until ctx is cancelled. A failed heartbeat
// retries on a short fuse instead of waiting a full interval — at boot the
// control plane may come up seconds after the gateway, and proxy_enforced
// should flip as soon as it does.
func (s *Server) RunSpine(ctx context.Context) {
	obsT := time.NewTicker(s.cfg.ObsPushInterval)
	defer obsT.Stop()
	hb := time.NewTimer(0) // announce immediately
	defer hb.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-obsT.C:
			s.pushObservations(ctx)
			s.pushReports(ctx)
		case <-hb.C:
			delay := model.GatewayHeartbeatInterval
			if err := s.pushHeartbeat(ctx); err != nil {
				delay = 2 * time.Second
			}
			hb.Reset(delay)
		}
	}
}

func (s *Server) gatewayID() string { return "gw@" + s.cfg.ListenAddr }

func (s *Server) pushObservations(ctx context.Context) {
	snaps := s.metrics.drain()
	if len(snaps) == 0 {
		return
	}
	routes := make([]string, 0, len(snaps))
	for route := range snaps {
		routes = append(routes, route)
	}
	sort.Strings(routes)
	var obs []any
	for _, route := range routes {
		obs = append(obs, routeObservations(route, snaps[route])...)
	}
	batch := map[string]any{
		"contract": model.ObservationContract,
		"batch_id": model.NewUUID(),
		"connector": map[string]any{
			"type":        "gateway",
			"instance":    s.gatewayID(),
			"api_version": "gateway/v0",
		},
		"collected_at": time.Now().UTC().Format(time.RFC3339),
		"window": map[string]any{
			"from": time.Now().Add(-s.cfg.ObsPushInterval).UTC().Format(time.RFC3339),
			"to":   time.Now().UTC().Format(time.RFC3339),
		},
		"cursor":       map[string]any{"input": nil, "output": nil},
		"complete":     true,
		"observations": obs,
		"errors":       []any{},
	}
	if err := s.postJSON(ctx, "/api/observations", batch); err != nil {
		s.log.Warn("observation push failed", "error", err)
	}
}

// routeObservations shapes one route's window into observations. Every entry
// carries the route as both its vendor and a route dimension: the route is the
// label the per-request feed uses, and it is the only attribution this
// process can honestly make (see routeMetrics).
func routeObservations(route string, snap metricsSnapshot) []any {
	dims := func() map[string]any { return map[string]any{"route": route} }
	obs := []any{gwObs(route, "gw_auth_failures", snap.AuthFailures, "count", dims())}
	// A window that saw only refused callers carries the auth count alone:
	// rates and percentiles over zero requests would read as a measured 0.
	if snap.Requests > 0 {
		obs = append(obs,
			gwObs(route, "gw_requests", snap.Requests, "count", dims()),
			gwObs(route, "gw_block_rate", ratio(snap.Blocked, snap.Requests), "ratio", dims()),
			gwObs(route, "gw_masked", snap.Masked, "count", dims()),
			gwObs(route, "gw_fail_mode_trips", snap.FailTrips, "count", dims()),
			gwObs(route, "gw_errors", snap.Errors, "count", dims()),
			gwObs(route, "gw_error_rate", ratio(snap.Errors, snap.Requests), "ratio", dims()),
			gwObs(route, "gw_added_latency_ms_p50", snap.AddedP50, "ms", dims()),
			gwObs(route, "gw_added_latency_ms_p95", snap.AddedP95, "ms", dims()),
			gwObs(route, "gw_added_latency_ms_p99", snap.AddedP99, "ms", dims()),
			gwObs(route, "gw_latency_ms_p95", snap.TotalP95, "ms", dims()),
			gwObs(route, "tokens_in", snap.TokensIn, "tokens", dims()),
			gwObs(route, "tokens_out", snap.TokensOut, "tokens", dims()),
		)
	}
	for typ, n := range snap.RedactionsByType {
		d := dims()
		d["pii_type"] = typ
		obs = append(obs, gwObs(route, "gw_redactions", n, "count", d))
	}
	// Emitted only by a gateway running the response guard, and only for a
	// window in which it found something.
	for typ, n := range snap.ResponseByType {
		d := dims()
		d["pii_type"] = typ
		obs = append(obs, gwObs(route, "gw_response_redactions", n, "count", d))
	}
	return obs
}

// gwObs shapes one observation entry. vendor is the serving route.
func gwObs(vendor, name string, value any, unit string, extraDims map[string]any) any {
	return model.Obs("metric", name, value, unit, "green", "info",
		model.PlaneObservability, vendor, model.DispProxyEnforced, extraDims, "gateway", "")
}

func ratio(num, den int64) float64 {
	if den == 0 {
		return 0
	}
	return float64(num) / float64(den)
}

func (s *Server) pushReports(ctx context.Context) {
	reports := s.audits.drain()
	if len(reports) == 0 {
		return
	}
	for start := 0; start < len(reports); start += 1000 {
		end := min(start+1000, len(reports))
		chunk := reports[start:end]
		err := s.postJSON(ctx, "/api/gateway/leaks", map[string]any{"reports": chunk})
		if err == nil {
			continue
		}
		var se *spineStatusError
		if errors.As(err, &se) && se.unacceptable() {
			// Requeueing a chunk the control plane will never accept would
			// pin it at the head of the ring forever and drop every newer
			// report behind it. Lose this chunk, loudly, and keep going.
			s.log.Error("report chunk rejected by control plane; dropping", "error", err, "count", len(chunk))
			continue
		}
		s.log.Warn("report push failed; requeueing", "error", err, "count", len(reports)-start)
		s.audits.requeue(reports[start:])
		return
	}
}

// spineStatusError is a non-2xx answer from the control plane, kept typed so
// pushReports can tell "this payload will never be accepted" from "try later".
type spineStatusError struct {
	path string
	code int
}

func (e *spineStatusError) Error() string { return fmt.Sprintf("%s returned %d", e.path, e.code) }

// unacceptable reports whether a retry of the same body can never succeed:
// the control plane rejected the payload itself (malformed or over its 2 MB
// decoder cap), not the caller or the moment. 401/403 (key rotation in
// progress) and 404 (older control plane) still requeue and flush later.
func (e *spineStatusError) unacceptable() bool {
	return e.code == http.StatusBadRequest || e.code == http.StatusRequestEntityTooLarge
}

func (s *Server) pushHeartbeat(ctx context.Context) error {
	// The default posture — what a caller with no app-scoped baseline gets.
	action, _ := s.actionFor(principal{})
	vendors := map[string][]string{}
	// detect-only is monitoring, not enforcement — the honesty model demands
	// the heartbeat only claim capabilities that actually gate traffic. Since
	// baselines can now be scoped per app, the default action is no longer the
	// whole story: one app on monitor-only means this gateway is not enforcing
	// for everyone, and claiming otherwise would overstate coverage.
	//
	// A claim also needs a route behind it: a gateway configured with only an
	// OpenAI-compatible upstream answers every /v1/messages with a 502, and
	// announcing anthropic redaction would flip that capability to
	// applied_proxy while nothing of the kind is being served. The OpenAI
	// dialect makes no claim: the catalog's openai adapter declares no
	// pii_redaction capability, and a route labelled "openai" may front any
	// compatible vendor (ROADMAP PIVOT-4).
	//
	// And the chain has to be running. Under GATEWAY_FAIL_MODE=open a request
	// whose detectors errored is forwarded with only the engines that
	// answered, so while the last run failed the claim is unsupported and is
	// withdrawn — a retraction, never a new claim.
	// It returns on the next request the whole chain answers. Fail-closed needs
	// no retraction: a failed run there refuses the request instead.
	unfiltered := s.cfg.FailMode != "closed" && s.chainState.Load() == chainFailed
	if unfiltered {
		s.log.Warn("detector chain failing under fail-open; heartbeat withholds the pii_redaction claim")
	}
	if _, served := s.cfg.Upstreams[anthropicDialect().route]; served && enforces(action) && s.allAppsEnforce() && !unfiltered {
		vendors["anthropic"] = []string{"pii_redaction"}
	}
	rep := model.EnforcementReport{
		GatewayID: s.gatewayID(),
		BaseURL:   s.cfg.AdvertiseURL,
		Action:    action,
		Detectors: s.cfg.Detectors,
		Vendors:   vendors,
	}
	rep.PolicyBaseline, _ = s.policyBaseline.Load().(string)
	rep.ActionDefaulted = s.cfg.RedactAction == "per_policy" && s.policyAction.Load() == nil
	pack := int(s.packVersion.Load())
	rep.PackVersion = &pack
	if ks := s.keys.Load(); ks != nil {
		v := ks.version
		rep.KeystoreVersion = &v
	}
	if st := s.chainState.Load(); st != chainNotRun {
		ran := st == chainClean
		rep.DetectorRan = &ran
	}
	if s.cfg.ResponseGuard {
		rep.ResponseGuard = true
		rep.ResponseHoldbackBytes = s.cfg.ResponseHoldback
	}
	if err := s.postJSON(ctx, "/api/gateway/enforcement", rep); err != nil {
		s.log.Warn("enforcement heartbeat failed", "error", err)
		return err
	}
	return nil
}

// authSpine stamps the shared spine key on a control-plane request. A gateway
// with no key configured sends none and is accepted only over loopback.
func (s *Server) authSpine(req *http.Request) {
	if s.spineKey == "" {
		return
	}
	req.Header.Set("Authorization", "Bearer "+s.spineKey)
}

func (s *Server) postJSON(ctx context.Context, path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.ControlPlaneURL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	s.authSpine(req)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return &spineStatusError{path: path, code: resp.StatusCode}
	}
	return nil
}
