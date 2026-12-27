// Package executor is the hands' consumer: it pulls tool_exec work from the
// queue, runs the built-in toolset inside the session's sandbox, and appends
// the agent.tool_result events the brain resumes on. Platform-managed cloud
// and customer BYOC are the same pull protocol at two deployment points; this
// is the platform-managed one, embedding the Docker sandbox provider.
//
// tool_exec is the loop this package is named for but not the whole of it. The
// same process claims additional kinds. Two run in the executor's own process with no sandbox at all: web_exec
// (webwork.go — web_fetch and web_search, for BOTH environment kinds, since the
// reference's worker implements only the six sandbox tools) and mcp_exec
// (mcpwork.go for the discovery that fills mcp_catalogs, mcpexec.go for the
// call itself, mcpspill.go for an answer too large to inline, mcpcred.go for
// the credential — likewise both kinds, since only this platform's driver
// answers an MCP call). The harvest kinds (harvest.go) serve cloud
// sessions alone and snapshot the deliverables out of the sandbox — to open
// an outcome-grading cycle, or simply because the session went idle
// (docs/plan/38) — and a self_hosted sandbox has no file lane to read.
// What goes INTO a sandbox lives beside them — skills.go, files.go, repos.go
// and repoclone.go (go-git, so no git binary is a runtime dependency). As the
// package initializes, clonetransport.go installs go-git's HTTP client for the
// whole process, so a clone can tell the git host's failures (plan 66): every
// binary that imports the package gets it, and go-git then refuses an
// endpoint that names its own CA bundle, client certificate, proxy or
// InsecureSkipTLS.
//
// This package also owns the sandbox's lifecycle, which no work item triggers.
// reaper.go is the single owner of sandbox destruction on four tiers (a session
// deleted, archived or terminated, plus an idle tier past a configured TTL),
// and checkpoint.go captures a session's durable state to object storage before
// the idle tier destroys it, restoring it into a fresh sandbox on the next
// provision. Both are here because this is the only process holding the sandbox
// provider, and both are per-endpoint rather than coordinated: an executor sees
// only its own daemon or namespace, and reaping is idempotent.
//
// The loop mirrors the brain's: Claim the oldest tool_exec item (reclaiming an
// expired lease), do the work, hand the item back. The brain, when a turn stops
// for a built-in tool, commits the agent.tool_use intents and enqueues one
// tool_exec item; this executor answers every unanswered agent.tool_use for the
// session, then — once the set is complete — enqueues the model_turn that wakes
// the brain to continue. A memory checkpoint commits the finished prefix
// under the running claim. The final drain schedules any remaining work
// and releases the item in one transaction under the session row lock.
//
// A lease serializes live owners. The session log records a possible
// write before dispatch. On lease loss, a replacement closes unanswered
// writes with an unknown-outcome error and pauses their threads. Reads
// and failures before dispatch remain eligible for retry.
package executor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gatetoken"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/skills"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/telemetry"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/vaultresolve"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/webtool"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/webtool/jina"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/webtool/tavily"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// tracerName is the executor's OTel instrumentation scope.
const tracerName = "github.com/OpenSDLC-Dev/managed-agent-platform/internal/executor"

// Config tunes the loop. Image is the sandbox base image (a deployment choice —
// the wire's environment config has no image field). LeaseTTL must comfortably
// exceed toolset.MaxTimeout: the lease keeper renews at TTL/3 while a tool runs,
// but the TTL is also the window a crashed executor's work waits before another
// reclaims it.
type Config struct {
	Image         string
	PackageImages PackageImages
	Workdir       string
	LeaseTTL      time.Duration
	PollInterval  time.Duration
	// StallTimeout bounds how long a claimed item may make no progress before
	// the lease keeper gives up on it — cancelling the work and leaving the
	// lease to lapse, so another executor reclaims it (#383). Progress is a
	// step finishing, not a byte moving, so it must clear the longest single
	// step a healthy run takes: toolset.MaxTimeout for one `bash`, a 500 MB
	// mount, a wait on the session lock behind another goroutine's checkpoint
	// capture, a cold image pull, or a CheckpointMaxBytes restore — provisioning
	// reports between those, so they are separate intervals rather than one sum.
	// The check rides the keeper's renewal tick, so detection lands somewhere in
	// [stall, stall+LeaseTTL/3]. Set it under the longest step and the item does
	// not merely retry: every reclaim re-runs that step and cancels at the same
	// point, so the session waits on a loop nothing breaks — which is why the
	// binary floors the configured value above toolset.MaxTimeout (a tool at its
	// cap is killed and answers *after* it) and a deployment whose object store
	// is far away should raise it well past that. It bounds
	// *silence*, never duration — an item that keeps finishing steps runs as
	// long as it likes. Not an off switch: a wedged sandbox call is what left
	// an executor stuck with no recovery at all, so 0 takes the default
	// (EXECUTOR_STALL_TIMEOUT).
	StallTimeout time.Duration
	// ReapInterval paces the sandbox reaper (reaper.go): one sweep of this
	// endpoint's owned sessions per interval (EXECUTOR_REAP_INTERVAL; 0 takes
	// the 60s default). It is the worst case for teardown, no longer the usual
	// one — a session's end also kicks the sweep (ReapKickConn below) — and
	// nothing else destroys sandboxes, so there is no off switch: a deployment
	// that wants slower reaping sets it longer.
	ReapInterval time.Duration
	// ReapKickConn describes the one connection the reap kick listens on, held
	// outside the pool for as long as Run lasts so it stays clear of the
	// nested-acquisition budget cmd/executor's pool floor guards (plan 48).
	// A parsed config rather than a DSN because the pool's is the only one
	// that is correct: pgxpool.ParseConfig consumes the pool_* options a
	// DATABASE_URL may carry, while pgx.ParseConfig leaves them in the startup
	// packet, where the server rejects them as unknown settings and the
	// listener never connects at all. Pass the pool's own — see cmd/executor.
	// Nil leaves the listener unstarted and teardown paced by ReapInterval
	// alone, which is what every deployment had before the kick: a deployment
	// that cannot spare the connection loses latency and nothing else.
	ReapKickConn *pgx.ConnConfig
	// CheckpointMaxBytes budgets a workspace checkpoint (checkpoint.go): ONE
	// measure on both sides — the framed, uncompressed tar stream, metered as
	// capture writes it and again as restore decompresses it — so a capture
	// that fits is arithmetically guaranteed to restore
	// (EXECUTOR_CHECKPOINT_MAX_BYTES; 0 takes the 2 GiB default). Over
	// budget, the TTL tier reaps without a checkpoint — an agent must not
	// pin its sandbox immortal by filling the disk (plan 24 D8).
	CheckpointMaxBytes int64
	// SandboxIdleTTL arms the reaper's idle tier (plan 24 slice 5): an idle
	// cloud session whose last activity is older than this is checkpointed and
	// its sandbox reaped — unless it still owes work (a queued/starting/active
	// work item) or an unanswered confirmation ask (HITL-idle is mid-turn).
	// Zero disables the tier — deliberately, so a hand-built test Config never
	// reaps by surprise; cmd/executor resolves the unset env to the 24h
	// default (EXECUTOR_SANDBOX_IDLE_TTL; 0 there disables too). A blob-less
	// executor disables the tier at startup regardless: reaping without the
	// means to checkpoint would silently discard workspaces.
	SandboxIdleTTL time.Duration
	// Hardening is the containment every session's sandbox is created with —
	// cgroup limits, capability drops, optionally a uid and a read-only root
	// (#65). The zero value hardens nothing, which is what a test that builds a
	// Config by hand wants; cmd/executor resolves the platform's defaults from
	// the environment (sandbox.HardeningFromEnv), so every deployment gets them.
	Hardening sandbox.Hardening
	// cmd/executor requires both settings. Every cloud sandbox goes through
	// the gate for address filtering, host policy and credential substitution.
	ControlplaneURL string
	GateImage       string
	// OTelEndpoint and OTelInsecure are the deployment's OTLP collector config,
	// threaded into each session's gate container so its egress_request spans
	// export to the same collector as the executor (the gate is a separate process
	// that does not inherit this executor's environment). Empty OTelEndpoint =
	// no collector; the gate runs without an exporter.
	OTelEndpoint string
	OTelInsecure bool
	// The web tools' backends (docs/plan/15_web-tools.md). An unconfigured
	// tool answers with an is_error result naming what is missing, so the
	// misconfiguration surfaces to an operator instead of masking the tool.
	// web_search needs TavilyAPIKey; web_fetch needs JinaAPIKey OR an explicit
	// WebFetchBaseURL (the Reader protocol works keyless — a keyless proxy, or
	// the public free tier named deliberately — but with neither set, a bare
	// install must not silently egress model-chosen URLs to a public third
	// party). The base URLs point at Tavily-protocol / Jina-Reader-protocol
	// endpoints; empty resolves to the adapters' public defaults.
	TavilyAPIKey     string
	JinaAPIKey       string
	WebSearchBaseURL string
	WebFetchBaseURL  string
	// WebAllowedDomains, when non-empty, is the operator-side allowlist for
	// the web tools (#225): web_fetch may reach only these hosts, and a
	// search hit whose source is outside them is dropped. Entries use the
	// same grammar as the wire's allowed_hosts (a bare hostname, an IPv4
	// literal, or a "*."-prefixed wildcard that never matches the apex —
	// egress.HostSet, the one matcher). Empty means unrestricted: the
	// reference has per-tool allowed domains, but no wire field carries
	// them, so this knob is platform-native (docs/DIVERGENCES.md).
	WebAllowedDomains []string
	// The clone budgets for github_repository mounts (plan 25 decision 1).
	// The spool a clone lands in sits on executor-local disk, outside the
	// sandbox's own storage hardening, so one unbounded repository could
	// exhaust the executor and disrupt unrelated sessions. RepoCloneMaxBytes
	// is metered as bytes land — over the tree and its tar together — and
	// RepoCloneTimeout bounds one repository's clone; both surface as
	// tolerated clone failures (too_large / timeout), never as a failed run.
	RepoCloneTimeout  time.Duration
	RepoCloneMaxBytes int64
	// PackageInstallTimeout is the Exec deadline for ONE manager's install of
	// the environment's config.packages (packages.go): six managers is six
	// budgets, not one shared between them, because each is a separate silent
	// interval the stall bound must clear. It defaults to toolset.MaxTimeout —
	// the longest step the default stall budget already clears — so raising it
	// far enough that one manager's budget becomes the longest step past the
	// stall budget (default 30m) refuses startup until EXECUTOR_STALL_TIMEOUT
	// rises with it (EXECUTOR_PACKAGE_INSTALL_TIMEOUT; plan 40 decision 5). Past
	// it the install is killed and surfaces as a session.error with reason
	// `timeout`, never as a failed run.
	PackageInstallTimeout time.Duration
	// MCPPassTimeout bounds one mcp_exec pass — the discovery half across all of
	// the session's MCP servers, and the execution half across all of a turn's
	// outstanding calls — for the reason the clone budgets exist: both walk
	// third-party endpoints serially, so an unbounded pass would occupy
	// an execution slot indefinitely. Neither
	// half fails the run when it runs out: a server discovery does not reach is
	// a tolerated failed row, and a call execution does not make stays
	// outstanding and keeps the item, which comes back to finish it.
	MCPPassTimeout time.Duration
}

// DefaultStallTimeout is the budget an operator who sets none gets, shared with
// the BYOC worker rather than written out twice (toolset.DefaultStallBudget).
//
// Exported because cmd/executor must check the budget an operator will actually
// get. A floor that only guards the value they typed is no floor at all: raising
// EXECUTOR_REPO_CLONE_TIMEOUT past this default rebuilds the reclaim loop while
// EXECUTOR_STALL_TIMEOUT is left unset (#383).
const DefaultStallTimeout = toolset.DefaultStallBudget

// stallFault folds the error a cut-short run came back with into the stall
// sentinel, for every lane that settles one.
//
// Both are needed and neither substitutes for the other: queue.ErrWorkStalled is
// what an operator (and a test) matches on, while the run's error is the only
// place the tool_use the stall cut short is written down. Choosing between them
// — which is what the obvious cmp.Or does — silently drops the sentinel in the
// ordinary case, since a stall usually cancels a call in flight and so usually
// has a cause (#383).
func stallFault(kerr, cause error) error {
	if cause == nil {
		return kerr
	}
	return fmt.Errorf("%w (run: %w)", kerr, cause)
}

func (c Config) withDefaults() Config {
	if c.Image == "" {
		c.Image = "debian:stable-slim"
	}
	if c.LeaseTTL <= 0 {
		c.LeaseTTL = 15 * time.Minute
	}
	if c.PollInterval <= 0 {
		c.PollInterval = 500 * time.Millisecond
	}
	if c.StallTimeout <= 0 {
		c.StallTimeout = DefaultStallTimeout
	}
	if c.ReapInterval <= 0 {
		c.ReapInterval = time.Minute
	}
	if c.CheckpointMaxBytes <= 0 {
		c.CheckpointMaxBytes = 2 << 30
	}
	if c.RepoCloneTimeout <= 0 {
		c.RepoCloneTimeout = 5 * time.Minute
	}
	if c.RepoCloneMaxBytes <= 0 {
		c.RepoCloneMaxBytes = 1 << 30
	}
	if c.PackageInstallTimeout <= 0 {
		c.PackageInstallTimeout = toolset.MaxTimeout
	}
	if c.MCPPassTimeout <= 0 {
		c.MCPPassTimeout = 5 * time.Minute
	}
	return c
}

// Executor consumes tool_exec work over one Postgres pool and one sandbox
// provider.
type Executor struct {
	pool     *pgxpool.Pool
	log      *events.Log
	queue    *queue.Queue
	provider sandbox.Provider
	// Only set on the run-local copy. A remote MCP call can finish without
	// its optional spill, but that write needs the same fence as tool_exec.
	onBackendStop func(context.CancelFunc) func() bool
	// blobs sources skill archives for materialization; nil (a storage-less
	// deploy) skips materialization with a log line, never a fault.
	blobs blob.Store
	// cipher opens the sealed authorization token of a github_repository
	// resource so the executor can clone it (plan 25 decision 2). Nil means
	// no cipher is configured — a deployment the control plane already
	// refuses repo-bearing creates on, so a repo reaching here surfaces as a
	// tolerated clone failure rather than a silent skip.
	cipher secrets.Cipher
	cfg    Config
	// searcher and fetcher are the web tools' backends (webwork.go). Nil means
	// unconfigured — the tool answers with an is_error naming what is missing.
	// The fetcher needs either a key or an explicit base URL: the Jina Reader
	// protocol works keyless, but constructing it with neither would have an
	// entirely unconfigured self-hosted install silently egress model-chosen
	// URLs to the public r.jina.ai — the wrong default for an on-prem product.
	searcher webtool.Searcher
	fetcher  webtool.Fetcher
	// webAllowed, when non-nil, restricts the web tools' hosts (webwork.go).
	// Nil means no allowlist is configured — unrestricted, today's default.
	webAllowed *egress.HostSet
	// mcpHTTP replaces the HTTP client the MCP driver's connections use
	// (mcpwork.go). Nil — production — selects mcp.DefaultClient and the
	// dial-address guard it carries; a test sets its own so a fixture on
	// loopback, which that guard exists to refuse, is reachable.
	mcpHTTP *http.Client
	// onFault, when set, receives every per-item fault. Left nil in production
	// (the queue's reclaim is the recovery); tests set it to observe faults.
	onFault func(*queue.Item, error)
	// kindOffset rotates claim order across the kinds.
	// Touched only by Run's single goroutine.
	kindOffset int
	// kick carries the reap wake from the listener to reapLoop. Capacity one
	// and sent to without blocking, so a burst of ended sessions collapses
	// into the one sweep that will see all of them rather than one apiece.
	kick chan struct{}
}

func New(pool *pgxpool.Pool, log *events.Log, q *queue.Queue, provider sandbox.Provider, blobs blob.Store, cipher secrets.Cipher, cfg Config) *Executor {
	e := &Executor{pool: pool, log: log, queue: q, provider: provider, blobs: blobs, cipher: cipher, cfg: cfg.withDefaults(),
		kick: make(chan struct{}, 1)}
	if cfg.TavilyAPIKey != "" {
		e.searcher = tavily.New(cfg.WebSearchBaseURL, cfg.TavilyAPIKey)
	}
	if cfg.JinaAPIKey != "" || cfg.WebFetchBaseURL != "" {
		e.fetcher = jina.New(cfg.WebFetchBaseURL, cfg.JinaAPIKey)
	}
	if len(cfg.WebAllowedDomains) > 0 {
		e.webAllowed = egress.NewHostSet(cfg.WebAllowedDomains)
	}
	return e
}

// One blocked session still leaves a slot for other sessions. Only the
// polling goroutine claims items, advances the rotation and owns the busy set.
const sessionSlots = 2

// MinPoolConns reserves a session lock per execution slot, one for
// the reaper and a connection for lease renewal. LISTEN and the backend
// lock each use a dedicated session outside the pool.
const MinPoolConns = sessionSlots + 2

// Run drains in-flight work before releasing the provider and pool to its caller.
func (e *Executor) Run(ctx context.Context) error {
	work, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	release, err := e.holdBackend(work, stop)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return err
	}
	defer release()
	id, err := e.bindBackend(work)
	if err != nil {
		if ctx.Err() != nil {
			return nil
		}
		if cause := context.Cause(work); cause != nil {
			return cause
		}
		return err
	}
	// Keep the binding local to this run. A subsequent startup must bind again.
	bound := *e
	bound.provider = &boundBackend{target: e.provider, id: id, stop: stop}
	bound.onBackendStop = func(cancel context.CancelFunc) func() bool {
		unregister := context.AfterFunc(work, cancel)
		if work.Err() != nil {
			cancel()
		}
		return unregister
	}
	err = bound.runBound(work, ctx)
	if cause := context.Cause(work); cause != nil && ctx.Err() == nil {
		return cause
	}
	return err
}

func (e *Executor) runBound(ctx, parent context.Context) error {
	// The reaper rides Run's lifetime: the derived cancel stops it when Run
	// returns for any reason, not only a cancelled caller, and Run waits for
	// it — a caller that closes the pool after Run must not race a reap pass
	// still in flight. Caller cancellation and a failed backend check both
	// stop the claim loop and cancel in-flight sandbox operations.
	if e.cfg.SandboxIdleTTL > 0 && e.blobs == nil {
		slog.Warn("idle-TTL sandbox reaping disabled: no object store configured to hold checkpoints")
	}
	runCtx, cancel := context.WithCancel(ctx)
	reapDone := make(chan struct{})
	go func() { defer close(reapDone); e.reapLoop(runCtx) }()
	// The kick listener rides the same lifetime for the same reason: it holds
	// a connection of its own, and one outliving Run would race the caller's
	// shutdown just as a reap pass would.
	listenDone := make(chan struct{})
	go func() { defer close(listenDone); e.listenReapKicks(runCtx) }()
	// An isolated loss of the dedicated lock must not discard a paid
	// Web result or turn a remote MCP operation into an unknown outcome.
	// Drain only already claimed requests, under the caller and queue leases.
	requests, stopRequests := context.WithCancel(parent)
	defer stopRequests()
	busy := make(map[string]bool, sessionSlots)
	done := make(chan string, sessionSlots)
	defer func() {
		cancel()
		if !errors.Is(context.Cause(ctx), errBackendLockLost) {
			stopRequests()
		}
		for len(busy) > 0 {
			delete(busy, <-done)
		}
		<-reapDone
		<-listenDone
	}()
	for ctx.Err() == nil {
		var wait <-chan time.Time
		if len(busy) < sessionSlots {
			item, err := e.claimNext(ctx, slices.Collect(maps.Keys(busy)))
			if err != nil {
				// A claim racing shutdown can return a transport error (#282).
				if ctx.Err() != nil {
					return nil
				}
				return err
			}
			if item != nil {
				sid := item.SessionID.String()
				busy[sid] = true
				go func() {
					itemCtx := runCtx
					if item.Kind == queue.WebExec || item.Kind == queue.MCPExec {
						itemCtx = requests
					}
					e.runItem(itemCtx, item)
					done <- sid
				}()
				continue
			}
			wait = time.After(e.cfg.PollInterval)
		}
		select {
		case <-ctx.Done():
			return nil
		case sid := <-done:
			delete(busy, sid)
		case <-wait:
		}
	}
	return nil
}

// Rotate the first kind after each pass so steady traffic in one queue
// cannot starve another. FIFO applies within each kind.
func (e *Executor) claimNext(ctx context.Context, busy []string) (*queue.Item, error) {
	if _, err := e.provider.BackendID(ctx); err != nil {
		return nil, err
	}
	kinds := [...]queue.Kind{queue.WebExec, queue.ToolExec, queue.OutputsHarvest, queue.MCPExec, queue.IdleOutputsHarvest}
	start := e.kindOffset
	e.kindOffset = (start + 1) % len(kinds)
	for i := range kinds {
		kind := kinds[(start+i)%len(kinds)]
		item, err := e.queue.ClaimOutside(ctx, kind, e.cfg.LeaseTTL, busy)
		if err != nil || item != nil {
			return item, err
		}
	}
	return nil, nil
}

// Individual drivers report their own faults from inside their spans.
func (e *Executor) runItem(ctx context.Context, item *queue.Item) {
	ctx = workspace.WithID(ctx, item.WorkspaceID)
	switch item.Kind {
	case queue.WebExec:
		_ = e.processWeb(ctx, item)
	case queue.OutputsHarvest, queue.IdleOutputsHarvest:
		_ = e.processHarvest(ctx, item)
	case queue.MCPExec:
		_ = e.processMCP(ctx, item)
	default:
		_ = e.process(ctx, item)
	}
}

// process runs one tool_exec item to completion.
func (e *Executor) process(ctx context.Context, item *queue.Item) (err error) {
	// The span opens on a claimed item and closes when the item is done with,
	// which is what a consumer span stands for: the handling of one message,
	// end to end. Both edges matter. Everything below can fail — the session
	// lookup, the tools, the commit — and every one of those leaves the item for
	// reclaim to retry next lease period, so a span that covered only the middle
	// would omit exactly the recurring faults an operator opens the trace to
	// find. The tools' own timing is toolset's duration metric, not this span's
	// business.
	ctx, span := consumerSpan(ctx, item, "tool_exec")
	// Every failure this function reports is the platform's own — a tool the
	// model can read and recover from (a missing file, a nonzero exit) never
	// reaches here: it rides the log verbatim and the toolset metric's
	// error.type, and erroring the span for it would light up every trace view
	// on ordinary agent behaviour.
	defer func() {
		if err != nil {
			span.SetStatus(codes.Error, err.Error())
			// Inside the span, so the record lands on the tool_exec the fault is
			// about — that red span is where an operator asks for it.
			e.report(ctx, item, err)
		}
		span.End()
	}()

	// Drain work for a session that is no longer live before doing anything
	// expensive. Archiving freezes the status and makes every append the run
	// would commit fail, so without this the item reclaim-loops forever,
	// re-running its tools each lease period; this mirrors the brain's
	// claimLiveSession. Loading the egress policy under the same lock keeps it
	// to one round trip.
	sess, live, err := e.sessionForRun(ctx, item)
	if err != nil || !live {
		return err
	}

	// Keep the lease alive from before provisioning through the tool run: an
	// image pull can be slow, and a fixed TTL would otherwise let the lease
	// lapse mid-provision and a second executor reclaim and double-run the
	// session's tools. Provisioning and every tool run happen under kctx, so
	// losing the lease cancels the work.
	if handled, err := e.recoverDispatch(ctx, item, domain.EventAgentToolUse); err != nil || handled {
		return err
	}
	kctx, keeper := e.queue.KeepLease(ctx, item, e.cfg.LeaseTTL, e.cfg.StallTimeout)

	run, faultErr, runErr := e.provisionAndRun(kctx, item, sess, keeper)
	if kerr := keeper.Close(); kerr != nil {
		if !errors.Is(kerr, queue.ErrWorkStalled) {
			// A replacement owns settlement, including any unanswered starts.
			return fmt.Errorf("lease keeper: %w", kerr)
		}
		// A stall stops renewal. If we still own the claim, commit the
		// completed prefix and reconcile the pending dispatch under the
		// session lock. A later owner can recover from the log alone.
		faultErr = stallFault(kerr, cmp.Or(faultErr, runErr))
	} else if runErr != nil {
		return runErr
	}

	// Result, memory, skill and thread changes all roll back if the
	// lease changed hands while we waited for the session lock.
	if err := e.commitRun(ctx, e.pool, item, &run, func(ctx context.Context, tx pgx.Tx) error {
		opts := drainOptions{leaveLive: faultErr != nil, unknown: run.unknown, reset: run.reset}
		if faultErr != nil || run.unknown.ID != "" {
			opts.dispatch = domain.EventAgentToolUse
		}
		if err := e.settleDrain(ctx, tx, item, opts); err != nil {
			return err
		}
		return run.skills.record(ctx, tx, item.SessionID)
	}); err != nil {
		// The diagnosis the branch above built rides along rather than being
		// replaced. A settlement that fails on the stall path is the worst case
		// this change has — the results are lost AND the item is left to the
		// lease — and reporting only "append tool results: ..." would drop both
		// the stall sentinel an operator matches on and the wedged tool's name,
		// which is written down nowhere else (#383).
		if faultErr != nil {
			return fmt.Errorf("append tool results: %w (run: %w)", err, faultErr)
		}
		return fmt.Errorf("append tool results: %w", err)
	}
	return faultErr
}

// consumerSpan opens the consumer span for one claimed item — name is the work
// kind — parented on the enqueuing turn's captured trace context, so a
// session's model turns and the tools they trigger are one trace, the same
// guarantee the BYOC worker gets from the poll response. See process for why
// both edges of the item's handling live inside the span.
func consumerSpan(ctx context.Context, item *queue.Item, name string) (context.Context, trace.Span) {
	return otel.GetTracerProvider().Tracer(tracerName).Start(
		telemetry.Extract(ctx, item.TraceContext), name,
		trace.WithSpanKind(trace.SpanKindConsumer),
		trace.WithAttributes(
			attribute.String("session.id", item.SessionID.String()),
			attribute.String("work.id", item.ID.String()),
		))
}

type toolRun struct {
	reset            *workspaceReset
	interruptedWrite bool
	unknown          events.UnknownTool
	results          []events.NewEvent
	skills           skillRecords
	memory           *memorySync
	check            *memoryCheck
	tail             []toolUse
}

// Setup failures and normal dispatch must both leave web tools to
// their driver and delegation calls to the coordinator.
func runnableSandboxUses(ctx context.Context, q events.Querier, sid domain.ID) ([]toolUse, error) {
	uses, err := runnableToolUses(ctx, q, sid)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(uses, func(u toolUse) bool {
		return toolset.IsWebTool(u.name) || toolset.IsDelegationTool(u.name)
	}), nil
}

// Preserve the prepared sandbox through every checkpoint in the batch.
func (e *Executor) provisionAndRun(ctx context.Context, item *queue.Item, sess sessionRun, keeper *queue.LeaseKeeper) (toolRun, error, error) {
	progress := keeper.Progress
	sb, err := e.provisionSandbox(ctx, item.SessionID, sess, progress)
	var reset *workspaceReset
	if errors.As(err, &reset) {
		return toolRun{reset: reset}, nil, nil
	}
	if errors.Is(err, sandbox.ErrSandboxBusy) {
		uses, err := runnableSandboxUses(ctx, e.pool, item.SessionID)
		if err != nil {
			return toolRun{}, nil, err
		}
		stopped, err := skippedTools(uses, skillRecords{}, toolset.SandboxBusyResult())
		if err != nil {
			return toolRun{}, nil, err
		}
		_, err = e.commitMemoryRun(ctx, item, keeper, &stopped)
		return toolRun{}, nil, err
	}
	if err != nil {
		return toolRun{}, nil, err
	}
	// Each step this run finishes tells the keeper the run is alive (#383).
	// Reported at the boundaries a wedged sandbox call stops the run from
	// crossing: provisioning returned, a pass ended, a tool answered — and,
	// inside the passes, per skill, per repository and per mount, because a
	// pass over many of them is legitimately long while each item is not.
	progress()
	// Repositories first. A clone in the platform's directories replaces its
	// mount whole, and a repository may share the skills directory (#922), so
	// skills are written after it.
	// Files come after too, so a file mount may overlay into a checkout (plan 25
	// decision 5), which since #922 only a resource stored before it can do.
	present := e.materializeRepos(ctx, sb, item.SessionID, sess.repos, len(sess.skills) > 0, progress)
	progress()
	// The checkouts are now what the session will see, so the skills of each
	// one not yet scanned are scanned here, once per repository (plan 65
	// decision 2), and recorded when the run settles. The brain holds a
	// session's first turn for this; a run that settles without a record,
	// stalled or with every clone failed, wakes it all the same, and the brain
	// holds a session once.
	var repoSkills map[string][]skills.RepoSkill
	if unscanned := unscannedRepos(present, sess.repoSkills); len(unscanned) > 0 {
		// The root list reaches every thread, so its room leaves out what the
		// thread told of the most nested skills was told of: no thread passes
		// the cap.
		if most, err := e.mostNestedSkills(ctx, item.SessionID); err != nil {
			slog.WarnContext(ctx, "repository skills not scanned; a later run scans them",
				"session_id", item.SessionID, "err", err)
		} else {
			repoSkills = e.scanRepoSkills(ctx, sb, item.SessionID, unscanned,
				max(repoSkillsRoom(sess.repoSkills)-most, 0), progress)
		}
	}
	e.materializeSkills(ctx, sb, item.SessionID, sess.skills, progress)
	progress()
	e.materializeFiles(ctx, sb, item.SessionID, sess.files, progress)
	progress()
	// Memory stores last, so nothing here overlays them: files root under
	// the uploads directory and repositories under /workspace. From plan 36
	// until #922 rooted them, create refused a repository at /mnt/memory or
	// below it, and safeRepoMount refuses one stored earlier at /mnt/memory
	// or a directory holding it. A mount the sandbox already held is
	// reconciled before the tools read it — the store's changes since the
	// last run land now, and what a faulted run wrote goes up — so a
	// store's change reaches a session at its next run.
	existing, unanswered, pending := e.materializeMemory(ctx, sb, item.SessionID, sess.memories, keeper)
	synced := withoutStores(sess.memories, unanswered)
	if len(existing) > 0 {
		before := toolRun{memory: readMemory(ctx, e.pool, sb, item.SessionID, existing, progress)}
		need, err := e.commitMemoryRun(ctx, item, keeper, &before)
		if err != nil {
			pending = memoryMounts(sess.memories)
			slog.WarnContext(ctx, "memory stores not refreshed before the run, retrying before tools",
				"session_id", item.SessionID, "err", err)
		} else {
			pending = append(pending, need...)
		}
	}
	progress()
	uses, err := runnableSandboxUses(ctx, e.pool, item.SessionID)
	if err != nil {
		return toolRun{}, nil, err
	}
	nested := newNestedSkills(sb, item.SessionID, present, countRepoSkills(sess.repoSkills)+countRepoSkills(repoSkills))
	for {
		if len(pending) > 0 && len(uses) > 0 {
			ready, err := e.retryMemoryPull(ctx, sb, item, keeper, pending, unanswered)
			if err != nil {
				return toolRun{}, nil, err
			}
			if !ready {
				reason := toolset.Result{IsError: true, Content: "The tool did not run because the sandbox could not load the latest memory changes. Check the memory store before trying again."}
				stopped, err := skippedTools(uses, skillRecords{repo: repoSkills, nested: nested.found}, reason)
				if err != nil {
					return toolRun{}, nil, err
				}
				// No sandbox lock or memory I/O is needed for these answers.
				// Pin the live lease before letting the final drain proceed.
				_, err = e.commitMemoryRun(ctx, item, keeper, &stopped)
				return toolRun{}, nil, err
			}
			synced = sess.memories
			unanswered = nil
		}
		run, faultErr := e.runTools(ctx, sb, item, uses, sess.memories, nested, progress)
		run.skills = skillRecords{repo: repoSkills, nested: nested.found}
		if faultErr != nil || run.unknown.ID != "" || run.interruptedWrite {
			return run, faultErr, nil
		}
		run.memory = readMemory(ctx, e.pool, sb, item.SessionID, run.memoryScope(synced), progress)
		if run.memory == nil && run.check == nil {
			return run, nil, nil
		}
		pending, err = e.commitMemoryRun(ctx, item, keeper, &run)
		if err != nil {
			return toolRun{}, nil, err
		}
		if len(run.tail) == 0 {
			return toolRun{}, nil, nil
		}
		// Only the remaining calls may run. Keep the sandbox and the skill
		// discovery state, but never record a prior answer or finding twice.
		uses = run.tail
		repoSkills = nil
		clear(nested.found)
	}
}

// skillRecords is what a run found of its repositories' skills: each newly
// scanned checkout's, by resource id, and what each read found below a
// repository's root, by the read's result event id.
type skillRecords struct {
	repo   map[string][]skills.RepoSkill
	nested map[domain.ID][]skills.RepoSkill
}

// record stores the run's findings inside the transaction that settles it.
func (r skillRecords) record(ctx context.Context, tx pgx.Tx, sid domain.ID) error {
	if err := recordRepoSkills(ctx, tx, sid, r.repo); err != nil {
		return err
	}
	return recordNestedSkills(ctx, tx, sid, r.nested)
}

// Hold the same session lock while provisioning, reaping and applying
// memory. A replacement cannot start its scan inside an older batch.
func (e *Executor) lockSandbox(ctx context.Context, sid domain.ID) (*pgxpool.Conn, error) {
	conn, err := e.pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire session lock connection: %w", err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, sessionLockKey(sid)); err != nil {
		// A cancelled query can lose its reply after acquiring the lock.
		unlockSession(conn, sid)
		conn.Release()
		return nil, fmt.Errorf("acquire session lock: %w", err)
	}
	return conn, nil
}

// A stopped container has no active writers but can still be exported.
// A missing attachment is the only evidence of no running sandbox.
func attachIdle(ctx context.Context, sid domain.ID, attach func(context.Context, domain.ID) (sandbox.Sandbox, error)) (sandbox.Sandbox, error) {
	sb, err := attach(ctx, sid)
	if errors.Is(err, sandbox.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := sb.WaitIdle(ctx); err != nil {
		return nil, err
	}
	return sb, nil
}

// provisionSandbox resolves the session's credential env and gate spec and
// provisions (or adopts) its sandbox — the front half of provisionAndRun,
// shared with the outputs harvest, which reads the sandbox but runs no tools.
func (e *Executor) provisionSandbox(ctx context.Context, sessionID domain.ID, sess sessionRun, progress func()) (sandbox.Sandbox, error) {
	// This is the run's longest stretch of not-a-tool-call, and the stall bound
	// measures silence — so its steps report one at a time rather than as one
	// interval the budget must clear whole (#383). progress is required, like
	// every other reporting function in this package: a caller that does not
	// watch the run passes a no-op rather than nil.
	env, err := e.sandboxEnv(ctx, sessionID, sess.vaultIDs)
	if err != nil {
		return nil, fmt.Errorf("resolve vault credentials: %w", err)
	}
	progress()
	conn, err := e.lockSandbox(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	defer unlockSession(conn, sessionID)
	progress()
	// Restore fires on the D6 marker, never on "the container is fresh": a
	// ready marker means a checkpointed reap happened and nothing consumed it
	// yet. Reap-before-provision is the half-restore replacement rule in one
	// move — whatever container exists alongside a ready marker is either a
	// half-restored orphan (a crash between extract and consume) or absent,
	// and reaping first makes the following Provision the clean-create path
	// either way. A crash-recreate without a marker restores nothing: the
	// event log, not reap-time state, is that path's truth.
	marker, blobKey, err := checkpointMarker(ctx, conn, sessionID)
	if err != nil {
		return nil, fmt.Errorf("read checkpoint marker: %w", err)
	}
	// A ready marker fails closed without an object store: capture can only
	// have written it through one, so blob-less here is a misconfiguration —
	// and provisioning fresh anyway would let the standing marker rewind the
	// session's NEW work the moment a blob-configured executor next sees it.
	if marker == "ready" && e.blobs == nil {
		return nil, errors.New("session has a ready checkpoint but this executor has no object store configured")
	}
	restore := marker == "ready"
	if !restore {
		if err := e.identifyWorkspace(ctx, conn, sessionID, false); err != nil {
			return nil, fmt.Errorf("identify previous sandbox: %w", err)
		}
	}
	if restore {
		prior, err := attachIdle(ctx, sessionID, e.provider.AttachLocal)
		if err != nil {
			return nil, fmt.Errorf("check sandbox before restore: %w", err)
		}
		var instance string
		if prior != nil {
			instance = prior.InstanceID()
		}
		progress()
		if err := e.reapLocked(ctx, conn, sessionID, instance); err != nil {
			return nil, fmt.Errorf("replace pre-restore sandbox: %w", err)
		}
		progress()
	}
	spec := sandbox.Spec{
		SessionID:        sessionID,
		Image:            e.cfg.Image,
		Workdir:          e.cfg.Workdir,
		Networking:       sess.networking,
		Env:              env,
		Hardening:        e.cfg.Hardening,
		Gate:             e.gateSpec(sess, conn),
		GateTokenRetirer: gateTokenRevoker{pool: e.pool},
	}
	images, err := e.selectPackageImage(ctx, conn, sess, &spec)
	if err != nil {
		return nil, fmt.Errorf("select package image: %w", err)
	}
	sb, err := e.provider.Provision(ctx, spec)
	if errors.Is(err, sandbox.ErrGateShapeMismatch) && !restore {
		sb, blobKey, restore, err = e.migrateGateShape(ctx, conn, sessionID, sess, spec, progress)
	}
	if err != nil {
		return nil, fmt.Errorf("provision sandbox: %w", err)
	}
	// Give the activity check its own progress interval after the image pull.
	progress()
	if err := sb.WaitIdle(ctx); err != nil {
		return nil, fmt.Errorf("check sandbox before setup: %w", err)
	}
	progress()
	// Bind before consuming a checkpoint or running anything from the session.
	prepared, err := images.bind(ctx, conn, spec, sb)
	if err != nil {
		return nil, fmt.Errorf("record package image: %w", err)
	}
	if restore {
		// Failure surfaces rather than consuming the marker: the tool run
		// errors, the lease reclaims it, and the next provision replaces the
		// half-restored tree and retries — plan 24 D6's crash rule.
		if err := e.restoreCheckpoint(ctx, conn, sessionID, blobKey, sb, progress); err != nil {
			return nil, fmt.Errorf("restore checkpoint: %w", err)
		}
	}
	if err := observeInstance(ctx, conn, sessionID, sb.InstanceID()); err != nil {
		return nil, err
	}
	if prepared {
		return sb, nil
	}
	// Install after restoration, still holding the session lock. The
	// lock serializes live holders. WaitIdle above also checks for a
	// previous command whose holder disappeared.
	// Only a backend fault from the sandbox comes back here — a
	// manager that cannot install is a session.error the client reads, and the
	// session runs on (decision 4).
	if err := e.installPackages(ctx, sb, sessionID, sess.packages, progress); err != nil {
		return nil, fmt.Errorf("install packages: %w", err)
	}
	return sb, nil
}

// migrateGateShape safely replaces an intact sandbox whose egress-gate shape
// does not match spec (for example, an already-running ungated unrestricted
// sandbox after the gate is enabled) without losing its workspace, outputs, or
// persistent shell state. The caller holds the per-session advisory lock on
// conn.
//
// Fails closed with the existing sandbox untouched if no object store is
// configured or if memory sync / checkpoint capture fails (including an
// over-budget workspace or unreadable sandbox): unlike idle TTL reaping, an
// upgrade-driven gate-shape change never degrades to silent data loss.
//
// Crash safety follows plan 24 D6: captureCheckpoint writes the `ready`
// marker before Reap removes the old sandbox, so a crash during Reap,
// Provision, or restore leaves the `ready` marker standing and the next
// provisionSandbox call replays Reap → Provision → restoreCheckpoint cleanly.
func (e *Executor) migrateGateShape(ctx context.Context, conn *pgxpool.Conn, sessionID domain.ID, sess sessionRun, spec sandbox.Spec, progress func()) (sandbox.Sandbox, string, bool, error) {
	if e.blobs == nil {
		return nil, "", false, fmt.Errorf("cannot migrate existing sandbox gate shape without an object store configured: %w", sandbox.ErrGateShapeMismatch)
	}
	existing, err := attachIdle(ctx, sessionID, e.provider.AttachLocal)
	if err != nil {
		return nil, "", false, fmt.Errorf("check sandbox before gate-shape migration: %w", err)
	}
	progress()
	// A replacement may also need a different gate. Check it before a
	// migration could make that replacement look like a valid restore.
	current, err := e.existingInstance(ctx, sessionID, existing)
	if err != nil {
		return nil, "", false, fmt.Errorf("identify sandbox before gate-shape migration: %w", err)
	}
	if err := observeInstance(ctx, conn, sessionID, current); err != nil {
		return nil, "", false, err
	}
	if existing != nil && len(sess.memories) > 0 {
		if err := e.syncMemoryNow(ctx, conn, existing, sessionID, sess.memories, progress); err != nil {
			return nil, "", false, fmt.Errorf("sync memory before gate-shape migration: %w", err)
		}
		progress()
	}
	if err := e.captureCheckpoint(ctx, conn, sessionID, current); err != nil {
		return nil, "", false, fmt.Errorf("checkpoint sandbox before gate-shape migration: %w", err)
	}
	progress()
	marker, blobKey, err := checkpointMarker(ctx, conn, sessionID)
	if err != nil {
		return nil, "", false, fmt.Errorf("read migration checkpoint marker: %w", err)
	}
	if marker != "ready" {
		return nil, "", false, fmt.Errorf("migration checkpoint marker = %q, want ready", marker)
	}
	if err := e.reapLocked(ctx, conn, sessionID, current); err != nil {
		return nil, "", false, fmt.Errorf("reap sandbox for gate-shape migration: %w", err)
	}
	progress()
	sb, err := e.provider.Provision(ctx, spec)
	if err != nil {
		return nil, "", false, err
	}
	return sb, blobKey, true, nil
}

// sandboxEnv resolves the session's attached vaults into the environment
// variables the sandbox is provisioned with: one secret_name=placeholder entry
// per active environment_variable credential (vaultresolve). The placeholders
// are opaque and inert on their own — the per-session gate substitutes the real
// secrets at egress time, on admitted plain-HTTP requests. No attached vaults,
// or none carrying env-var credentials, yields a nil map: an ordinary sandbox.
//
// Placeholders are derived per (session, secret_name), so a re-provision of the
// same session resolves the identical tokens — matching what the create-bound
// Spec.Env already holds (Provision adopts a running sandbox without re-applying
// a changed Env) rather than drifting to fresh values the gate could no longer
// substitute.
//
// A credential whose secret_name cannot be safely injected is skipped rather
// than delivered — the "a bad credential surfaces [later] and does not block the
// session" arm of the resolution model — for two reasons: a name that is not a
// valid environment-variable name would fail ValidateEnv and fault the whole
// provision (a reclaim-loop), and a name the platform reserves (PATH and the
// loader/shell hooks) would break the sandbox or subvert how it launches
// processes if a credential could set it. Only a resolution I/O error faults the
// item, which then retries on reclaim like any other transient failure.
func (e *Executor) sandboxEnv(ctx context.Context, sessionID domain.ID, vaultIDs []string) (map[string]string, error) {
	bindings, err := vaultresolve.Bindings(ctx, e.pool, sessionID.String(), vaultIDs)
	if err != nil {
		return nil, err
	}
	var env map[string]string
	for _, b := range bindings {
		if !sandbox.ValidEnvName(b.SecretName) || sandbox.ReservedEnvName(b.SecretName) {
			continue
		}
		if env == nil {
			env = make(map[string]string, len(bindings))
		}
		env[b.SecretName] = b.Placeholder
	}
	return env, nil
}

// gateSpec is independent of the session's policy and vaults. Only in-process
// fixtures can omit gate configuration. The deployed executor checks it at startup.
func (e *Executor) gateSpec(_ sessionRun, locked *pgxpool.Conn) *sandbox.GateSpec {
	if e.cfg.GateImage == "" || e.cfg.ControlplaneURL == "" {
		return nil
	}
	return &sandbox.GateSpec{
		Image:           e.cfg.GateImage,
		ControlplaneURL: e.cfg.ControlplaneURL,
		TokenMinter:     gateTokenMinter{gateTokenRevoker: gateTokenRevoker{pool: e.pool}, locked: locked},
		OTelEndpoint:    e.cfg.OTelEndpoint,
		OTelInsecure:    e.cfg.OTelInsecure,
	}
}

// Mint on the connection holding this session's sandbox lock. If it
// closes after creation, Persist must fail before it can revoke a
// successor's credential. Cleanup can still retire the old hash by pool.
type gateTokenMinter struct {
	gateTokenRevoker
	locked *pgxpool.Conn
}
type gateTokenRevoker struct{ pool *pgxpool.Pool }

var _ sandbox.GateTokenChecker = gateTokenRevoker{}

func (m gateTokenMinter) Generate() string { return gatetoken.Mint() }

func (m gateTokenMinter) Persist(ctx context.Context, sessionID domain.ID, token string) error {
	if m.locked == nil {
		return errors.New("missing sandbox lock connection")
	}
	return gatetoken.Ensure(ctx, m.locked, sessionID.String(), token)
}

// Check on the lock holder, just like Persist. A failed connection
// cannot authorize adoption or a checkpoint migration.
func (m gateTokenMinter) GateTokenState(ctx context.Context, sessionID domain.ID, token string) (domain.GateTokenState, error) {
	if m.locked == nil {
		return domain.GateTokenUnknown, errors.New("missing sandbox lock connection")
	}
	return gatetoken.State(ctx, m.locked, sessionID.String(), token)
}

func (m gateTokenRevoker) GateTokenState(ctx context.Context, sessionID domain.ID, token string) (domain.GateTokenState, error) {
	return gatetoken.State(ctx, m.pool, sessionID.String(), token)
}

func (m gateTokenRevoker) RevokeIfCurrent(ctx context.Context, sessionID domain.ID, token string) error {
	return gatetoken.RevokeIfCurrent(ctx, m.pool, sessionID.String(), token)
}

func (m gateTokenRevoker) Revoke(ctx context.Context, sessionID domain.ID) error {
	return gatetoken.Revoke(ctx, m.pool, sessionID.String())
}

// GateTokenRevoker is the pool-backed sandbox.GateTokenRevoker — the same
// implementation the executor injects into every Spec — exported for the
// provider construction in cmd glue, where the sandbox backend is built with a
// revoker so Reap can revoke a session's gate token before removing its
// containers (plan 24).
func GateTokenRevoker(pool *pgxpool.Pool) sandbox.GateTokenRevoker {
	return gateTokenRevoker{pool: pool}
}

// runTools runs each runnable tool use in order, returning the result events
// to append and the first backend fault encountered (nil if all ran). A tool
// that fails at the tool level (missing file, nonzero exit) still yields a
// result event — that is the model's to see; only a backend fault (sandbox
// gone, daemon unreachable) stops the set and leaves the rest unanswered.
//
// A call answered under this pass is cancelled (plan 35 decision 9): a
// thread-scoped interrupt answers its thread's calls itself and never stops
// the shared item, so each call is checked just before it starts — skipped
// if answered, a late result for it dropped — and watched by a goroutine of
// its own on the keeper's cadence while it runs (answeredWatch, which exists
// because the keeper itself cannot tell the driver), so an interrupted
// `sleep 3600` costs one beat, not toolset.MaxTimeout, and the sibling calls
// queued behind it are not held hostage.
func (e *Executor) runTools(ctx context.Context, sb sandbox.Sandbox, item *queue.Item, uses []toolUse, memories []memoryRef, nested *nestedSkills, progress func()) (toolRun, error) {
	// Workdir must match the one the sandbox was provisioned with, so the file
	// tools resolve a relative path against the same directory bash runs in.
	// Empty resolves to sandbox.DefaultWorkdir on both sides.
	sid := item.SessionID
	runner := toolset.Runner{Sandbox: sb, Session: sid, Workdir: e.cfg.Workdir,
		BeforeEffect: func(ctx context.Context, id domain.ID) error { return e.queue.StartTool(ctx, item, id) },
	}
	// The memory roots the file tools guard (plan 36 decision 12): every
	// mounted store, and read-only the ones attached read_only or archived
	// since — the store's state is read here, per run, because an archive
	// between two runs must refuse the next run's writes, not merely leave
	// them unsynced.
	mounts := memoryMounts(memories)
	archived, err := e.archivedStores(ctx, mounts)
	if err != nil {
		return toolRun{}, fmt.Errorf("memory stores: %w", err)
	}
	for _, m := range mounts {
		runner.MemoryRoots = append(runner.MemoryRoots, m.MountPath)
		if m.Access == "read_only" || archived[m.MemoryStoreID] {
			runner.ReadOnlyRoots = append(runner.ReadOnlyRoots, m.MountPath)
		}
	}
	var run toolRun
	for i, u := range uses {
		if answered, err := events.Answered(ctx, e.pool, sid, u.id); err != nil {
			return run, fmt.Errorf("tool %s (%s): answered check: %w", u.name, u.id, err)
		} else if answered {
			continue
		}
		cctx, stop := e.answeredWatch(ctx, sid, u.id, e.cfg.LeaseTTL/3)
		res, err := runner.Run(cctx, u.id, u.name, u.input)
		if res.ReadPath == "" {
			// Any tool but a read that succeeded may have made or removed a
			// skill, so the reads after it list their directories again.
			nested.forgetListings()
		}
		interrupted := stop()
		if errors.Is(err, events.ErrToolAnswered) {
			// The start was refused, so this call never changed the sandbox.
			progress()
			continue
		}
		if interrupted {
			progress()
			// An interrupt can win after the effect but before the
			// transport returns. As when it wins during readback, do
			// not publish those bytes with a dropped answer.
			if len(mounts) > 0 && (u.name == "write" || u.name == "edit" || u.name == "bash") {
				run.interruptedWrite = true
				break
			}
			continue
		}
		if err != nil {
			// Settle the completed prefix. The dispatch marker distinguishes
			// a lost write reply from a read or a failure before the call.
			return run, fmt.Errorf("tool %s (%s): %w", u.name, u.id, err)
		}
		if res.OutcomeUnknown {
			run.unknown = events.UnknownTool{ID: u.id, Detail: toolset.SanitizeText(res.Content)}
			return run, nil
		}
		ev, err := toolResultEvent(u.id, res)
		if err != nil {
			return run, err
		}
		ev.ThreadID, ev.CrossPosted = u.thread, u.crossPosted
		// A read below a repository's root announces the skills of the
		// directories it passed through (plan 65 decision 5), after its
		// result, so the result carries the id their record is kept by.
		if res.ReadPath != "" {
			ev.ID = e.afterRead(ctx, nested, u.thread, res.ReadPath, progress)
		}
		run.results = append(run.results, ev)
		progress()
		// Settle the write before a later tool can lose the sandbox or
		// modify the same path. Keep the claim through the apply.
		run.check = checkMemoryWrite(u, res, mounts, archived)
		if run.check != nil {
			run.tail = uses[i+1:]
			break
		}
	}
	return run, nil
}

// toolResultEvent renders a Result as an agent.tool_result event body:
// tool_use_id + content blocks + is_error, matching the wire's
// BetaManagedAgentsAgentToolResultEvent and what replay reads back. The web
// driver supplies document blocks for fetches and search_result blocks for
// hits. Empty text output, such as a read of an empty file, becomes the
// reference runner's toolset.NoOutput text block
// (since anthropic-sdk-go v1.63.1 — betasessiontoolrunner.go
// toToolResultContent), never a text block with an empty string — a Messages
// endpoint rejects an empty text block, and that request is what the brain
// replays every resume, wedging the session.
func toolResultEvent(useID domain.ID, res toolset.Result) (events.NewEvent, error) {
	// SanitizeText again at this boundary: the web driver's error text embeds
	// a backend's err.Error() (which can quote a server-controlled body) and
	// never passes Runner.dispatch, so this is the last stop before jsonb.
	var content any
	switch {
	case res.Document != nil:
		content = []*domain.TextDocumentBlock{res.Document}
	case res.SearchResults != nil:
		content = res.SearchResults
	default:
		text := toolset.SanitizeText(res.Content)
		if text == "" {
			text = toolset.NoOutput
		}
		content = []map[string]any{{"type": "text", "text": text}}
	}
	payload, err := json.Marshal(map[string]any{
		"tool_use_id": useID.String(),
		"content":     content,
		"is_error":    res.IsError,
	})
	if err != nil {
		return events.NewEvent{}, err
	}
	return events.NewEvent{Type: domain.EventAgentToolResult, Payload: payload}, nil
}

// sessionRun is the per-run session state sessionForRun loads under the row
// lock: the egress policy, the snapshot's skills and file mounts, and the
// attached vault ids that drive credential resolution.
type sessionRun struct {
	envID domain.ID
	// envConfig is the environment's whole config, not only its networking
	// block: a policy decision that must distinguish a cloud environment from a
	// self_hosted one needs the kind, which lives on the config (mcpwork.go).
	envConfig  domain.EnvironmentConfig
	networking domain.Networking
	// packages is the environment's config.packages, lifted out of envConfig so
	// the one lane that must NOT install can clear it (harvest.go). A
	// sessionRun built by hand — every test that does not care — installs
	// nothing.
	packages   map[string][]string
	skills     []skillRef
	files      []fileRef
	repos      []repoRef
	memories   []memoryRef
	vaultIDs   []string
	mcpServers []mcpServerRef
	// repoSkills is the skills recorded for each repository already scanned
	// (sessions.repo_skills), which is scanned once.
	repoSkills map[string][]skills.RepoSkill
}

// sessionForRun loads the session's egress policy, the skill references its
// snapshot resolves to (the roster's union on a coordinator session, plan 35
// decision 11), its file and repository mount resources, and its attached vault ids under the
// session's row lock, and reports whether the session is still live for tool
// execution. A session that is not running, or has been archived, is stale: its
// tool_exec item is completed here and false is returned, so a dead session
// cannot reclaim-loop (every append the run would make is rejected). A session
// that no longer exists took its cascade-deleted work item with it, so there is
// nothing to drain. Mirrors the brain's claimLiveSession. Reading skills,
// resources, and vault ids here keeps the run to one session read — a second,
// later read would add a transient-failure point that faults the whole item.
func (e *Executor) sessionForRun(ctx context.Context, item *queue.Item) (sessionRun, bool, error) {
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return sessionRun{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var status string
	var archivedAt *time.Time
	var configJSON, agentJSON, resourcesJSON []byte
	var vaultIDs []string
	var repoSkillsJSON []byte
	err = tx.QueryRow(ctx,
		`SELECT s.status, s.archived_at, session_environment_config(e.config, s.networking),
                s.resolved_agent, s.resources, s.vault_ids,
		        s.repo_skills
		   FROM sessions s JOIN environments e ON e.id = s.environment_id AND e.workspace_id = s.workspace_id
		  WHERE s.id = $1 AND s.workspace_id = $2 AND s.environment_id = $3 FOR UPDATE OF s`,
		item.SessionID.String(), item.WorkspaceID, item.EnvironmentID.String()).Scan(
		&status, &archivedAt, &configJSON, &agentJSON, &resourcesJSON, &vaultIDs,
		&repoSkillsJSON)
	if errors.Is(err, pgx.ErrNoRows) {
		return sessionRun{}, false, nil
	}
	if err != nil {
		return sessionRun{}, false, err
	}

	// Running is the live state for every kind but one. An outputs_harvest is
	// the exception because a session's idle is now a reason to schedule one
	// (docs/plan/38, #263): that item is claimed precisely because the session
	// just stopped working, so requiring running would drain every one of them
	// unread. An archive-triggered harvest is admitted after the archive
	// freezes the idle session. All other work on an archived session drains.
	harvest := item.Kind == queue.OutputsHarvest || item.Kind == queue.IdleOutputsHarvest
	idle := status == string(domain.SessionIdle)
	live := archivedAt == nil && (status == string(domain.SessionRunning) || (harvest && idle))
	if item.ArchiveHarvest {
		live = harvest && archivedAt != nil && idle
	}
	if !live {
		if err := e.queue.Complete(ctx, tx, item); err != nil {
			return sessionRun{}, false, err
		}
		return sessionRun{}, false, tx.Commit(ctx)
	}

	// Serialize harvesting against actual tool execution under the session row
	// lock. Queue claims can race, but neither driver begins sandbox work before
	// this check. Queued tools win over an obsolete idle snapshot. The archive
	// closes the event log and cancels the old work when scheduling its harvest.
	if harvest && !item.ChainGrading && !item.ArchiveHarvest {
		class, err := events.RunnableExecClass(ctx, tx, item.SessionID, nil, nil, toolset.IsWebTool, toolset.IsDelegationTool)
		if err != nil {
			return sessionRun{}, false, err
		}
		var busy bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM work_items WHERE session_id=$1 AND kind IN ('tool_exec','web_exec','mcp_exec') AND state IN ('starting','active'))`, item.SessionID.String()).Scan(&busy); err != nil {
			return sessionRun{}, false, err
		}
		if class != events.ExecNone || busy {
			if err := e.queue.Complete(ctx, tx, item); err != nil {
				return sessionRun{}, false, err
			}
			return sessionRun{}, false, tx.Commit(ctx)
		}
	} else if !harvest {
		var harvesting bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM work_items WHERE session_id=$1 AND kind='outputs_harvest' AND state IN ('starting','active'))`, item.SessionID.String()).Scan(&harvesting); err != nil {
			return sessionRun{}, false, err
		}
		if harvesting {
			// Persist the backoff so another replica cannot immediately claim
			// and return this same item throughout a slow outputs walk.
			if err := e.queue.RequeueAfter(ctx, tx, item, e.cfg.PollInterval); err != nil {
				return sessionRun{}, false, err
			}
			return sessionRun{}, false, tx.Commit(ctx)
		}
	}

	// An idle-triggered outputs harvest attaches to a live sandbox by session id
	// alone (docs/plan/38 decision 8) and reads none of the environment config,
	// resolved agent, or resources decoded below. Decoding them would fault the
	// item on a session whose agent/resource JSON will not decode — and runTurn
	// already idled such a session for that same corruption, which is what
	// scheduled this harvest, so faulting here would reclaim-loop it forever
	// (#263 review), the same wedge the settleHarvest outcome-decode tolerance
	// closes. A grading harvest still decodes: it provisions a fresh sandbox and
	// needs the full run state.
	if harvest && !item.ChainGrading {
		return sessionRun{}, true, tx.Commit(ctx)
	}

	var cfg domain.EnvironmentConfig
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return sessionRun{}, false, err
	}
	var agent struct {
		Skills     []skillRef     `json:"skills"`
		MCPServers []mcpServerRef `json:"mcp_servers"`
		// The roster snapshot, absent on a single-agent session. Only its
		// members' skills are read here: MCP servers are per thread's agent
		// (plan 35 decision 14) and the brain dials them, while the sandbox is
		// shared by every thread, so what is materialized into it is the union
		// (decision 11).
		Multiagent struct {
			Agents []struct {
				Skills []skillRef `json:"skills"`
			} `json:"agents"`
		} `json:"multiagent"`
	}
	if err := json.Unmarshal(agentJSON, &agent); err != nil {
		return sessionRun{}, false, err
	}
	// Concatenated in roster order behind the coordinator's own, not
	// deduplicated here: the materializer already collapses repeats by skill
	// id with the first occurrence winning, and a skill's landing directory
	// carries no version — so two members pinning different versions of one
	// skill share a tree and the earlier reference is what lands.
	skillRefs := agent.Skills
	for _, m := range agent.Multiagent.Agents {
		skillRefs = append(skillRefs, m.Skills...)
	}
	var resources []fileRef
	if err := json.Unmarshal(resourcesJSON, &resources); err != nil {
		return sessionRun{}, false, err
	}
	// The same bytes decoded through the repository variant's shape — each
	// materializer filters the array by type, so one read serves both.
	var repos []repoRef
	if err := json.Unmarshal(resourcesJSON, &repos); err != nil {
		return sessionRun{}, false, err
	}
	var memories []memoryRef
	if err := json.Unmarshal(resourcesJSON, &memories); err != nil {
		return sessionRun{}, false, err
	}
	repoSkills, err := recordedRepoSkills(repoSkillsJSON)
	if err != nil {
		return sessionRun{}, false, err
	}
	return sessionRun{
		envID:      item.EnvironmentID,
		envConfig:  cfg,
		networking: cfg.Networking,
		packages:   cfg.Packages,
		skills:     skillRefs,
		files:      resources,
		repos:      repos,
		memories:   memories,
		vaultIDs:   vaultIDs,
		mcpServers: agent.MCPServers,

		repoSkills: repoSkills,
	}, true, tx.Commit(ctx)
}

// report is where per-item faults surface. The queue's reclaim is the recovery
// — the item keeps its lease until it lapses, then another claim retries it —
// but the fault is logged so an operator debugging "the tools never run" (a
// Docker daemon down faults every item) sees it rather than a silent stall.
// onFault is nil in production; tests set it to observe faults.
//
// Called from process's deferred exit rather than from step, so ctx still
// carries the tool_exec span. Reporting from step would work and correlate to
// the right *trace*, but only to the enqueuing turn's span — leaving the red
// tool_exec span, the one an operator clicks, with no log under it.
func (e *Executor) report(ctx context.Context, item *queue.Item, err error) {
	// Neither the item's fate nor what committed is stated here, because both
	// depend on how the run failed AND on which lane it was. In the tool_exec
	// lane a backend fault or a stall commits the tools that answered and leaves
	// the lease to expire and be reclaimed; a lost lease there commits nothing,
	// the item being another executor's by then or cancelled outright by a
	// user.interrupt; the web and MCP call lanes commit what answered on a stall
	// for the same reason and nothing on a lost lease; and the harvest lane
	// discards on either, half a snapshot being no snapshot. One sentence here
	// would be wrong for most of those, and an operator reading the wrong one
	// goes looking for results that are on the log — or stops looking for
	// results that are not (#383).
	slog.ErrorContext(ctx, "executor: work item faulted",
		"kind", item.Kind, "item", item.ID, "session", item.SessionID, "error", err)
	if e.onFault != nil {
		e.onFault(item, err)
	}
}
