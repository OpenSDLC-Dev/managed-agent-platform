package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/apikey"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
)

func postCustomResult(t *testing.T, h *harness, useID domain.ID) {
	t.Helper()
	ctx := context.Background()
	owner := domain.NewID(domain.PrefixPrincipal).String()
	if _, err := h.pool.Exec(ctx,
		`INSERT INTO principals(id,issuer,subject,kind,role) VALUES ($1,'worker-test',$1,'service_account','admin')`,
		owner); err != nil {
		t.Fatal(err)
	}
	const mgmtKey = "sk-map-worker-test-mgmt-key"
	if _, err := h.pool.Exec(ctx,
		`INSERT INTO api_keys(id,name,owned_key_hash,owner_principal_id,created_by,partial_key_hint) VALUES ($1,'test',$2,$3,$3,'...-key')`,
		domain.NewID(domain.PrefixAPIKey).String(), apikey.Hash(mgmtKey), owner); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"events":[{"type":"user.custom_tool_result","custom_tool_use_id":%q,"content":[{"type":"text","text":"approved"}]}]}`, useID.String())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.serverURL+"/v1/sessions/"+h.sid.String()+"/events?beta=true", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Api-Key", mgmtKey)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := res.Body.Close(); err != nil {
			t.Errorf("close custom tool result response: %v", err)
		}
	}()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("post custom tool result: %s", res.Status)
	}
}

func TestWorkerExecutesWhileIdleBeforeCustomReply(t *testing.T) {
	for _, workerFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("worker_first_%v", workerFirst), func(t *testing.T) {
			sb := &fakeSandbox{}
			h := newHarness(t, sb)
			ctx := context.Background()
			if workerFirst {
				h.suspend(t, writeUse("out.txt", "hello"))
			}
			custom, err := h.log.AppendWith(ctx, h.sid, []events.NewEvent{{Type: domain.EventAgentCustomToolUse, Payload: json.RawMessage(`{"name":"decision","input":{}}`)}}, events.AppendOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !workerFirst {
				h.suspend(t, writeUse("out.txt", "hello"))
			}
			pgtest.SetSessionStatus(t, h.pool, h.sid, "idle")
			h.enqueueWork(t)
			w, done := h.newWorker(Config{})
			cancel, errc := runWorker(w)
			defer waitExit(t, cancel, errc)
			waitDone(t, done)
			results := h.types(t, "user.tool_result")
			if len(results) != 1 {
				t.Fatalf("worker results=%d, want 1 while idle", len(results))
			}
			if (results[0].ProcessedAt != nil) != workerFirst {
				t.Fatal("worker processing did not respect generated call order")
			}
			if sb.files["/workspace/out.txt"] != "hello" {
				t.Fatal("authorized worker tool did not execute")
			}
			if h.liveModelTurns(t) != 0 {
				t.Fatal("model resumed before custom reply")
			}
			postCustomResult(t, h, custom[0].ID)
			if h.liveModelTurns(t) != 1 {
				t.Fatal("complete results did not resume exactly once")
			}
			if h.types(t, "user.tool_result")[0].ProcessedAt == nil {
				t.Fatal("stored worker result was not processed")
			}
		})
	}
}
