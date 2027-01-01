package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/apikey"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob/blobtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/login"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/local"
	"github.com/jackc/pgx/v5/pgxpool"
)

const testKey = "map-test-key-0123456789"

func checkResponseHeader(t *testing.T, res *http.Response, name, want string) {
	t.Helper()
	var expected []string
	if want != "" {
		expected = []string{want}
	}
	if got := res.Header.Values(name); !slices.Equal(got, expected) {
		t.Errorf("%s = %q, want %q", name, got, expected)
	}
}

func TestMain(m *testing.M) {
	os.Exit(pgtest.Main(m))
}

// tserver is a running control-plane handler over a fresh database and an
// in-memory object store (the S3 backend has its own contract suite).
type tserver struct {
	t            *testing.T
	url          string
	pool         *pgxpool.Pool
	blobs        *blobtest.MemStore
	cookie, csrf string
	key          string // optional issued fixture key; empty selects testKey
	// workerKeys holds workerAuth's one environment key per session.
	workerKeys map[string]string
}

// newPoolWithKey is the database half of newTestServer, for tests that
// assemble their own handler.
func newPoolWithKey(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := pgtest.NewPool(t)
	insertOwnedTestKey(t, pool)
	return pool
}

func insertOwnedTestKey(t *testing.T, pool *pgxpool.Pool) {
	insertOwnedTestKeyFor(t, pool, "user", "admin")
}

func insertOwnedTestKeyFor(t *testing.T, pool *pgxpool.Pool, kind, role string) {
	t.Helper()
	owner := ownedPrincipalFixture(t, pool, kind, role)
	_, err := pool.Exec(t.Context(), `INSERT INTO api_keys
		(id,name,owned_key_hash,owner_principal_id,created_by,partial_key_hint)
		VALUES ($1,'test',$2,$3,$3,'...6789')`, domain.NewID(domain.PrefixAPIKey).String(), apikey.Hash(testKey), owner)
	if err != nil {
		t.Fatal(err)
	}
}

// newPoolWithLegacyKey is historical data only. No current request may use it.
func newPoolWithLegacyKey(t *testing.T) *pgxpool.Pool {
	t.Helper()
	pool := pgtest.NewPool(t)
	insertHistoricalKey(t, pool, "test", testKey)
	return pool
}

func insertHistoricalKey(t *testing.T, pool *pgxpool.Pool, name, raw string) string {
	t.Helper()
	id := domain.NewID(domain.PrefixAPIKey).String()
	if _, err := pool.Exec(t.Context(), `INSERT INTO api_keys(id,name,key_hash) VALUES ($1,$2,$3)`, id, name, apikey.Hash(raw)); err != nil {
		t.Fatal(err)
	}
	return id
}

// issueKey mints a live worker credential for an environment and returns the
// plaintext. Tests can no longer choose the value: the platform generates it and
// keeps only the hash, so the returned string is the single copy in existence.
func issueKey(t *testing.T, pool *pgxpool.Pool, envID, name string) string {
	t.Helper()
	key, err := api.IssueEnvironmentKey(context.Background(), pool, envID, name)
	if err != nil {
		t.Fatalf("IssueEnvironmentKey(%s): %v", name, err)
	}
	return key
}

func newTestServer(t *testing.T) *tserver {
	t.Helper()
	return newTestServerWithOptions(t)
}

func newTestServerWithOptions(t *testing.T, opts ...api.Option) *tserver {
	t.Helper()
	// A real (local AES-GCM) cipher under a fixed test key, so the vault
	// credential routes exercise the sealed-secret path end to end.
	cipher, err := local.New(local.Config{KeyID: "test-1", Key: bytes.Repeat([]byte{7}, 32)})
	if err != nil {
		t.Fatalf("local.New: %v", err)
	}
	return newTestServerWithCipher(t, cipher, opts...)
}

// newTestServerWithCipher is newTestServer with the cipher chosen by the
// caller — for the one test that must show the SAME request answered
// differently by two ciphers behind the one interface.
func newTestServerWithCipher(t *testing.T, cipher secrets.Cipher, opts ...api.Option) *tserver {
	t.Helper()
	pool := newPoolWithKey(t)
	blobs := blobtest.Mem()
	// The dream runner is on for the shared test server: POST /v1/dreams
	// refuses a create where no runner sweeps (plan 41 §4.7), and the disabled
	// deployment has its own case.
	manager := login.New(pool, login.Config{Mode: login.ModePassword, PublicOrigin: nativeOrigin, Development: true})
	var owner string
	if err := pool.QueryRow(t.Context(), `SELECT owner_principal_id FROM api_keys WHERE owned_key_hash=$1`, apikey.Hash(testKey)).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	issued, err := manager.Issue(t.Context(), owner)
	if err != nil {
		t.Fatal(err)
	}
	opts = append(opts, api.WithDreamRunner(), api.WithLogin(manager, nil))
	srv := httptest.NewServer(api.NewHandler(pool, blobs, cipher, nil, opts...))
	t.Cleanup(srv.Close)
	return &tserver{t: t, url: srv.URL, pool: pool, blobs: blobs, cookie: "map_session=" + issued.Token, csrf: issued.Session.CSRFToken}
}

// do issues a request with the test API key. body may be nil, a raw string
// (sent verbatim), or any JSON-marshalable value. It returns the status code
// and the decoded JSON response object (nil if the body is not a JSON object).
func (s *tserver) managementKey() string {
	if s.key != "" {
		return s.key
	}
	return testKey
}

func (s *tserver) do(method, path string, body any) (int, map[string]any) {
	s.t.Helper()
	key := s.managementKey()
	res := s.doRaw(method, path, body, map[string]string{"x-api-key": key})
	return s.decode(res)
}

// doCookie selects private browser authority explicitly at each call site.
// do and doRaw never infer credentials from a URL or rewrite offered headers.
func (s *tserver) doCookie(method, path string, body any) (int, map[string]any) {
	s.t.Helper()
	return s.decode(s.doRaw(method, path, body, s.cookieHeaders()))
}

func (s *tserver) cookieHeaders() map[string]string {
	s.t.Helper()
	if s.cookie == "" || s.csrf == "" {
		s.t.Fatal("fixture has no browser session")
	}
	return map[string]string{"Cookie": s.cookie, "X-CSRF-Token": s.csrf, "Origin": nativeOrigin}
}

func (s *tserver) decode(res *http.Response) (int, map[string]any) {
	s.t.Helper()
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		s.t.Fatalf("read response body: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		obj = nil
	}
	return res.StatusCode, obj
}

// doRaw issues a request with explicit headers and returns the raw response.
func (s *tserver) doRaw(method, path string, body any, headers map[string]string) *http.Response {
	s.t.Helper()
	res, err := s.roundTrip(context.Background(), method, path, body, headers)
	if err != nil {
		s.t.Fatalf("%s %s: %v", method, path, err)
	}
	return res
}

// roundTrip is doRaw returning its failure instead of failing the test, for a
// caller off the test's goroutine, where t.Fatalf would end only that
// goroutine.
func (s *tserver) roundTrip(ctx context.Context, method, path string, body any, headers map[string]string) (*http.Response, error) {
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = bytes.NewBufferString(b)
	default:
		buf, err := json.Marshal(b)
		if err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
		rd = bytes.NewBuffer(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.url+path, rd)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return http.DefaultClient.Do(req)
}

// reply is a request's outcome as sendAsync delivers it: the status and the
// trimmed body, or the error that stopped the request.
type reply struct {
	code int
	body string
	err  error
}

// sendAsync sends a request off the test's goroutine; its reply arrives on
// the channel. The request, body read included, is bounded by awaitReply's
// 30s, so one abandoned after a timeout cannot hold the server's Close open.
func (s *tserver) sendAsync(method, path string, body any, headers map[string]string) <-chan reply {
	done := make(chan reply, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, err := s.roundTrip(ctx, method, path, body, headers)
		if err != nil {
			done <- reply{err: err}
			return
		}
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		done <- reply{res.StatusCode, strings.TrimSpace(string(raw)), err}
	}()
	return done
}

// awaitReply receives sendAsync's reply, failing the test if none comes
// within 30s.
func awaitReply(t *testing.T, done <-chan reply) reply {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(30 * time.Second):
		t.Fatal("no reply within 30s")
		return reply{}
	}
}

// wantErr asserts the Anthropic error envelope:
// {"type":"error","request_id":…,"error":{"type":…,"message":…}}.
func wantErr(t *testing.T, status int, body map[string]any, wantStatus int, wantType string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("status = %d, want %d (body %v)", status, wantStatus, body)
	}
	if body["type"] != "error" {
		t.Errorf(`envelope type = %v, want "error"`, body["type"])
	}
	if id, _ := body["request_id"].(string); id == "" {
		t.Errorf("request_id missing from error envelope: %v", body)
	}
	inner, _ := body["error"].(map[string]any)
	if inner == nil {
		t.Fatalf("error object missing: %v", body)
	}
	if inner["type"] != wantType {
		t.Errorf("error.type = %v, want %q (message %v)", inner["type"], wantType, inner["message"])
	}
	if msg, _ := inner["message"].(string); msg == "" {
		t.Errorf("error.message missing: %v", body)
	}
}

// wantDetails asserts the error's `details` member: nested inside `error`,
// where the reference places it (#664), and holding exactly want — the
// recorded keys and values, nothing more. A nil want asserts it is absent.
func wantDetails(t *testing.T, body map[string]any, want map[string]any) {
	t.Helper()
	if _, beside := body["details"]; beside {
		t.Errorf("details sits beside error in %v, want it inside", body)
	}
	inner, _ := body["error"].(map[string]any)
	got, ok := inner["details"]
	switch {
	case want == nil && ok:
		t.Errorf("error.details = %v, want no details member", got)
	case want != nil && !reflect.DeepEqual(got, want):
		t.Errorf("error.details = %v, want %v", got, want)
	}
}

// wantFields asserts that every named key is present in the object — the wire
// schema marks these api:"required", so they must appear even when empty/null.
func wantFields(t *testing.T, obj map[string]any, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if _, ok := obj[k]; !ok {
			t.Errorf("required wire field %q missing from %v", k, obj)
		}
	}
}

// wantNoFields asserts keys the reference omits entirely are absent — a
// distinction wantFields cannot make, since a key present with a null value
// satisfies it just as an omitted one fails it.
func wantNoFields(t *testing.T, obj map[string]any, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if v, ok := obj[k]; ok {
			// Say "present", not the value: the case this exists to catch is a
			// present-and-null key, and reporting it as "got <nil>" reads like
			// the absence the assertion wanted.
			t.Errorf("wire field %q is present (value %v), want the key omitted entirely", k, v)
		}
	}
}

// listData pulls the "data" array out of a list response.
func listData(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	raw, ok := body["data"].([]any)
	if !ok {
		t.Fatalf(`list response missing "data" array: %v`, body)
	}
	out := make([]map[string]any, 0, len(raw))
	for _, e := range raw {
		m, ok := e.(map[string]any)
		if !ok {
			t.Fatalf("list entry is not an object: %v", e)
		}
		out = append(out, m)
	}
	return out
}

// nextPage returns the next_page cursor of a list whose envelope sends the key
// only when a further page exists, and "" on a terminal page — where the key,
// and a prev_page with nothing before it, must be absent rather than null.
// That is most lists; the reference sends an explicit null on five, which read
// it with nextPageOrNull (#676). A page that must carry a cursor is read with
// wantCursor, on either envelope.
func nextPage(t *testing.T, body map[string]any) string {
	t.Helper()
	if v, ok := body["prev_page"]; ok && v == nil {
		t.Fatalf(`list response carries "prev_page": null, want the key omitted: %v`, body)
	}
	v, ok := body["next_page"]
	if !ok {
		return ""
	}
	if v == nil {
		t.Fatalf(`list response carries "next_page": null, want the key omitted on a terminal page: %v`, body)
	}
	return cursorString(t, v)
}

// nextPageOrNull is nextPage for the lists the reference answers with an
// explicit "next_page": null on a terminal page — files, skills, skill
// versions, environments and an environment's work: there the key is
// required, null when no page follows.
func nextPageOrNull(t *testing.T, body map[string]any) string {
	t.Helper()
	v, ok := body["next_page"]
	if !ok {
		t.Fatalf(`list response missing "next_page": %v`, body)
	}
	if v == nil {
		return ""
	}
	return cursorString(t, v)
}

// wantCursor returns the next_page cursor of a page with rows still to come,
// on either envelope, failing when the key is absent or null. It is the guard
// nextPage cannot be: on most lists an absent key is how the last page looks,
// so only the caller knows that a page should have had one.
func wantCursor(t *testing.T, body map[string]any) string {
	t.Helper()
	v, ok := body["next_page"]
	if !ok || v == nil || v == "" {
		t.Fatalf(`list response has no "next_page" cursor with rows still to come: %v`, body)
	}
	return cursorString(t, v)
}

func cursorString(t *testing.T, v any) string {
	t.Helper()
	// Without this, every non-string decoded to "" and satisfied a "want null"
	// assertion — false and 0 among them, on a key whose whole contract is
	// string-or-null.
	s, ok := v.(string)
	if !ok {
		t.Fatalf(`list response "next_page" is %T (%v), want a string or null`, v, v)
	}
	return s
}

// stampCreatedAt assigns the named rows the timestamps their listing orders on:
// a second apart, in the order named, oldest first, from one now() and in one
// statement.
//
// A list these tests assert positions in orders on `created_at`, with the row
// id as the tiebreak behind it; `created_at` defaults to now() and the id is
// 120 random bits — so a test naming rows by position holds only while the wall
// clock stays monotonic across the writes that made them. Measured here, those
// writes leave 1.5 to 6 ms between rows, and #411 recorded this hardware's
// database clock stepping 20 ms backwards: larger than every one of those gaps
// (#561). Where the order is the wire contract a test exists to pin it cannot
// be sorted away, so it is assigned instead — the remedy #551 settled on.
//
// The session event list is the one caller ordering on something else, `seq`.
// It takes a stamp for its created_at range filters alone, and says so there.
//
// One statement and one now(), never a loop: re-reading the clock per row lets
// a slow round trip hand an older row a later timestamp, reintroducing exactly
// what this removes. spreadCreatedAt says the same for environment keys, though
// it takes its rows newest first — the reverse of this one.
//
// The newest row lands a second in the past rather than at now(), so a row
// written after the stamp outranks all of them by a second instead of by the
// milliseconds a request leaves. Two tests depend on that: they insert a row
// mid-pagination and require it at the head.
//
// Only created_at moves: a stamped row's updated_at stays where it was, so a
// test comparing the two must not read a stamped row.
//
// The table is interpolated because a table name cannot be a bind parameter;
// every caller passes a literal.
func stampCreatedAt(t *testing.T, s *tserver, table string, oldestFirst ...string) {
	t.Helper()
	ages := make([]float64, len(oldestFirst))
	for i := range oldestFirst {
		ages[i] = float64(len(oldestFirst) - i)
	}
	tag, err := s.pool.Exec(t.Context(),
		fmt.Sprintf(`UPDATE %s r SET created_at = now() - make_interval(secs => n.age)
		               FROM unnest($1::text[], $2::float8[]) AS n(id, age)
		              WHERE r.id = n.id`, table),
		oldestFirst, ages)
	if err != nil {
		t.Fatalf("stamp %s %v: %v", table, oldestFirst, err)
	}
	if tag.RowsAffected() != int64(len(oldestFirst)) {
		t.Fatalf("stamped %d %s rows, want %d (ids %v)",
			tag.RowsAffected(), table, len(oldestFirst), oldestFirst)
	}
}

// Check the public refusal and the Console proxy's private cache policy.
func checkPostRefusal(t *testing.T, s *tserver, path string, body any, message, cache string) {
	t.Helper()
	for _, via := range []struct {
		prefix, cache string
		auth          map[string]string
	}{
		{"", cache, map[string]string{"x-api-key": s.managementKey()}},
		{"/api/organizations/default/proxy", "no-store, private", s.cookieHeaders()},
	} {
		resp := s.doRaw(http.MethodPost, via.prefix+path, body, via.auth)
		status, res := s.decode(resp)
		if message == "" {
			wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")
		} else {
			wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", message)
		}
		checkRefusalHeaders(t, resp, "", via.cache)
		checkResponseHeader(t, resp, "Pragma", "")
	}
}
