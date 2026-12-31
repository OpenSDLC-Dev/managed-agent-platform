package api_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

func sdkWorkerClient(url, key string) sdk.Client {
	return sdk.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(url), option.WithAuthToken(key))
}

// TestSDKTypedStopDecodesTheWorkObject drives the generated Stop with no
// bypass at all, as a caller of the typed SDK method would: the 200 decodes
// into the BetaSelfHostedWork it is typed as, and a repeat stop of the stopped
// item is the same object again rather than an error (#804).
func TestSDKTypedStopDecodesTheWorkObject(t *testing.T) {
	s := newTestServer(t)
	envID, sid, key := selfHostedWorker(t, s, "sdk-stop")
	client := sdkWorkerClient(s.url, key)
	ctx := t.Context()
	if _, err := queue.New(s.pool).Enqueue(ctx, s.pool, domain.ID(envID), domain.ID(sid), queue.ToolExec); err != nil {
		t.Fatal(err)
	}
	var id string
	if err := s.pool.QueryRow(ctx, `SELECT id FROM work_items WHERE session_id = $1 AND kind = 'tool_exec'`, sid).Scan(&id); err != nil {
		t.Fatal(err)
	}
	params := sdk.BetaEnvironmentWorkStopParams{
		EnvironmentID:                 envID,
		BetaSelfHostedWorkStopRequest: sdk.BetaSelfHostedWorkStopRequestParam{Force: sdk.Bool(true)},
	}

	first, err := client.Beta.Environments.Work.Stop(ctx, id, params)
	if err != nil {
		t.Fatalf("typed stop: %v", err)
	}
	if first.ID != id || first.State != sdk.BetaSelfHostedWorkStateStopped || first.StoppedAt == "" ||
		first.Data.ID != sid {
		t.Errorf("typed stop = %+v, want work %s stopped with stopped_at, for session %s", first, id, sid)
	}
	// The typed struct has no actor field, so the decoder files the recorded
	// null with the keys it does not model (#680).
	if f, ok := first.JSON.ExtraFields["actor"]; !ok || f.Raw() != "null" {
		t.Errorf("typed stop ExtraFields[actor] = %q (present %v), want the recorded null", f.Raw(), ok)
	}
	again, err := client.Beta.Environments.Work.Stop(ctx, id, sdk.BetaEnvironmentWorkStopParams{EnvironmentID: envID})
	if err != nil {
		t.Fatalf("typed repeat stop: %v", err)
	}
	if again.State != first.State || again.StoppedAt != first.StoppedAt || again.StopRequestedAt != first.StopRequestedAt {
		t.Errorf("typed repeat stop = %+v, want the unchanged %+v", again, first)
	}
}

// TestSDKTypedHeartbeatDecodesAStoppingClaim drives the generated Heartbeat
// with no bypass, as the reference worker's heartbeat loop does, for a claim
// on work a graceful stop reached first. This control plane's answer decodes
// into BetaSelfHostedWorkHeartbeatResponse as the recorded one does (2026-09-19
// custom-mixed-tools #44, served verbatim here by a stub): state stopping, the
// lease not extended, and last_heartbeat present as the empty string. The SDK
// types that field a string, so a null would decode to the same "" — only the
// raw field tells them apart. ttl_seconds is the one field that differs: the
// recording's 120 against the TTL this platform echoes, a difference
// docs/DIVERGENCES.md registers.
func TestSDKTypedHeartbeatDecodesAStoppingClaim(t *testing.T) {
	const recorded = `{"type":"work_heartbeat","lease_extended":false,"state":"stopping","last_heartbeat":"","ttl_seconds":120}`
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, recorded)
	}))
	t.Cleanup(stub.Close)

	s := newTestServer(t)
	envID, sid, key := selfHostedWorker(t, s, "sdk-heartbeat")
	client := sdkWorkerClient(s.url, key)
	ctx := t.Context()
	id := s.enqueueAndPoll(t, envID, sid, key)
	if _, err := queue.New(s.pool).Ack(ctx, domain.ID(envID), domain.ID(id)); err != nil {
		t.Fatal(err)
	}
	stopped, err := client.Beta.Environments.Work.Stop(ctx, id, sdk.BetaEnvironmentWorkStopParams{EnvironmentID: envID})
	if err != nil || stopped.State != sdk.BetaSelfHostedWorkStateStopping {
		t.Fatalf("typed graceful stop of starting work = %+v %v, want stopping", stopped, err)
	}

	params := sdk.BetaEnvironmentWorkHeartbeatParams{
		EnvironmentID:         envID,
		ExpectedLastHeartbeat: sdk.String(queue.NoHeartbeat),
	}
	ours, err := client.Beta.Environments.Work.Heartbeat(ctx, id, params)
	if err != nil {
		t.Fatalf("typed claim on never-claimed stopping work: %v", err)
	}
	recording := sdkWorkerClient(stub.URL, "ek-stub")
	theirs, err := recording.Beta.Environments.Work.Heartbeat(ctx, id, params)
	if err != nil {
		t.Fatalf("typed decode of the recorded answer: %v", err)
	}
	for _, got := range []struct {
		name string
		resp *sdk.BetaSelfHostedWorkHeartbeatResponse
		ttl  int64
	}{{"this control plane's", ours, 30}, {"the recorded", theirs, 120}} {
		r := got.resp
		if r.State != sdk.BetaSelfHostedWorkHeartbeatResponseStateStopping || r.LeaseExtended ||
			r.LastHeartbeat != "" || r.JSON.LastHeartbeat.Raw() != `""` || r.TTLSeconds != got.ttl {
			t.Errorf("%s claim decodes to %+v (last_heartbeat raw %q), want stopping, not extended, last_heartbeat \"\", ttl %d",
				got.name, r, r.JSON.LastHeartbeat.Raw(), got.ttl)
		}
	}
}
