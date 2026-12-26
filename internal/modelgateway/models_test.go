package modelgateway_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/apikey"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/catalog"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/store"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
)

func catalogFor(t *testing.T, e *env) *catalog.Catalog {
	t.Helper()
	c, err := catalog.New(e.ctx, e.pool, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestUnusableOwnedKeysAreRefused(t *testing.T) {
	e := newEnv(t)
	p := e.provider("https://vendor.invalid")
	e.credential(p, "synthetic-vendor-credential", 1)
	e.alias("fast", target(e.deployment(p, "m"), 0))
	unowned := e.key()
	auth := pgtest.NewPool(t)
	if _, err := auth.Exec(e.ctx, `INSERT INTO principals (id,issuer,subject,kind,role) VALUES
		('principal_user','inference-test','user','user','developer'),
		('principal_service','inference-test','service','service_account','admin')`); err != nil {
		t.Fatal(err)
	}
	if _, err := auth.Exec(e.ctx, `INSERT INTO api_keys (id,name,key_hash) VALUES ('key_1','unowned',$1)`, apikey.Hash(unowned)); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, owner := range []string{"principal_user", "principal_service"} {
		for _, state := range []string{"inactive", "archived", "expired"} {
			id := "key_" + owner + "_" + state
			key := "sk-map-api01-synthetic-" + owner + "-" + state
			keys = append(keys, key)
			status := state
			if state == "expired" {
				status = "active"
			}
			if _, err := auth.Exec(e.ctx, `INSERT INTO api_keys (id,name,owner_principal_id,owned_key_hash,created_by,status,expires_at)
				VALUES ($1,$1,$2,$3,$2,$4,CASE WHEN $5 THEN now() - interval '1 hour' ELSE NULL END)`, id, owner, apikey.Hash(key), status, state == "expired"); err != nil {
				t.Fatal(err)
			}
		}
	}
	e.start(func(cfg *modelgateway.Config) {
		cfg.Keys = auth
		cfg.Client = &http.Client{Transport: &http.Transport{
			Proxy: nil,
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				t.Error("owned-key refusal called a vendor transport")
				return nil, errors.New("vendor calls are forbidden in the owned-key negative contract")
			},
		}}
	})
	for _, prefix := range []string{"", "/anthropic", "/openai"} {
		res, body := e.do("GET", prefix+"/v1/models", "", map[string]string{"x-api-key": unowned})
		if res.StatusCode != 401 {
			t.Fatalf("unowned key refusal=%d %s", res.StatusCode, body)
		}
	}
	for _, key := range keys {
		for lane, headers := range map[string]map[string]string{
			"x-api-key": {"x-api-key": key}, "Bearer": {"Authorization": "Bearer " + key},
		} {
			for _, route := range []struct {
				method, path string
				prefixes     []string
			}{
				{"GET", "/v1/models", []string{"", "/anthropic", "/openai"}},
				{"GET", "/v1/models/fast", []string{"", "/anthropic", "/openai"}},
				{"POST", "/v1/messages", []string{"", "/anthropic"}},
				{"POST", "/v1/messages/count_tokens", []string{"", "/anthropic"}},
				{"POST", "/v1/chat/completions", []string{"", "/openai"}},
				{"POST", "/v1/responses", []string{"", "/openai"}},
				{"POST", "/v1/responses/input_tokens", []string{"", "/openai"}},
				{"GET", "/v1/responses/response_fixture", []string{"", "/openai"}},
				{"DELETE", "/v1/responses/response_fixture", []string{"", "/openai"}},
				{"POST", "/v1/embeddings", []string{"", "/openai"}},
				{"POST", "/v1/rerank", []string{"", "/openai"}},
			} {
				for _, prefix := range route.prefixes {
					t.Run(strings.TrimPrefix(key, "sk-map-api01-synthetic-")+"/"+lane+"/"+route.method+prefix+route.path, func(t *testing.T) {
						res, raw := e.do(route.method, prefix+route.path, `{"model":"fast","max_tokens":8,"messages":[{"role":"user","content":"test"}],"input":"test","query":"test","documents":["test"]}`, headers)
						if res.StatusCode != 401 || res.Header.Get("x-platform-signed-out") != "" {
							t.Fatalf("owned key admitted before routing: status=%d body=%s", res.StatusCode, raw)
						}
						// Without anthropic-version only the explicit prefix selects Anthropic.
						checkModelKeyHeaders(t, res, prefix == "/anthropic" && route.method == "GET" && route.path == "/v1/models")
					})
				}
			}
		}
	}
}

func checkModelKeyHeaders(t *testing.T, res *http.Response, want bool) {
	t.Helper()
	var retry, cache []string
	if want {
		retry, cache = []string{"false"}, []string{"no-store"}
	}
	if got := res.Header.Values("X-Should-Retry"); !slices.Equal(got, retry) {
		t.Errorf("x-should-retry = %q, want %q", got, retry)
	}
	if got := res.Header.Values("Cache-Control"); !slices.Equal(got, cache) {
		t.Errorf("cache-control = %q, want %q", got, cache)
	}
}

// The recorded 401 followed both deactivation and workspace archival. The
// local check also refuses a disabled key before its workspace is archived.
func TestModelListDisabledKey(t *testing.T) {
	e := newEnv(t)
	const owner = "principal_models"
	e.ownedKey(owner, "user", "admin", "key_default")
	const key, live = "sk-map-api01-model-list", "sk-map-api01-research-live"
	_, err := e.pool.Exec(e.ctx, `INSERT INTO workspaces(id,public_id,name) VALUES('research','wrkspc_00000000000000000000000002','Research')`)
	e.must(err)
	_, err = e.pool.Exec(e.ctx, `INSERT INTO api_keys(id,name,workspace_id,owner_principal_id,owned_key_hash,created_by)
        VALUES('key_research','Research','research',$1,$2,$1),('key_other','Other','research',$1,$3,$1)`, owner, apikey.Hash(key), apikey.Hash(live))
	e.must(err)
	e.start()
	for _, value := range []string{key, live} {
		res, _ := e.do("GET", "/v1/models", "", map[string]string{"x-api-key": value, "anthropic-version": "2023-06-01"})
		if res.StatusCode != http.StatusOK {
			t.Fatalf("active key: %d", res.StatusCode)
		}
		checkModelKeyHeaders(t, res, false)
	}
	refused := func(name, value string) {
		t.Run(name, func(t *testing.T) {
			_, err := e.client(value).Models.List(e.ctx, anthropic.ModelListParams{})
			var apiErr *anthropic.Error
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
				t.Fatalf("list models: %v", err)
			}
			typ, msg, rid := errorOf(t, []byte(apiErr.RawJSON()))
			if typ != "authentication_error" || msg != "invalid x-api-key" || rid == "" || rid != apiErr.RequestID {
				t.Fatalf("unexpected authentication error: %s", apiErr.RawJSON())
			}
			checkModelKeyHeaders(t, apiErr.Response, true)
		})
	}
	tag, err := e.pool.Exec(e.ctx, `UPDATE api_keys SET status='inactive' WHERE owned_key_hash=$1`, apikey.Hash(key))
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("disable key: %v, %v", tag, err)
	}
	refused("disabled", key)
	refused("unknown", "sk-map-api01-unknown")
	tag, err = e.pool.Exec(e.ctx, `UPDATE workspaces SET archived_at=clock_timestamp() WHERE id='research'`)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("archive workspace: %v, %v", tag, err)
	}
	refused("disabled-and-workspace-archived", key)
	refused("workspace-archived", live)
}

func TestModelListHeaderBoundaries(t *testing.T) {
	e := newEnv(t)
	e.start()
	const list = "/v1/models"
	const unknown = "sk-map-api01-unknown"
	for _, tc := range []struct {
		name, method, path, header, value string
		hints                             bool
	}{
		{"v2-key", "GET", list, "Authorization", "Bearer " + unknown, true},
		{"other", "GET", list, "Authorization", "Bearer opaque-fixture", false},
		{"environment", "GET", list, "Authorization", "Bearer sk-map-env01-unknown", false},
		{"oauth", "GET", list, "Authorization", "Bearer sk-map-oat01-unknown", false},
		{"delegated", "GET", list, "x-api-key", "itk_unknown", false},
		{"missing", "GET", list, "", "", false},
		{"wrong-method", "POST", list, "x-api-key", unknown, false},
		{"explicit-openai", "GET", "/openai" + list, "x-api-key", unknown, false},
		{"model-detail", "GET", list + "/item", "x-api-key", unknown, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := map[string]string{"anthropic-version": "2023-06-01"}
			if tc.header != "" {
				headers[tc.header] = tc.value
			}
			res, raw := e.do(tc.method, tc.path, "", headers)
			if res.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status=%d body=%s", res.StatusCode, raw)
			}
			checkModelKeyHeaders(t, res, tc.hints)
		})
	}
}

func TestAuthentication(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, message("ok"))
	p := e.provider(up.URL)
	e.credential(p, "sk-upstream-1", 1)
	d := e.deployment(p, "m")
	e.alias("fast", target(d, 0))
	e.alias("slow", target(d, 0))
	granted := e.key()
	// An old binary left this unowned row; its name cannot authorize inference.
	if _, err := e.pool.Exec(e.ctx, `INSERT INTO api_keys (id, name, key_hash) VALUES ('key_boot', 'bootstrap', $1)`, apikey.Hash(bootstrap)); err != nil {
		t.Fatal(err)
	}
	e.start()
	body := `{"model":"fast","max_tokens":8,"messages":[]}`
	cases := []struct {
		name   string
		header map[string]string
		status int
		typ    string
	}{
		{"no key", nil, 401, "authentication_error"},
		{"unknown key", map[string]string{"x-api-key": "sk-map-api01-unknown"}, 401, "authentication_error"},
		{"owned without grant", map[string]string{"x-api-key": granted}, 200, ""},
		{"as a Bearer", map[string]string{"Authorization": "Bearer " + granted}, 200, ""},
		{"x-api-key wins", map[string]string{"x-api-key": granted, "Authorization": "Bearer sk-wrong"}, 200, ""},
		{"unowned preset", map[string]string{"x-api-key": bootstrap}, 401, "authentication_error"},
	}
	for _, c := range cases {
		resp, b := e.do("POST", "/v1/messages", body, c.header)
		if resp.StatusCode != c.status {
			t.Errorf("%s: %d %s", c.name, resp.StatusCode, b)
			continue
		}
		if c.typ != "" {
			if typ, _, _ := errorOf(t, b); typ != c.typ {
				t.Errorf("%s: %s", c.name, typ)
			}
		}
	}
	// A repeated credential header is ambiguous, even beside a good one.
	for name, hdr := range map[string][][2]string{
		"repeated x-api-key":     {{"x-api-key", "sk-a"}, {"x-api-key", "sk-b"}, {"Authorization", "Bearer " + granted}},
		"repeated Authorization": {{"x-api-key", granted}, {"Authorization", "Bearer sk-a"}, {"Authorization", "Bearer sk-b"}},
	} {
		req, _ := http.NewRequest("POST", e.url+"/v1/messages", strings.NewReader(body))
		for _, h := range hdr {
			req.Header.Add(h[0], h[1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Errorf("%s: %d", name, resp.StatusCode)
		}
	}
	// An unauthenticated caller learns nothing about paths.
	if resp, _ := e.do("GET", "/v1/anything", "", nil); resp.StatusCode != 401 {
		t.Errorf("unknown path, no key: %d", resp.StatusCode)
	}
}

func TestModels(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, message("ok"))
	p := e.provider(up.URL)
	e.credential(p, "sk-upstream-1", 1)
	big := e.deployment(p, "big", func(d *store.Deployment) {
		d.Capabilities = store.Capabilities{Thinking: true, Vision: true, MaxInputTokens: 200000, MaxTokens: 64000}
	})
	small := e.deployment(p, "small", func(d *store.Deployment) {
		d.Capabilities = store.Capabilities{Thinking: true, MaxInputTokens: 128000, MaxTokens: 32000}
	})
	unknown := e.deployment(p, "unknown", func(d *store.Deployment) { d.Capabilities = store.Capabilities{Thinking: true} })
	var all []string
	for i := range 25 {
		name := fmt.Sprintf("chat-%02d", i)
		all = append(all, name)
		e.alias(name, target(big, 0))
	}
	e.alias("both", target(big, 0), target(small, 1))
	e.alias("partly-known", target(big, 0), target(unknown, 1))
	e.alias("Qwen/Qwen3-Coder", target(big, 0))
	all = append(all, "Qwen/Qwen3-Coder", "both", "partly-known")
	e.alias("*", target(big, 0))
	e.alias("vectors", target(e.deployment(p, "e", func(d *store.Deployment) { d.Kind = store.KindEmbedding }), 0))
	key := e.key()
	another := e.key()
	e.start()
	slices.Sort(all)

	pager := e.client(key).Models.ListAutoPaging(e.ctx, anthropic.ModelListParams{Limit: anthropic.Int(10)})
	var got []string
	for pager.Next() {
		m := pager.Current()
		got = append(got, m.ID)
		for name, f := range map[string]bool{"id": m.JSON.ID.Valid(), "capabilities": m.JSON.Capabilities.Valid(),
			"created_at": m.JSON.CreatedAt.Valid(), "display_name": m.JSON.DisplayName.Valid(),
			"max_input_tokens": m.JSON.MaxInputTokens.Valid(), "max_tokens": m.JSON.MaxTokens.Valid(), "type": m.JSON.Type.Valid()} {
			if !f {
				t.Errorf("%s: %s missing", m.ID, name)
			}
		}
	}
	if err := pager.Err(); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != fmt.Sprint(all) {
		t.Errorf("listed %v\nwant %v", got, all)
	}

	// Capabilities: what every target offers.
	for id, want := range map[string][4]any{
		"chat-00":      {true, true, int64(200000), int64(64000)},
		"both":         {false, true, int64(128000), int64(32000)},
		"partly-known": {false, true, int64(0), int64(0)},
	} {
		m, err := e.client(key).Models.Get(e.ctx, id, anthropic.ModelGetParams{})
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		gotCaps := [4]any{m.Capabilities.ImageInput.Supported, m.Capabilities.Thinking.Supported, m.MaxInputTokens, m.MaxTokens}
		if gotCaps != want || m.DisplayName != id || m.CreatedAt.IsZero() || !m.Capabilities.Thinking.Types.Enabled.Supported {
			t.Errorf("%s: %v, display %q", id, gotCaps, m.DisplayName)
		}
	}
	if m, err := e.client(key).Models.Get(e.ctx, "Qwen/Qwen3-Coder", anthropic.ModelGetParams{}); err != nil || m.ID != "Qwen/Qwen3-Coder" {
		t.Errorf("a name with a slash: %v", err)
	}

	// Every owned developer key sees all chat aliases. The wildcard and an
	// embedding alias are no Anthropic model.
	page, err := e.client(another).Models.List(e.ctx, anthropic.ModelListParams{Limit: anthropic.Int(100)})
	if err != nil || len(page.Data) != len(all) || page.HasMore {
		t.Errorf("owned model list error: %v", err)
	}
	for _, id := range []string{"vectors", "*", "nope"} {
		_, err := e.client(another).Models.Get(e.ctx, id, anthropic.ModelGetParams{})
		var aerr *anthropic.Error
		if !errors.As(err, &aerr) || aerr.StatusCode != 404 {
			t.Errorf("get %s: %v", id, err)
		}
	}

	// Paging backwards, and the refusals.
	_, b := e.do("GET", "/v1/models?before_id=chat-05&limit=2", "", map[string]string{"x-api-key": key, "anthropic-version": "2023-06-01"})
	if !strings.Contains(string(b), `"first_id":"chat-03"`) || !strings.Contains(string(b), `"last_id":"chat-04"`) || !strings.Contains(string(b), `"has_more":true`) {
		t.Errorf("before_id page: %s", b)
	}
	_, b = e.do("GET", "/v1/models?after_id=zzz", "", map[string]string{"x-api-key": key, "anthropic-version": "2023-06-01"})
	if !strings.Contains(string(b), `"first_id":null`) || !strings.Contains(string(b), `"data":[]`) {
		t.Errorf("empty page: %s", b)
	}
	for q, want := range map[string]int{"limit=0": 400, "limit=1001": 400, "limit=x": 400, "after_id=a&before_id=b": 400} {
		if resp, _ := e.do("GET", "/v1/models?"+q, "", map[string]string{"x-api-key": key, "anthropic-version": "2023-06-01"}); resp.StatusCode != want {
			t.Errorf("%s: %d", q, resp.StatusCode)
		}
	}
	// The root answers Anthropic's shape only to an Anthropic caller, and
	// OpenAI's to any other (TestModelsInOpenAIsShape); the prefix asks for
	// Anthropic's explicitly.
	if resp, b := e.do("GET", "/v1/models", "", map[string]string{"x-api-key": key}); resp.StatusCode != 200 ||
		!strings.Contains(string(b), `"object":"list"`) || strings.Contains(string(b), "has_more") {
		t.Errorf("root without anthropic-version: %d %s", resp.StatusCode, b)
	}
	if resp, b := e.do("GET", "/anthropic/v1/models", "", map[string]string{"x-api-key": key}); resp.StatusCode != 200 || !strings.Contains(string(b), "chat-00") {
		t.Errorf("prefixed: %d", resp.StatusCode)
	}
	if resp, _ := e.do("POST", "/v1/models", "", map[string]string{"x-api-key": key}); resp.StatusCode != 405 {
		t.Errorf("POST /v1/models: %d", resp.StatusCode)
	}
}

func TestTheAdminAPIIsMounted(t *testing.T) {
	e := newEnv(t)
	e.start(func(c *modelgateway.Config) {
		c.Admin = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(299) })
	})
	if resp, _ := e.do("GET", "/admin/v1/profiles", "", nil); resp.StatusCode != 299 {
		t.Errorf("admin: %d", resp.StatusCode)
	}
	e2 := newEnv(t)
	e2.start()
	if resp, _ := e2.do("GET", "/admin/v1/profiles", "", nil); resp.StatusCode != 404 {
		t.Errorf("no admin: %d", resp.StatusCode)
	}
}
