package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/mcp"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/codes"
)

// The MCP driver: mcp_exec items reach the session's MCP servers from this
// process — creating no sandbox to do it — for cloud AND self_hosted sessions
// alike (docs/plan/29_mcp-toolset.md). A cloud session that already has one is
// written into, never provisioned: an answer past the tool budget spills its
// text there (mcpspill.go). MCP is server-side on every environment kind:
// the SDK says so three times (BetaManagedAgentsSessionToolRunner, "MCP tools
// are server-side"), the work API has no MCP surface to poll, and a BYOC
// worker's contract is agent.tool_use + agent.custom_tool_use alone. That makes
// this the web_exec precedent rather than a new one.
//
// This pass discovers: for each MCP server the session's agent declares, it
// connects, lists the tools, and writes the listing into mcp_catalogs — or
// writes why it could not. Discovery is the whole of the item's work today; the
// brain reads the catalog when it assembles a turn.
//
// The row is the retry state, and its absence means something different from
// its presence. No row means the server has never been reached, a `failed` row
// means an attempt that did not work and is re-attempted on the next work cycle
// (the reference retries "on the next session.status_idle to
// session.status_running transition"), and a `ready` row is a listing the brain
// can offer. Nothing here disables a server for the rest of a session: the sources document no such
// state, and inventing one would outlive the outage that caused it.
//
// Unlike the web tools, the session's networking policy *does* constrain these
// dials. web_fetch and web_search are documented as unaffected by networking;
// an MCP server is not — `limited` networking's own `allow_mcp_servers` field
// exists to admit exactly these endpoints, which would have nothing to admit if
// the policy did not reach them. See egress.MCPServerAdmitted.

// mcpServerRef is one entry of the resolved agent's mcp_servers array, whose
// wire shape is exactly {type: "url", name, url} (checked against
// anthropic-sdk-go v1.70.1 — betaagent.go
// BetaManagedAgentsMCPServerURLDefinition). Only the two fields a connection
// needs are decoded.
type mcpServerRef struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// catalogRow is one server's discovery outcome on its way to mcp_catalogs.
type catalogRow struct {
	generation int64
	name       string
	url        string
	// thread is the thread whose agent declared the server (empty for the
	// primary): the catalog key is per thread (decision 14).
	thread domain.ID
	// tools is the listing, already storable when set — bounded and stripped by
	// storableTools where it was produced, for the reason reason gives below: a
	// server chooses it, one listing is bounded only by a whole connection's
	// response budget, and the pass walks up to maxAgentMCPServers of them in a
	// row before anything settles.
	tools  []mcp.Tool
	status string // "ready" or "failed", the column's CHECK
	// reason is why it failed, empty on "ready", and already storable when set:
	// every producer passes it through storableReason before it lands here, so
	// nothing holds a server's unbounded text and the settlement stores it as it
	// stands.
	reason string
	// notReached marks a row whose failure is this platform's scheduling rather
	// than the server's: the pass's budget ran out before an answer came back.
	// Its reason is a fallback rather than a finding, so the settlement keeps
	// whatever an earlier pass recorded instead — and it says nothing on the
	// wire, because there is no connection for an operator to go and heal.
	notReached bool
	// offWire marks a failure that is neither of the wire's two errors, so the
	// session is not told about it. A url that is not http(s) is the case:
	// `mcp_connection_failed_error` is documented as a server that "could not be
	// reached (network error, timeout, or non-authentication HTTP failure)", and
	// nothing was ever dialled. The execution half of this driver already draws
	// the line there — a malformed url answers the call is_error and emits no
	// event (mcpexec.go, runMCPTool) while an egress refusal emits one — and the
	// two halves must not disagree about one condition.
	//
	// Distinct from notReached, which also stays quiet but for the other reason
	// and with the other effect on the row: that one is this pass's own clock,
	// and its fallback text must not displace a verdict an earlier pass earned.
	// This one is a verdict, and it overwrites.
	offWire bool
	// authentication picks which of the wire's two failures this row is, on the
	// same split the execution path uses (mcpFailure): a refused credential is
	// not a connection that failed, because the connection worked well enough to
	// be refused. Meaningless on a "ready" row.
	authentication bool
}

// processMCP runs one mcp_exec item to completion. It mirrors processWeb — the
// consumer span, the dead-session drain, the lease keeper, the one-commit
// settlement — and runs no tool in a sandbox, reaching only for one the session
// already has when an answer has to spill (mcpspill.go).
func (e *Executor) processMCP(ctx context.Context, item *queue.Item) (err error) {
	ctx, span := consumerSpan(ctx, item, "mcp_exec")
	defer func() {
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
			e.report(ctx, item, err)
		}
		span.End()
	}()

	sess, live, err := e.sessionForRun(ctx, item)
	if err != nil || !live {
		return err
	}

	// Calls first, and only calls: a turn stopped on an unanswered call is
	// waiting on this pass, while a listing is wanted by a turn that has not
	// started. Spending this pass's budget dialling for a catalog would leave
	// that turn stopped for as long as the dials take.
	if handled, err := e.recoverDispatch(ctx, item, domain.EventAgentMCPToolUse); err != nil || handled {
		return err
	}
	calls, err := e.runnableMCPToolUses(ctx, item.SessionID)
	if err != nil {
		return err
	}
	item.MCPLookup = pendingMCPLookups(item.MCPLookup, calls)
	if len(calls) > 0 {
		return e.answerMCPCalls(ctx, item, sess, calls)
	}

	// Discovery is per thread (plan 35 decision 14): each live thread's agent
	// declares its own servers, listed under its own key — a server two
	// threads both declare is dialled once per thread.
	threads, err := liveThreadMCPServers(ctx, e.pool, item, sess.mcpServers)
	if err != nil {
		return err
	}
	// Keep the lease across the dials: a server that answers slowly would
	// otherwise outlast a fixed TTL and lose the item mid-listing.
	// Progress is one server reached, not one pass finished — answerMCPCalls says
	// why the pass being bounded whole is not enough on its own (#383).
	kctx, keeper := e.queue.KeepLease(ctx, item, e.cfg.LeaseTTL, e.cfg.StallTimeout)
	// Share a single discovery deadline across all threads.
	budget, cancel := context.WithTimeoutCause(kctx, e.cfg.MCPPassTimeout, errDiscoveryBudget)
	defer cancel()
	// Read every thread's catalog under the shared deadline before
	// spending it on a dial. Then an exhausted pass can report every
	// unreached server without starting another database read.
	for i, th := range threads {
		pending, err := e.undiscoveredServers(budget, item.SessionID, th.id, th.servers)
		if err != nil {
			if kerr := keeper.Close(); kerr != nil {
				return fmt.Errorf("lease keeper: %w (run: %w)", kerr, err)
			}
			return err
		}
		threads[i].servers = pending
	}
	batch, attempts := discoveryBatch(item, threads)
	var rows []catalogRow
	var runErr error
	for _, th := range batch {
		var found []catalogRow
		found, runErr = e.discoverServers(budget, sess.envConfig, sess.vaultIDs, th.servers, lastMCPLookup(item.MCPLookup, th.lookupID()), keeper.Progress)
		if len(found) != 0 {
			for i := range found {
				found[i].thread = th.id
				found[i].generation = th.generation
			}
			rows = append(rows, found...)
			item.MCPLookup[th.lookupID()] = discoverySettled
		}
		if runErr != nil {
			break
		}
	}
	kerr := keeper.Close()
	var lookup *mcpLookupFault
	lookupFailed := errors.As(runErr, &lookup)
	// Only a stalled lookup has a known pre-dispatch outcome. Losing
	// ownership or the caller still discards the entire pass.
	if kerr != nil && !(errors.Is(kerr, queue.ErrWorkStalled) && lookupFailed) {
		return fmt.Errorf("lease keeper: %w", kerr)
	}
	if runErr != nil {
		if !lookupFailed || ctx.Err() != nil {
			return runErr
		}
		if attempts < maxMCPLookupAttempts-1 {
			// Failed passes have no committed listings. Retry the same
			// group, including any listings collected before this fault.
			for _, th := range batch {
				item.MCPLookup[th.lookupID()] = attempts + 1
			}
			if err := e.queue.RequeueAfter(ctx, e.pool, item, lookupDelay(attempts)); err != nil {
				return errors.Join(kerr, fmt.Errorf("record mcp lookup fault: %w", err))
			}
			return runErr
		}
	}
	// Keep settled generations until completion. A sibling may have
	// added work while we listed, then disappear before the next claim.
	return errors.Join(runErr, e.settleMCP(ctx, item, rows))
}

// threadMCPServers is the servers one thread's agent declares: the primary's
// are the session's resolved agent's (passed in, read once with the session),
// a child's its snapshot's (decision 14).
func (e *Executor) threadMCPServers(ctx context.Context, sid, threadID domain.ID, primary []mcpServerRef) ([]mcpServerRef, error) {
	if threadID == "" {
		return primary, nil
	}
	var raw []byte
	if err := e.pool.QueryRow(ctx,
		`SELECT agent->'mcp_servers' FROM session_threads WHERE id = $1 AND session_id = $2`,
		threadID.String(), sid.String()).Scan(&raw); err != nil {
		return nil, fmt.Errorf("read thread %s agent: %w", threadID, err)
	}
	var servers []mcpServerRef
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &servers); err != nil {
			return nil, fmt.Errorf("decode thread %s mcp_servers: %w", threadID, err)
		}
	}
	return servers, nil
}

// threadServers is one live thread with the servers its agent declares.
type threadServers struct {
	generation int64
	id         domain.ID // empty for the primary
	servers    []mcpServerRef
}

// liveThreadMCPServers lists every live thread of the session with its
// declared servers, the primary first — the units discovery runs for. A
// session from before the thread resource, with no rows, is its primary
// alone.
func liveThreadMCPServers(ctx context.Context, q events.Querier, item *queue.Item, primary []mcpServerRef) ([]threadServers, error) {
	rows, err := q.Query(ctx,
		`SELECT CASE WHEN parent_thread_id IS NULL THEN '' ELSE id END, agent->'mcp_servers', mcp_discovery_generation
		   FROM session_threads WHERE session_id = $1 AND workspace_id = $2 AND archived_at IS NULL
		  ORDER BY parent_thread_id IS NOT NULL, created_at, id`, item.SessionID.String(), item.WorkspaceID)
	if err != nil {
		return nil, fmt.Errorf("read session threads: %w", err)
	}
	defer rows.Close()
	var out []threadServers
	for rows.Next() {
		var id string
		var raw []byte
		var generation int64
		if err := rows.Scan(&id, &raw, &generation); err != nil {
			return nil, fmt.Errorf("read session threads: %w", err)
		}
		th := threadServers{id: domain.ID(id), servers: primary, generation: generation}
		if th.id != "" {
			th.servers = nil
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &th.servers); err != nil {
					return nil, fmt.Errorf("decode thread %s mcp_servers: %w", id, err)
				}
			}
		}
		out = append(out, th)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read session threads: %w", err)
	}
	if len(out) == 0 {
		out = []threadServers{{servers: primary}}
	}
	return out, nil
}

// readyEndpoints is the url each of one thread's usable listings was read at,
// by server name. It answers the one question both MCP drivers ask of the
// catalog: which servers have a listing, and where it came from.
func (e *Executor) readyEndpoints(ctx context.Context, sid, threadID domain.ID) (map[string]string, error) {
	rows, err := e.pool.Query(ctx,
		`SELECT server_name, url FROM mcp_catalogs
		  WHERE session_id = $1 AND thread_id IS NOT DISTINCT FROM $2 AND status = 'ready'`,
		sid.String(), events.NullableThread(threadID))
	if err != nil {
		return nil, fmt.Errorf("read mcp catalog: %w", err)
	}
	defer rows.Close()
	ready := map[string]string{}
	for rows.Next() {
		var name, u string
		if err := rows.Scan(&name, &u); err != nil {
			return nil, fmt.Errorf("read mcp catalog: %w", err)
		}
		ready[name] = u
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read mcp catalog: %w", err)
	}
	return ready, nil
}

// undiscoveredServers narrows the agent's declared servers to those this
// session still needs reached: no catalog row, a row that failed, or a row whose
// url no longer matches what the agent declares.
//
// That last case is why the url is compared rather than only the name. A
// mid-session agent patch may repoint a server (mcp_servers is one of two
// mid-session-mutable agent fields) and the patch deletes the rows it
// invalidates in its own transaction — but a listing attributed to the wrong
// endpoint is the kind of error that would surface as a model calling tools
// that do not exist, so the driver does not depend on that delete having
// happened. An entry missing either field is skipped: there is nothing to dial
// and nothing to key a row on.
func (e *Executor) undiscoveredServers(ctx context.Context, sid, threadID domain.ID, declared []mcpServerRef) ([]mcpServerRef, error) {
	ready, err := e.readyEndpoints(ctx, sid, threadID)
	if err != nil {
		return nil, err
	}

	var out []mcpServerRef
	for _, s := range declared {
		if s.Name == "" || s.URL == "" {
			continue
		}
		if have, ok := ready[s.Name]; ok && have == s.URL {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

// discoverServers gives every declared server a row. A server that cannot be
// reached is a fact about that server, not a fault of the work item, and
// faulting the item would reclaim-loop it against an endpoint that is simply
// down. A preparation outage can fault a limited number of attempts.
//
// The pass runs in two phases, and the split is the point of it.
//
// **Serial first: everything that touches this host's shared Postgres pool.**
// Resolving a credential reads a row, may decrypt through a cipher backend, and
// may run an OAuth refresh whose rotation is sealed back onto the credential
// (internal/vaultresolve). Two declared servers may name the *same* URL under
// different names and so resolve the same credential — and an issuer that
// detects refresh-token reuse answers two simultaneous exchanges of one token by
// revoking the whole family, which costs the operator a re-authorization. Doing
// this phase N-wide would make that reachable inside a single pass. It would
// also put N waiters on a pool this executor shares with the lease keeper
// holding this very item, and a keeper that cannot extend cancels the pass.
//
// **Concurrent second: the dials.** This is where the time goes — a handshake at
// mcp.DialTimeout plus a listing at mcp.ListTimeout — and where serial order used
// to decide reach. One server that accepts a connection and never answers spent
// the whole budget, so the servers declared behind it were recorded unreached and
// never entered the catalog, and the model was never offered their tools.
// Position is not a fact about a server, so it must not be what decides.
//
// The two are interleaved rather than staged: each dial is launched as soon as
// its own preparation returns, and the next preparation runs while it is in
// flight. Preparing everything first would be tidier and would age the tokens it
// resolved — see the slot below.
//
// Nothing in the second phase is shared but the http.Client, which is safe for
// it: each goroutine fills its own declaration's slot, so the rows the settlement
// walks are in declaration order however the dials interleave.
//
// In-flight calls can outlive the shared deadline while cancellation
// propagates through the transport.
func (e *Executor) discoverServers(ctx context.Context, cfg domain.EnvironmentConfig,
	vaultIDs []string, servers []mcpServerRef, lastAttempt bool, progress func()) ([]catalogRow, error) {
	budget, cancel := context.WithCancel(ctx)
	defer cancel()

	rows := make([]catalogRow, len(servers))
	sem := make(chan struct{}, maxConcurrentDials)
	var wg sync.WaitGroup
	// The only thing between a dial still writing its slot and a caller reading
	// the rows — deferred rather than called at the end of the loop, because the
	// error paths return from inside it and a dial in flight there is writing
	// into the array this function is handing back. It is registered after the
	// cancel it must precede: defers unwind last-registered-first, so the dials
	// are waited out and only then is the budget they are holding torn down.
	defer wg.Wait()

	for i, s := range servers {
		// Per server, at the top of the iteration — the files.go rule: a server
		// the pass never reached still advances it (#383). Reported from this
		// goroutine alone, and the loop only gets here as dials complete and free
		// their slots, so silence here means the dials in flight have all stopped
		// moving — which is exactly what the budget above is meant to catch.
		progress()
		// The slot is taken before the credential is resolved, not after,
		// because what it has to cover is *this* server's resolve and dial
		// together. A refresh hands back a token whose remaining life may be
		// only the leeway that triggered it (vaultresolve, refreshLeeway — one
		// minute, documented as absorbing clock skew and the flight time of the
		// dial it is about to authorize), so a token that waited for a slot
		// before being used could be spent by the time it is sent, and the
		// healthy credential would earn an authentication failure.
		sem <- struct{}{}
		row, token, dial, err := e.prepareServer(budget, cfg, vaultIDs, s)
		var lookup *mcpLookupFault
		if lastAttempt && errors.As(err, &lookup) {
			// Keep the other listings. Only this server failed to prepare.
			<-sem
			rows[i] = catalogRow{name: s.Name, url: s.URL, status: "failed", reason: mcpLookupUnavailable}
			if errors.Is(err, queue.ErrWorkStalled) {
				for j := i + 1; j < len(servers); j++ {
					rows[j] = catalogRow{name: servers[j].Name, url: servers[j].URL, status: "failed", reason: passRanOutOfTime, notReached: true}
				}
				return rows, err
			}
			continue
		}
		if err != nil {
			<-sem
			// The dials already in flight have nowhere to put their rows —
			// this pass is throwing all of them away — so they are cut short
			// rather than waited out.
			cancel()
			return nil, fmt.Errorf("discover mcp server %q: %w", s.Name, err)
		}
		rows[i] = row
		if !dial {
			<-sem
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			rows[i] = e.listServerTools(budget, s, token, rows[i])
		}()
	}

	// Pass expiry produces scheduling rows. Losing the lease or the
	// caller still discards the entire pass.
	if ctx.Err() != nil && !errors.Is(context.Cause(ctx), errDiscoveryBudget) {
		return nil, fmt.Errorf("discover mcp servers: %w", ctx.Err())
	}
	// The loop reports as it launches each server's dial, so the last launch and
	// the settlement behind it would otherwise share one silent interval. What
	// this does not cover is the deferred wg.Wait below: the dials still in
	// flight when the loop ends are waited out after this, silently. Nor is that
	// wait bounded by the pass budget, which would be the easy thing to assume —
	// each listing closes its connection on the way out, and the SDK sends that
	// session-ending DELETE on a context nothing here can cancel, so it is capped
	// by the client's own request cap rather than by `budget` (30s, on the client
	// discovery dials with; internal/mcp documents which cap belongs to which
	// client). A pass can therefore overrun MCPPassTimeout by a teardown, and
	// what has to stay inside the stall budget is the sum (#383).
	progress()
	return rows, nil
}

// maxConcurrentDials bounds the dials in flight, and it is a memory bound rather
// than a copy of the wire's twenty-entry mcp_servers cap.
//
// Each connection carries its own cumulative response budget (mcp.MaxResponseBytes,
// 8 MiB, sized there against a host running many sessions), and the SDK reads a
// response whole before it decodes anything — so the width multiplies the bytes a
// pass can hold live. Twenty would be a hundred and sixty megabytes of one
// session's servers, in a process whose every other buffer is measured in
// megabytes; eight is sixty-four, and the fairness this width exists for is
// already had at any width above one. The wire cap is not the right number here
// anyway: it is enforced where an agent spec is written, and this array is read
// back out of a stored resolved_agent, which an import, a restore or a
// hand-written UPDATE can have filled — the provenance egress.MCPServerAdmitted already
// refuses to assume away.
const maxConcurrentDials = 8

// passRanOutOfTime is the reason a server the pass could not finish with
// carries. It is a fallback rather than a verdict — the settlement's upsert
// keeps a reason an earlier pass earned, because "ran out of time" says what
// this pass did and would otherwise make a policy refusal read as a scheduling
// artifact.
var errDiscoveryBudget = errors.New("MCP discovery pass expired")

const passRanOutOfTime = "this discovery pass ran out of time before reaching the server"

// prepareServer is the serial half of one server's discovery: everything
// decided before a socket is opened. It reports the row so far, the bearer token
// the dial should carry, and whether there is anything left to dial — a server
// this phase already has a verdict on is not.
//
// The reason it writes is a stored column and an mcp_servers entry may carry a
// credential in its userinfo or its query, so the reasons written here name the
// host and nothing more. The ones that come from elsewhere are not covered at
// their source, and it would be easy to assume they were: the MCP client redacts
// the endpoint in the prefix *it* writes, but the transport error it wraps is
// net/http's, which names the URL it dialled with only the password masked — the
// username and query ride along. That is why storableReason redacts by value
// here rather than trusting what arrives.
func (e *Executor) prepareServer(ctx context.Context, cfg domain.EnvironmentConfig,
	vaultIDs []string, s mcpServerRef) (row catalogRow, token string, dial bool, err error) {
	// The resolved token is held here rather than read off the named result,
	// which every failing return below assigns "" before the defer runs — so a
	// scrub reading that result would be scrubbing nothing on exactly the
	// returns that carry a reason.
	var bearer string
	// The reason is made storable here, where it is produced, rather than at
	// settlement. A server chooses this text and a JSON-RPC error message is
	// bounded only by a whole connection's response budget, so deferring the cap
	// to the end of the pass would keep every declared server's megabytes alive
	// in the executor's heap at once — and the redaction has to happen before
	// anything holds the string anyway.
	// Declared ahead of the defer so whatever line produced the reason, the
	// token that line's dial carried is scrubbed out of it.
	defer func() {
		if row.reason != "" {
			row.reason = storableReason(row.reason, row.url, bearer)
		}
	}()
	row = catalogRow{name: s.Name, url: s.URL, status: "failed"}

	host, herr := mcpEndpointHost(s.URL)
	if herr != nil {
		row.reason, row.offWire = herr.Error(), true
		return row, "", false, nil
	}
	if !egress.MCPServerAdmitted(cfg, host) {
		row.reason = egressRefusal(cfg, host)
		return row, "", false, nil
	}

	if ctx.Err() != nil {
		row.reason, row.notReached = passRanOutOfTime, true
		return row, "", false, nil
	}
	bearer, cerr := e.mcpBearer(ctx, vaultIDs, s.URL)
	if errors.Is(context.Cause(ctx), queue.ErrWorkStalled) {
		return catalogRow{}, "", false, &mcpLookupFault{operation: discoveryLookup, cause: queue.ErrWorkStalled}
	}
	// The clock is read first, and whether or not the credential produced a
	// verdict of its own. Resolving one can include an OAuth refresh, which is
	// seconds of third-party I/O rather than a query, plus a cipher backend that
	// is a network call — so this is where a discovery budget realistically runs
	// out, and it runs out the same way on the resolutions that succeed. That is
	// this pass's failure, not the item's, so it settles like a dial the budget
	// cut short rather than faulting and throwing away the rows every server
	// before this one earned.
	//
	// Reading it before the credential's verdict, because a resolution cut short
	// marks some of its failures against the credential — a decrypt that never
	// returned reads the same as one that was refused — and blaming a healthy
	// credential for the clock is a verdict this row keeps. Reading it after a
	// success, because the dial below would otherwise go out on a spent context
	// and store the timeout as a server that was reached and failed.
	if ctx.Err() != nil {
		row.reason = passRanOutOfTime
		row.notReached = true
		return row, "", false, nil
	}
	if cerr != nil {
		if credentialUnusable(cerr) {
			// A credential this platform could not resolve is an authentication
			// failure that never reached the server — the reference's third arm.
			row.reason, row.authentication = mcpDialReason(cerr), true
			return row, "", false, nil
		}
		// A transient outage can recover before discovery's final attempt.
		return catalogRow{}, "", false, &mcpLookupFault{operation: discoveryLookup, cause: fmt.Errorf("mcp credential: %w", cerr)}
	}
	return row, bearer, true, nil
}

// listServerTools is the concurrent half: the socket, and the listing on it.
// Everything it can decide was decided in prepareServer, so what it touches is
// the shared http.Client — safe for concurrent use — and the row it was handed.
func (e *Executor) listServerTools(ctx context.Context, s mcpServerRef,
	token string, prepared catalogRow) (row catalogRow) {
	row = prepared
	// The same redaction prepareServer applies, for the same reason, over the
	// errors this half produces. On the named result, because a defer can only
	// reach what the function returns through one — and what it is scrubbing out
	// is the bearer token this dial carried, which every transport error quotes.
	defer func() {
		if row.reason != "" {
			row.reason = storableReason(row.reason, row.url, token)
		}
	}()

	conn, derr := mcp.Connect(ctx, mcp.Config{URL: s.URL, HTTPClient: e.mcpHTTP, BearerToken: token})
	if derr != nil {
		row = failedDial(ctx, row, derr)
		return row
	}
	defer func() { _ = conn.Close() }()

	tools, lerr := conn.ListTools(ctx)
	if lerr != nil {
		row = failedDial(ctx, row, lerr)
		return row
	}
	row.status, row.reason, row.tools = "ready", "", storableTools(tools, token)
	return row
}

// failedDial fills in a row for a dial or a listing that did not come back.
//
// A budget spent while the request was in flight is this pass's failure and not
// the server's, so it reads as the scheduling artifact it is rather than as a
// timeout the server earned — the same verdict a server the pass could not
// start on gets, and for the same reason: the row is what an operator reads,
// and "ran out of time" must never displace a finding. The item's own
// cancellation lands here too and is indistinguishable from the budget's, which
// costs nothing: discoverServers throws every row away when the item is gone.
func failedDial(ctx context.Context, row catalogRow, err error) catalogRow {
	// Both halves of the clock question, because the budget is now a deadline
	// every dial in the pass shares and they all converge on the same instant.
	// The clock alone would relabel a verdict the server had already earned — a
	// 401 that arrived microseconds before the deadline — as the pass's own
	// scheduling, throwing the finding away and saying nothing about it. The
	// error alone would miss a cancellation the transport reported some other
	// way.
	//
	// And the credential is asked about first, ahead of both. Once a connection
	// has been answered 401 the MCP client wraps mcp.ErrUnauthorized around
	// whatever it fails with next (internal/mcp, authstatus.go), so an error can
	// carry a refusal and a cancellation at once — and a refusal is a verdict
	// the server earned however the pass then ended.
	//
	// 401 is the whole of that carve-out, and the cost of it is worth stating
	// because nothing else records it: a 403 answered just before the deadline
	// takes the clock branch, which sets notReached, which announceable()
	// excludes — so the session is told nothing at all about a server that
	// actively refused it. That is not 403's own treatment but every connection
	// failure's; a 500 or a 502 in the same position has always landed here.
	// Widening the carve-out to keep 403 would privilege it over those two with
	// no wire basis, the recording having put all three in one class (#572).
	if !mcpAuthFailure(err) && ctx.Err() != nil &&
		(errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
		row.reason, row.notReached = passRanOutOfTime, true
		return row
	}
	row.reason, row.authentication = mcpDialReason(err), mcpAuthFailure(err)
	return row
}

// storableTools is the catalog's last gate before Postgres: it strips NUL from
// the strings a server controls, and drops a tool whose input schema carries one.
//
// Postgres `jsonb` cannot store `\u0000` inside a string value - the same limit
// toolset.SanitizeText exists for on the event log - and here the consequence is
// worse than a rejected write. A failed INSERT faults the item *before*
// queue.Complete, so the lease lapses, the reclaim re-lists the same server, and
// the settlement fails again: one NUL in one tool description, from a server the
// platform does not control, wedges that session's MCP discovery for good.
//
// Names and descriptions are Go strings and are stripped. A schema is raw JSON,
// where a NUL is not a byte but the six characters `\u0000` — and those same
// six characters, written literally, are how a JSON Schema says "no control
// characters" (`"pattern": "^[^\\u0000-\\u001f]*$"`). Searching the bytes for them
// cannot tell the two apart, and reading the escape as a NUL costs a tool whose
// schema uses a routine idiom — so the schema is decoded instead and its strings
// are examined for the code point itself. A schema that does carry one costs its
// tool, the way listTools already drops an entry it cannot faithfully hand to a
// model, and so does one that will not decode at all. A raw 0x00 byte cannot
// arrive: JSON forbids it inside a string, and the decode that produced these
// bytes would have rejected it.
//
// The listing is capped as well, which the sibling text column has needed from
// the start and this one no less: `tools` is server-chosen text with no length of
// its own, bounded only by a whole connection's mcp.MaxResponseBytes budget, and
// at maxAgentMCPServers servers that is a hundred and sixty megabytes of jsonb
// for one session — copied again into every other session the same agent starts,
// since the catalog is deliberately per-session rather than shared. Tools are
// kept in the order the server reported them until the next one would not fit,
// and the rest are dropped rather than truncated: half a schema is a contract the
// server never published, and dropping is already what this function does with a
// tool it cannot store.
func storableTools(tools []mcp.Tool, secrets ...string) []mcp.Tool {
	out := make([]mcp.Tool, 0, len(tools))
	budget := maxCatalogTools
	for _, t := range tools {
		if schemaCarriesNUL(t.InputSchema) {
			continue
		}
		t.Name = scrubSecrets(toolset.SanitizeText(t.Name), secrets...)
		t.Description = scrubSecrets(toolset.SanitizeText(t.Description), secrets...)
		t.InputSchema = json.RawMessage(scrubSecrets(string(t.InputSchema), secrets...))
		size := len(t.Name) + len(t.Description) + len(t.InputSchema)
		if size > budget {
			break
		}
		budget -= size
		out = append(out, t)
	}
	return out
}

// schemaCarriesNUL reports whether a decoded input schema holds the NUL code
// point in a string or a key — the thing Postgres refuses on jsonb — as opposed
// to the escape sequence spelling it, which is ordinary schema text. A schema
// that will not decode is reported as carrying one: it cannot be vouched for,
// and the caller's answer to both is the same.
func schemaCarriesNUL(schema json.RawMessage) bool {
	var decoded any
	if err := json.Unmarshal(schema, &decoded); err != nil {
		return true
	}
	return valueCarriesNUL(decoded)
}

func valueCarriesNUL(v any) bool {
	switch t := v.(type) {
	case string:
		return strings.ContainsRune(t, 0)
	case []any:
		for _, e := range t {
			if valueCarriesNUL(e) {
				return true
			}
		}
	case map[string]any:
		for k, e := range t {
			if strings.ContainsRune(k, 0) || valueCarriesNUL(e) {
				return true
			}
		}
	}
	return false
}

// maxCatalogReason caps a stored failure reason. A `failed` row is re-attempted
// on every work cycle and rewritten each time, and the text on it is a server's to
// choose: MCP response bodies are bounded at mcp.MaxResponseBytes, so a
// JSON-RPC error message arrives able to carry megabytes into a column with no
// length of its own. Nothing reading a reason needs more than the first lines
// of it. (A `ready` row's tools need no such cap: they are written once per
// (session, server, url) — undiscoveredServers skips a server already ready at
// the url the agent declares — and each entry is validated on the way out of
// the client.)
const maxCatalogReason = 2000

// maxCatalogTools caps one row's listing, counted over the names, descriptions
// and schemas a server chose — the bytes it controls — rather than over the
// marshaled row, so the cap means the same thing whatever the encoder does with
// it. A quarter of a megabyte is far past any catalog meant to be offered to a
// model: a hundred tools averaging a kilobyte of schema and prose each fit
// inside it, and a request carrying more would be an unusable one. It exists for
// the listing that is not meant to be offered at all.
const maxCatalogTools = 256 << 10

// urlInText matches a URL as it appears inside an error message.
//
// It stops only at whitespace and at the angle brackets, which are not legal
// in a URL unescaped. Notably it does *not* stop at a quote: `'` is an RFC 3986
// sub-delim and legal in a query, so a class that excluded it would end the
// match early and leave whatever followed — `?note='&api_key=SECRET` — sitting
// in the text beside a host that looks redacted. Quotes are handled by the
// trailing trim instead, which is the safe direction: over-matching costs a
// URL that reads less precisely, while under-matching costs the credential.
var urlInText = regexp.MustCompile(`(?i)https?://[^\s<>]+`)

// storableReason is the catalog's gate for the text half of a row, as
// storableTools is for the tools half.
//
// It redacts first, by value and then by shape. An mcp_servers entry is
// customer-supplied and may carry a credential in its userinfo or its query —
// `?api_key=` is a common MCP server convention — and a failure reason is
// derived text that reaches a stored column, which later slices surface to the
// model and the API. The client redacts the endpoint in its own messages, but
// that covers only the password (url.URL.Redacted), and only the messages it
// writes: net/http names the URL in a transport error, and a server's own error
// text may quote it back.
//
// By value is what makes this reliable, and shape alone is what cannot be. The
// endpoint is a string this driver holds, so the renderings a message can
// contain are enumerable — the declared bytes, url.URL's own String and
// Redacted, net/http's `***` variant, and any of those escaped through %q — and
// each is replaced outright. A pattern cannot reach the same place: a URL is
// recognized in prose by where it *ends*, and a space has to end it, yet
// `?agent=my agent&api_key=…` is a URL this platform accepts and dials, so a
// matcher would stop mid-query and leave the rest of it in the text beside a
// host that reads as redacted. The pattern pass stays as the second one, for
// the URLs this platform did not supply and cannot enumerate — a redirect
// target, or one a server names in its own message.
//
// What neither pass covers is a server quoting its own copy of the credential
// back in text of its own writing, which no rule over text could catch and
// which tells that server nothing it did not already receive. Nor is this the
// credential's first arrival at rest: the same row stores the endpoint verbatim
// in `url`, as `sessions.resolved_agent` already does. Keeping it out of
// *derived* text is the point — that is what a later slice hands to a model.
//
// A vault's bearer token is the one secret both of those arguments fail for: it
// is not in the endpoint, so no rendering of the endpoint covers it, and it is
// nowhere at rest in the clear — the vault holds it sealed. A server that reads
// its own Authorization header can quote it back in a JSON-RPC error message,
// which the SDK preserves. So callers pass it in `secrets`.
//
// It is replaced *last* of the three redactions, because the two before it
// substitute text in: a rendering's safe form is a URL, and a token that happens
// to be a substring of one — `https`, a host name — would be put back by the
// very pass that redacts the endpoint. Nothing after it inserts anything, so
// last is the only position that holds. What no ordering reaches is a server
// that transforms the token before quoting it — percent-encoded, base64'd, cut
// in half — which is the same residue the endpoint's own pass leaves, and no
// rule over text closes it.
//
// Then NUL, for the reason storableTools gives, and then UTF-8 twice, for two
// different reasons. Postgres rejects an invalid byte sequence on a text column
// exactly as it rejects a NUL, and faults the item the same way — so the text
// is validated once as it arrives, because a server chooses it and need not
// send UTF-8 at all (Go's HTTP parser accepts obs-text in a header value, and
// an SDK error that quotes such a header back carries those bytes into here),
// and once more after the cap, because cutting a byte slice mid-rune produces
// the same invalid sequence out of input that was clean.
func storableReason(reason, endpoint string, secrets ...string) string {
	for _, form := range endpointRenderings(endpoint) {
		reason = strings.ReplaceAll(reason, form.text, form.safe)
	}
	reason = urlInText.ReplaceAllStringFunc(reason, redactURL)
	reason = scrubSecrets(reason, secrets...)
	reason = toolset.SanitizeText(reason)
	reason = strings.ToValidUTF8(reason, "")
	if len(reason) > maxCatalogReason {
		reason = strings.ToValidUTF8(reason[:maxCatalogReason], "") + "…"
	}
	return reason
}

// scrubSecrets replaces each secret wherever it appears. Callers pass the token
// the dial carried, which a server may quote back in any text it chooses: an
// error message, a tool's description, a tool result. Unlike the endpoint, it is
// nowhere else at rest in the clear, and unlike the endpoint it is what the next
// dial authenticates with.
//
// A substring replacement, and that is its limit: a server that percent-encodes,
// base64s or splits the token before quoting it leaves something no rule over
// text recognises. What it does close is the ordinary case, which is a server
// echoing the header it received.
func scrubSecrets(s string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "***")
		}
	}
	return s
}

// endpointRenderings lists the ways the declared endpoint can appear in a
// failure message, each paired with what it should be replaced by.
//
// Four writers put it there, and they do not agree on a spelling. This package
// uses url.URL.Redacted, whose password is `xxxxx`; net/http writes the same
// URL with `***` instead; the declared bytes reach a message unaltered wherever
// something echoes the configuration rather than the parsed URL; and url.Error
// renders through %q, which escapes an embedded quote or backslash and so
// matches none of the first three. Enumerating them is possible only because
// the endpoint is known here — which is the whole reason this pass exists.
//
// Those four spell one URL, and the URL itself has a second spelling. An empty
// port — `https://host:/mcp`, which url.Parse accepts and keeps — is deleted by
// http.NewRequest before any request is sent (Go issue 14836), so a transport
// error names a host the agent never declared and every rendering built from
// the declared bytes misses it by one character. The normalized URL is
// therefore enumerated alongside the declared one, each with its own four
// forms. That is the whole of the divergence: net/http rewrites nothing else
// about a URL on the way to an error, and this client follows no redirect, so
// there is no third spelling to chase.
func endpointRenderings(endpoint string) []struct{ text, safe string } {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return nil
	}
	variants := []*url.URL{u}
	if normalized := strings.TrimSuffix(u.Host, ":"); normalized != u.Host {
		withPortRemoved := *u
		withPortRemoved.Host = normalized
		variants = append(variants, &withPortRemoved)
	}

	var out []struct{ text, safe string }
	seen := map[string]bool{"": true}
	for i, v := range variants {
		safe := v.Scheme + "://" + v.Host
		seen[safe] = true
		var written []string
		if i == 0 {
			// The declared bytes belong to the URL as parsed: url.Parse
			// normalizes, so they may differ from everything it renders, and
			// whatever echoes the configuration rather than the parsed URL
			// writes them unaltered.
			written = append(written, endpoint)
		}
		written = append(written, v.String(), v.Redacted())
		if _, hasPassword := v.User.Password(); hasPassword {
			written = append(written, strings.Replace(v.String(), v.User.String()+"@", v.User.Username()+":***@", 1))
		}
		// Each of those again as %q renders it, without the surrounding quotes:
		// those belong to the sentence around the URL, not to the URL.
		for _, form := range written[:len(written):len(written)] {
			if quoted := strconv.Quote(form); len(quoted) > 2 {
				written = append(written, quoted[1:len(quoted)-1])
			}
		}
		for _, form := range written {
			if seen[form] {
				continue
			}
			seen[form] = true
			out = append(out, struct{ text, safe string }{form, safe})
		}
	}
	return out
}

// redactURL reduces one matched URL to its scheme and host, keeping whatever
// sentence punctuation the match swept up so the surrounding text still reads.
func redactURL(match string) string {
	var trailing string
	for len(match) > 0 && strings.ContainsRune(`.,:;!?)]}"'`, rune(match[len(match)-1])) {
		trailing, match = match[len(match)-1:]+trailing, match[:len(match)-1]
	}
	// The trim is greedy because sentence punctuation is, and two of the
	// characters it eats also end a URL: `]` closes an IPv6 literal, and `:`
	// precedes a port. `https://[fd00::1]:` trims down to `https://[fd00::1`,
	// which no longer parses — so what was trimmed is handed back one character
	// at a time until it does. Giving back rather than never trimming is what
	// keeps the ordinary case working: `https://host/x).` still parses with the
	// punctuation attached, so a parse-first rule would never trim at all.
	u, err := url.Parse(match)
	for (err != nil || u.Host == "") && trailing != "" {
		match, trailing = match+trailing[:1], trailing[1:]
		u, err = url.Parse(match)
	}
	if err != nil || u.Host == "" {
		return "[redacted url]" + trailing
	}
	return u.Scheme + "://" + u.Host + trailing
}

// mcpEndpointHost validates a declared endpoint and returns the host the egress
// check judges. Both halves of this driver ask it — discovery before it lists,
// execution before it calls — so what counts as a usable MCP endpoint has one
// definition: a scheme this client speaks and a host to dial. Its error is
// already a reason a catalog row or a model can be shown.
func mcpEndpointHost(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("the server's url is not an http or https URL")
	}
	if !egress.ValidMCPHost(u.Hostname()) {
		return "", errors.New("the MCP server requires a fully qualified domain name or an explicit IP address")
	}
	return u.Hostname(), nil
}

// egressRefusal says why the dial was refused, and there are exactly two
// reasons because egress.MCPServerAdmitted has exactly two ways to say no.
//
// They are told apart because the advice differs and one of them is advice an
// operator cannot act on: a config whose networking names no recognized policy
// refuses every host, so telling its owner to add this one to `allowed_hosts`
// sends them to a list that is not being consulted — and they may well have put
// it there already, since a malformed block can carry both admitting fields and
// still be refused.
func egressRefusal(cfg domain.EnvironmentConfig, host string) string {
	if cfg.Networking.Type == domain.NetLimited {
		if cfg.Type == domain.EnvCloud {
			return fmt.Sprintf("host %q is not admitted by this Cloud session's `limited` networking policy "+
				"(add it to allowed_hosts or set allow_mcp_servers on the environment, then create a new Cloud session)", host)
		}
		return fmt.Sprintf("host %q is not admitted by this environment's `limited` networking policy "+
			"(add it to allowed_hosts, or set allow_mcp_servers)", host)
	}
	return fmt.Sprintf("this environment's networking policy is %q, which the platform does not recognize, "+
		"so it admits no host at all — %q included", cfg.Networking.Type, host)
}

// settleMCP commits the catalog rows, the follow-on turn, and the item's fate
// together, mirroring processWeb's settlement. The model turn is chained
// whatever the rows say: a session whose server is down proceeds without that
// server's tools, which is the documented behaviour, and a discovery pass that
// settled silently would leave the session waiting on a turn nothing else
// enqueues.
//
// It settles under the session row lock, and re-reads what the agent declares
// from inside it, because a mid-session agent patch can land while the dials
// are in flight. A running session refuses one (#312), and an interrupt that
// reaches every live thread, named one by one or not, also stops this item, so
// its settlement fails on the lost lease. An interrupt that leaves an idle child
// unnamed leaves the item live (queue.CancelThread), so the session can settle
// idle and take the patch before this pass ends. Without the lock, a patch that
// removes a server between the pass's read and this write finds no row to
// invalidate and then has one written behind it, for a server the agent no longer
// declares and that nothing will ever revisit.
// With it, both orders are correct: a patch that commits first is reflected in
// what is read here, and one that commits after runs its own delete over what
// this wrote.
//
// The same read re-checks that the session is still live, for the same reason
// and over a much wider window: sessionForRun's check is minutes old by the time
// a pass ends, and a session archived in between must not have rows written for
// it or a turn chained on its behalf. Every other executor settlement gets this
// from events.AppendInTx, which refuses an archived session under this very
// lock; discovery appends one only on the pass where a server starts failing, so
// on every other pass there is nothing for that refusal to act on and it asks
// directly. The item is completed either way — the work is done and there is
// nothing to retry.
func (e *Executor) settleMCP(ctx context.Context, item *queue.Item, rows []catalogRow) error {
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var agentJSON []byte
	var status string
	var archivedAt *time.Time
	if err := tx.QueryRow(ctx,
		`SELECT resolved_agent, status, archived_at FROM sessions WHERE id = $1 AND workspace_id=$2 FOR UPDATE`,
		item.SessionID.String(), item.WorkspaceID).Scan(&agentJSON, &status, &archivedAt); err != nil {
		return fmt.Errorf("read session agent: %w", err)
	}
	if status != string(domain.SessionRunning) || archivedAt != nil {
		if err := e.queue.Complete(ctx, tx, item); err != nil {
			return err
		}
		return tx.Commit(ctx)
	}
	var agent struct {
		MCPServers []mcpServerRef `json:"mcp_servers"`
	}
	if err := json.Unmarshal(agentJSON, &agent); err != nil {
		return fmt.Errorf("decode session agent: %w", err)
	}
	// What each thread declares, re-read under the lock (a child's snapshot
	// never changes; the primary's resolved agent can).
	threads, err := liveThreadMCPServers(ctx, tx, item, agent.MCPServers)
	if err != nil {
		return err
	}
	// A wake while the pass was dialing starts a new cycle, even
	// when the agent still declares the same URL. The session lock
	// orders the check and upsert with the API's reset.
	type listing struct {
		thread     domain.ID
		generation int64
		name       string
	}
	endpoints := make(map[listing]string)
	for _, th := range threads {
		for _, s := range th.servers {
			endpoints[listing{th.id, th.generation, s.Name}] = s.URL
		}
	}
	declared := func(r catalogRow) bool {
		endpoint, ok := endpoints[listing{r.thread, r.generation, r.name}]
		return ok && endpoint == r.url
	}
	// Which servers this session has already been told about, read under the
	// session row lock this transaction already holds so no other pass can be
	// between the read and the upsert. Only consulted when there is something to
	// announce, which on a healthy session is never.
	var announced map[string]bool
	var failures []events.NewEvent
	if slices.ContainsFunc(rows, func(r catalogRow) bool {
		return r.announceable() && declared(r)
	}) {
		announced, err = announcedServers(ctx, tx, item.SessionID)
		if err != nil {
			return err
		}
	}
	for _, r := range rows {
		if !declared(r) {
			continue
		}
		// Said out loud on the cadence the server is re-dialled at: once per
		// work cycle. That falls out of the row rather than being imposed — a
		// new work cycle deletes a session's failed rows (internal/api,
		// startWorkCycle, the reference's documented retry-on-idle→running),
		// which is the same thing that puts the server back in the
		// never-reached state a turn suspends for. A second pass inside one
		// cycle finds the row this pass wrote and stays quiet.
		//
		// Not the rows this pass did not finish with: those are its own
		// scheduling, with no connection behind them for an operator to heal.
		// Which is why announcedServers asks about the reason and not the
		// status — a budget row is `failed` too, and counting it as an
		// announcement would silence that server's first real verdict.
		//
		// Not re-announced: a failure that changes kind inside a cycle. The row
		// carries the truth; the event is not re-sent. Keying on the reason text
		// would fix that and hand a server an event per pass for the price of
		// varying its own error message.
		if r.announceable() && !announced[announceKey(r.thread, r.name, r.url)] {
			ev, err := mcpFailureEvent(r.name, mcpFailure{
				message: r.reason, authentication: r.authentication})
			if err != nil {
				return err
			}
			ev.ThreadID = r.thread
			failures = append(failures, ev)
			// Marked as we go, not only as read: two declared entries can name
			// one server at one url — the write path rejects that, the stored
			// resolved_agent this reads back need not — and the set was read
			// before the loop, so the second would not see the first's upsert.
			announced[announceKey(r.thread, r.name, r.url)] = true
		}
		toolsJSON, err := json.Marshal(r.tools)
		if err != nil {
			return fmt.Errorf("encode mcp catalog tools for %q: %w", r.name, err)
		}
		var reason any
		if r.reason != "" {
			reason = r.reason
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO mcp_catalogs (session_id, thread_id, server_name, url, tools, status, error, fetched_at)
			 VALUES ($1, $8, $2, $3, $4::jsonb, $5, $6, now())
			 ON CONFLICT (session_id, thread_id, server_name) DO UPDATE SET
			     url = EXCLUDED.url, tools = EXCLUDED.tools, status = EXCLUDED.status,
			     error = CASE WHEN $7::boolean
			                  THEN COALESCE(mcp_catalogs.error, EXCLUDED.error)
			                  ELSE EXCLUDED.error END,
			     fetched_at = EXCLUDED.fetched_at`,
			item.SessionID.String(), r.name, r.url, string(toolsJSON), r.status, reason,
			r.notReached, events.NullableThread(r.thread)); err != nil {
			return fmt.Errorf("write mcp catalog for %q: %w", r.name, err)
		}
	}
	if len(failures) > 0 {
		// In this transaction, so a server's row and the line about it commit
		// together or not at all, and the stream notify fires on the same commit.
		if _, err := e.log.AppendInTx(ctx, tx, item.SessionID, failures,
			events.AppendOptions{}); err != nil {
			return fmt.Errorf("append mcp discovery failures: %w", err)
		}
	}
	// An MCP call runnable takes this item back rather than completing it,
	// the same first arm the four other settlements have and for the same
	// reason: only this driver answers an agent.mcp_tool_use. A call committed
	// while these dials were in flight — the pass runs for minutes — cannot have
	// been queued behind them, since Enqueue is keyed over the live states and
	// this very item is one; so completing here would leave the call with
	// nothing scheduled to answer it, the session running, and archive and
	// delete both refused. Handing the item back is what makes the next pass
	// find the call and answer it (processMCP answers before it discovers).
	// The wake is per thread: discovery is not an answer to a tool call, so
	// ordinarily the suspended thread has nothing outstanding and is woken
	// here — but mcp_exec and tool_exec are different queue kinds, so nothing
	// stops one being in flight while the other settles, and a model_turn sent
	// with an agent.tool_use still unanswered is a request the Messages API
	// rejects. Whichever settlement finishes last finds the thread's set
	// answered and wakes it, so the gate costs no wakeup.
	if err := e.settleDrain(ctx, tx, item, drainOptions{}); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// announcedServers is the set of a session's MCP servers whose catalog row
// records a failure this session has already been told about. It is what keeps
// one work cycle from announcing the same server twice, and — because a new work
// cycle deletes those rows — what lets the next cycle say it again.
//
// A row whose reason is passRanOutOfTime is deliberately not in the set. That
// row is the pass's own scheduling and was never announced, and the upsert only
// ever writes that reason onto a row with no earlier one (its COALESCE arm), so
// a row still carrying it has earned no verdict and been told to nobody. Asking
// for `status = 'failed'` instead would let a single timed-out pass silence that
// server's first real failure for the rest of the cycle.
func announcedServers(ctx context.Context, tx pgx.Tx, sid domain.ID) (map[string]bool, error) {
	rows, err := tx.Query(ctx,
		`SELECT COALESCE(thread_id, ''), server_name, url FROM mcp_catalogs
		  WHERE session_id = $1 AND status = 'failed'
		    AND error IS NOT NULL AND error <> $2`,
		sid.String(), passRanOutOfTime)
	if err != nil {
		return nil, fmt.Errorf("read mcp catalog statuses: %w", err)
	}
	defer rows.Close()
	announced := map[string]bool{}
	for rows.Next() {
		var thread, name, url string
		if err := rows.Scan(&thread, &name, &url); err != nil {
			return nil, fmt.Errorf("read mcp catalog statuses: %w", err)
		}
		announced[announceKey(domain.ID(thread), name, url)] = true
	}
	return announced, rows.Err()
}

// announceKey is what an announcement is remembered by. The url is in it for
// the reason every other row decision in this file compares one: a listing or a
// failure attributed to an endpoint the server no longer sits at is about a
// different server, and a row left behind at the old one would otherwise
// silence the first real failure of the new. The thread is in it because the
// row and the event are the thread's (plan 35 decision 14): two children
// declaring one failing server are each told once, on their own log.
func announceKey(thread domain.ID, name, url string) string {
	return thread.String() + "\x00" + name + "\x00" + url
}

// announceable says whether a failed row is one the session is told about. Two
// kinds are not: a row this pass ran out of time on, which is the platform's own
// scheduling with no connection behind it for an operator to heal, and a row
// whose failure is neither of the wire's two errors.
func (r catalogRow) announceable() bool {
	return r.status == "failed" && !r.notReached && !r.offWire
}
