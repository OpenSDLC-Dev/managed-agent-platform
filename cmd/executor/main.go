// Command executor runs the platform-managed sandbox worker: it claims
// tool_exec work from the shared Postgres queue, runs the built-in toolset
// inside per-session Docker containers, and appends the agent.tool_result
// events the brain resumes on. It collects cloud session outputs for idle
// and grading harvests. Its web and MCP drivers serve both environment kinds.
// Replicas share one sandbox backend. For an offline replacement use
// executor backend status and executor backend switch --from CURRENT_ID --to TARGET_ID.
// Configuration is environment-driven:
//
//	DATABASE_URL             Postgres DSN (required; same database as the
//	                         controlplane and brain). Allow at least 4 pool
//	                         connections plus two dedicated sessions for
//	                         the reap listener and backend lock per executor.
//	EXECUTOR_IMAGE           sandbox base image (default "debian:stable-slim")
//	EXECUTOR_PACKAGE_IMAGES  optional comma-separated package key=image bindings
//	                         for prebuilt Cloud sandbox images. Requires digest
//	                         references for all images, including EXECUTOR_IMAGE.
//	EXECUTOR_WORKDIR         working directory inside the sandbox (default
//	                         "/workspace")
//	EXECUTOR_LEASE_TTL       work-item lease, Go duration (default "15m") —
//	                         must comfortably exceed a single tool's timeout
//	EXECUTOR_POLL_INTERVAL   idle queue poll, Go duration (default "500ms")
//	EXECUTOR_STALL_TIMEOUT   how long a claimed item may report no progress
//	                         before the lease keeper cancels it and lets the
//	                         lease lapse for another executor to reclaim (Go
//	                         duration, default "30m"). No off switch, and floored
//	                         at the longest single step this binary can name plus
//	                         a minute for the kill and the answer that follow it:
//	                         "11m" for one bash tool's timeout, or the longer of
//	                         EXECUTOR_REPO_CLONE_TIMEOUT and
//	                         EXECUTOR_PACKAGE_INSTALL_TIMEOUT plus a minute where
//	                         that is longer, since one clone and one manager's
//	                         install are each one silent interval — and the
//	                         refusal names whichever of the two set the floor.
//	                         The floor holds for the default too: a step budget
//	                         the default cannot clear fails startup until this is
//	                         set. A budget under that step makes every reclaim
//	                         stall at the same place
//	EXECUTOR_REAP_INTERVAL   sandbox reap pass interval, Go duration (default
//	                         "1m"); one pass runs at startup and then one per
//	                         interval, and each destroys the sandboxes of
//	                         deleted (tombstone-evidenced), archived, and
//	                         terminated cloud sessions — self_hosted sandboxes
//	                         belong to the BYOC worker and are never touched
//	EXECUTOR_SANDBOX_IDLE_TTL   idle sandbox lifetime, Go duration (default
//	                         "24h"; "0" disables the idle tier). An idle cloud
//	                         session older than this is checkpointed and its
//	                         sandbox reaped — unless it still owes work or an
//	                         unanswered confirmation ask. Requires object
//	                         storage; a blob-less executor disables the tier
//	                         at startup with one log line
//	EXECUTOR_CHECKPOINT_MAX_BYTES   workspace-checkpoint size budget in bytes
//	                         (default 2147483648, 2 GiB); over budget the TTL
//	                         tier reaps without a checkpoint
//	EXECUTOR_REPO_CLONE_MAX_BYTES   github_repository clone spool budget in
//	                         bytes (default 1073741824, 1 GiB), metered as the
//	                         clone's bytes land; over budget the clone is
//	                         abandoned and surfaces as a session.error
//	EXECUTOR_REPO_CLONE_TIMEOUT     per-repository clone deadline (default 5m);
//	                         past it the clone is abandoned the same way
//	EXECUTOR_PACKAGE_INSTALL_TIMEOUT  deadline for ONE package manager's install
//	                         of the environment's config.packages (default 10m);
//	                         past it that manager is killed and surfaces as a
//	                         session.error with reason "timeout", and the
//	                         session's other managers still install
//	EXECUTOR_MCP_PASS_TIMEOUT       budget for one mcp_exec pass (default 5m),
//	                         whether it is listing a session's MCP servers or
//	                         running a turn's calls; what it does not reach is
//	                         retried on the next pass rather than failing the run
//	CONTROLPLANE_URL         required control plane endpoint for the egress gate
//	EXECUTOR_GATE_IMAGE      required per-session gate image for all cloud
//	                         sandboxes, including unrestricted ones without vaults
//	SANDBOX_BACKEND          "docker" (default) or "k8s"
//	SANDBOX_STALL_TIMEOUT    per-call sandbox transport silence budget, Go
//	                         duration (default "5m"); a call moving zero bytes
//	                         for this long fails with sandbox.ErrStalled (#395).
//	                         Malformed or non-positive fails startup
//	DOCKER_HOST              Docker daemon address for the docker backend
//	                         (falls back to the well-known socket)
//	SANDBOX_DOCKER_GATE_NETWORK   Docker network a session's egress-gate
//	                         container joins (default "bridge")
//	SANDBOX_DOCKER_GATE_NETWORK_ID   optional full Docker network ID
//	SANDBOX_DOCKER_GATE_REQUIRE_MEMBER   verify executor membership (Compose)
//	SANDBOX_K8S_KUBECONFIG   kubeconfig path for the k8s backend; empty, together
//	                         with an empty SANDBOX_K8S_CONTEXT, uses in-cluster
//	                         config, then the default loading rules
//	SANDBOX_K8S_CONTEXT      kubeconfig context for the k8s backend
//	SANDBOX_K8S_NAMESPACE    namespace for sandbox pods (default "default")
//	SANDBOX_K8S_NODE_SELECTOR    node labels every sandbox pod requires, as
//	                         comma-separated key=value; empty places nothing.
//	                         Malformed fails startup
//	SANDBOX_K8S_TOLERATIONS  taints every sandbox pod tolerates, as a JSON array
//	                         of Kubernetes Toleration objects; empty tolerates
//	                         nothing. Malformed fails startup
//	SANDBOX_K8S_IMAGE_PULL_SECRETS   Secrets every sandbox pod pulls images
//	                         with, as comma-separated Secret names; empty adds
//	                         nothing. Malformed fails startup
//	BLOB_BACKEND             object storage: "s3" (default when empty) or
//	                         "gcs"; unset with no BLOB_ENDPOINT disables
//	                         skills materialization
//	BLOB_ENDPOINT            S3-compatible object storage host:port, required
//	                         by the s3 backend
//	BLOB_ACCESS_KEY / BLOB_SECRET_KEY / BLOB_BUCKET / BLOB_REGION / BLOB_TLS /
//	BLOB_BUCKET_PRECREATED   the rest of the storage config (as controlplane);
//	                         the gcs backend takes BLOB_BUCKET alone
//	SECRETS_BACKEND          secrets cipher (docs/plan/12): "openbao", "local",
//	                         "gcpkms", or empty to run without one. The executor
//	                         decrypts in two places: a github_repository
//	                         resource's sealed token, per clone (docs/plan/25),
//	                         and a vault's bearer credential for an MCP dial
//	                         (docs/plan/29). Egress substitution still decrypts
//	                         controlplane-side, for the per-session gate.
//	                         Without a cipher, repository mounts do not clone
//	                         and a vault-credentialed MCP dial fails
//	BAO_ADDR / BAO_TOKEN / BAO_TRANSIT_KEY / SECRETS_MASTER_KEY / SECRETS_KEY_ID /
//	GCPKMS_KEY_NAME          the rest of the cipher config (as controlplane)
//	TAVILY_API_KEY           web_search backend key; unset leaves the tool
//	                         unconfigured (it answers is_error naming it)
//	JINA_API_KEY             web_fetch backend key; web_fetch needs this OR
//	                         WEBFETCH_BASE_URL, else it answers is_error
//	WEBSEARCH_BASE_URL / WEBFETCH_BASE_URL   Tavily-protocol / Jina-Reader-
//	                         protocol endpoints (default: the public ones)
//	WEBTOOL_ALLOWED_DOMAINS  comma-separated operator allowlist for both web
//	                         tools (bare host, IPv4, or *.wildcard); empty =
//	                         unrestricted
//	OTEL_EXPORTER_OTLP_ENDPOINT  optional OTLP/gRPC collector endpoint
//	OTEL_EXPORTER_OTLP_INSECURE  "true" to export without TLS (default TLS)
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	blobbackend "github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob/backend"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/executor"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/ripgrep"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/backend"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/docker"
	secretsbackend "github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/backend"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/telemetry"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/version"
)

// splitDomains parses the comma-separated WEBTOOL_ALLOWED_DOMAINS value. Empty
// segments are dropped so a trailing comma cannot smuggle a match-nothing
// entry, and every entry must pass the allowed-hosts grammar: an out-of-grammar
// entry matches only the literal string it was written as, so a typo reads as
// the operator's fence when it is really a hole in it — it fails startup
// instead.
//
// It goes through CanonicalEntry, the front end the two API lists share, so it
// accepts a Unicode name and holds its A-label — otherwise an operator could
// write one where the matcher canonicalizes and be refused where it is read
// (plan 43, #609). The API lists refuse a Unicode name before that front end, in
// the reference's words (#614). This list is operator configuration with no
// counterpart there, so it keeps plan 43's conversion.
func splitDomains(s string) ([]string, error) {
	var out []string
	for _, d := range strings.Split(s, ",") {
		if d = strings.TrimSpace(d); d == "" {
			continue
		}
		e, err := egress.CanonicalEntry(d)
		if err != nil {
			return nil, fmt.Errorf("WEBTOOL_ALLOWED_DOMAINS: %w", err)
		}
		out = append(out, e)
	}
	return out, nil
}

func main() {
	// Key derivation must work offline, before telemetry or daemon startup.
	if len(os.Args) > 1 && os.Args[1] == "package-image-key" {
		if err := packageImageKey(os.Args[2:], os.Getenv("EXECUTOR_IMAGE"), os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if !telemetry.Run(ctx, telemetry.Config{
		ServiceName: "executor",
		Endpoint:    os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"),
		Insecure:    os.Getenv("OTEL_EXPORTER_OTLP_INSECURE") == "true",
	}, func(ctx context.Context) error {
		if len(os.Args) > 1 {
			err := backendCommand(ctx, os.Args[1:], os.Stdout)
			// telemetry.Run treats cancellation as normal daemon shutdown.
			// A signal during COMMIT can leave the command's outcome unknown.
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return errors.New("backend command interrupted, check executor backend status before retrying")
			}
			return err
		}
		return run(ctx)
	}) {
		os.Exit(1)
	}
}

func checkGateNetwork(ctx context.Context, provider sandbox.Provider) error {
	d, ok := provider.(*docker.Provider)
	if !ok {
		return nil
	}
	var member string
	if v := os.Getenv("SANDBOX_DOCKER_GATE_REQUIRE_MEMBER"); v != "" {
		required, err := strconv.ParseBool(v)
		if err != nil {
			return errors.New("SANDBOX_DOCKER_GATE_REQUIRE_MEMBER must be a boolean")
		}
		if required {
			member, err = os.Hostname()
			if err != nil || member == "" {
				return errors.New("SANDBOX_DOCKER_GATE_REQUIRE_MEMBER could not determine the executor hostname")
			}
		}
	}
	if err := d.ResolveGateNetwork(ctx, os.Getenv("SANDBOX_DOCKER_GATE_NETWORK_ID"), member); err != nil {
		return fmt.Errorf("SANDBOX_DOCKER_GATE_NETWORK: %w", err)
	}
	return nil
}

func sandboxProvider(ctx context.Context, revoker sandbox.GateTokenRevoker) (backend.Provider, error) {
	sandboxStallTimeout, err := sandbox.ParseStallTimeout("SANDBOX_STALL_TIMEOUT", os.Getenv("SANDBOX_STALL_TIMEOUT"))
	if err != nil {
		return nil, err
	}

	provider, err := backend.New(backend.Config{
		Backend:             os.Getenv("SANDBOX_BACKEND"),
		GateTokenRevoker:    revoker,
		StallTimeout:        sandboxStallTimeout,
		DockerHost:          os.Getenv("DOCKER_HOST"),
		DockerGateNetwork:   os.Getenv("SANDBOX_DOCKER_GATE_NETWORK"),
		K8sKubeconfig:       os.Getenv("SANDBOX_K8S_KUBECONFIG"),
		K8sContext:          os.Getenv("SANDBOX_K8S_CONTEXT"),
		K8sNamespace:        os.Getenv("SANDBOX_K8S_NAMESPACE"),
		K8sRuntimeClass:     os.Getenv("SANDBOX_K8S_RUNTIME_CLASS"),
		K8sNodeSelector:     os.Getenv("SANDBOX_K8S_NODE_SELECTOR"),
		K8sTolerations:      os.Getenv("SANDBOX_K8S_TOLERATIONS"),
		K8sImagePullSecrets: os.Getenv("SANDBOX_K8S_IMAGE_PULL_SECRETS"),
	})
	if err != nil {
		return nil, err
	}

	if err := checkGateNetwork(ctx, provider); err != nil {
		return nil, err
	}

	return provider, nil
}

func run(ctx context.Context) error {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is required")
	}

	cfg := executor.Config{
		Image:           os.Getenv("EXECUTOR_IMAGE"),
		Workdir:         os.Getenv("EXECUTOR_WORKDIR"),
		ControlplaneURL: os.Getenv("CONTROLPLANE_URL"),
		GateImage:       os.Getenv("EXECUTOR_GATE_IMAGE"),
		// The same OTLP config telemetry.Run reads for this executor, handed on to
		// each session's gate container so its egress spans reach the collector too.
		OTelEndpoint: os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"),
		OTelInsecure: os.Getenv("OTEL_EXPORTER_OTLP_INSECURE") == "true",
		// The web tools' backends (docs/plan/15_web-tools.md): no TAVILY_API_KEY
		// leaves web_search unconfigured, and neither JINA_API_KEY nor
		// WEBFETCH_BASE_URL leaves web_fetch unconfigured (each answers
		// is_error naming what is missing — never a silent default egress);
		// empty base URLs resolve to the public endpoints once a tool is
		// configured. WEBTOOL_ALLOWED_DOMAINS (comma-separated; bare host,
		// IPv4, or *.wildcard) bounds both tools' hosts; empty = unrestricted.
		TavilyAPIKey:     os.Getenv("TAVILY_API_KEY"),
		JinaAPIKey:       os.Getenv("JINA_API_KEY"),
		WebSearchBaseURL: os.Getenv("WEBSEARCH_BASE_URL"),
		WebFetchBaseURL:  os.Getenv("WEBFETCH_BASE_URL"),
	}
	// A missing half of the pair would let unrestricted sandboxes connect
	// directly, bypassing the address checks in the gate.
	if strings.TrimSpace(cfg.GateImage) == "" {
		return errors.New("EXECUTOR_GATE_IMAGE is required")
	}
	if strings.TrimSpace(cfg.ControlplaneURL) == "" {
		return errors.New("CONTROLPLANE_URL is required")
	}
	var err error
	if cfg.PackageImages, err = executor.ParsePackageImages(cfg.Image, os.Getenv("EXECUTOR_PACKAGE_IMAGES")); err != nil {
		return err
	}
	if cfg.WebAllowedDomains, err = splitDomains(os.Getenv("WEBTOOL_ALLOWED_DOMAINS")); err != nil {
		return err
	}
	// The sandbox's containment (#65). Malformed configuration fails startup
	// rather than falling back to the defaults: an operator who meant to cap a
	// sandbox must not run believing they had.
	if cfg.Hardening, err = sandbox.HardeningFromEnv(); err != nil {
		return err
	}
	for env, dst := range map[string]*time.Duration{
		"EXECUTOR_LEASE_TTL": &cfg.LeaseTTL, "EXECUTOR_POLL_INTERVAL": &cfg.PollInterval,
		"EXECUTOR_REAP_INTERVAL": &cfg.ReapInterval, "EXECUTOR_REPO_CLONE_TIMEOUT": &cfg.RepoCloneTimeout,
		"EXECUTOR_MCP_PASS_TIMEOUT":        &cfg.MCPPassTimeout,
		"EXECUTOR_PACKAGE_INSTALL_TIMEOUT": &cfg.PackageInstallTimeout,
	} {
		if v := os.Getenv(env); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				return errors.New(env + " must be a Go duration")
			}
			*dst = d
		}
	}
	// The stall budget is parsed apart from the loop above because its refusals
	// are its own (toolset.ParseStallTimeout), and floored against the longest
	// single step THIS binary can name. A bash call is that step everywhere; the
	// executor's own two are a repository clone and one package manager's
	// install, and both are sharper — each is reported once and then given its
	// whole budget, so an operator who raises either past the stall budget makes
	// every reclaim cancel the same step at the same point (#383, plan 40
	// decision 5). LongestStep picks which of the two to compare against and
	// which knob the refusal names, so an operator is told about the budget they
	// actually raised. Read after the loop, so both are the configured values;
	// an unset one is zero here and cannot lower the floor, since each default
	// is at most toolset.MaxTimeout, which StallFloor already clears.
	step := toolset.LongestStep(
		toolset.NamedStep{Name: "EXECUTOR_REPO_CLONE_TIMEOUT", D: cfg.RepoCloneTimeout},
		toolset.NamedStep{Name: "EXECUTOR_PACKAGE_INSTALL_TIMEOUT", D: cfg.PackageInstallTimeout},
	)
	if v := os.Getenv("EXECUTOR_STALL_TIMEOUT"); v != "" {
		if cfg.StallTimeout, err = toolset.ParseStallTimeout(
			"EXECUTOR_STALL_TIMEOUT", v, step.D); err != nil {
			return err
		}
	} else if err := toolset.CheckStallDefault(
		"EXECUTOR_STALL_TIMEOUT", step.Name,
		executor.DefaultStallTimeout, step.D); err != nil {
		return err
	}
	// Unset takes the 24h default; an explicit "0" disables the idle tier
	// (Config's zero value), matching the knob's documented semantics.
	cfg.SandboxIdleTTL = 24 * time.Hour
	if v := os.Getenv("EXECUTOR_SANDBOX_IDLE_TTL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 0 {
			return errors.New("EXECUTOR_SANDBOX_IDLE_TTL must be a non-negative Go duration (0 disables the idle tier)")
		}
		cfg.SandboxIdleTTL = d
	}
	if v := os.Getenv("EXECUTOR_CHECKPOINT_MAX_BYTES"); v != "" {
		// The upper bound keeps cap+1 arithmetic (restore's decompression
		// budget) far from int64 overflow; 1 PiB is beyond any real spool.
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 || n > 1<<50 {
			return errors.New("EXECUTOR_CHECKPOINT_MAX_BYTES must be a positive byte count of at most 1 PiB")
		}
		cfg.CheckpointMaxBytes = n
	}
	if v := os.Getenv("EXECUTOR_REPO_CLONE_MAX_BYTES"); v != "" {
		// Same bound and shape as the checkpoint budget above: this one meters
		// a clone's spool as its bytes land (plan 25 decision 1).
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 || n > 1<<50 {
			return errors.New("EXECUTOR_REPO_CLONE_MAX_BYTES must be a positive byte count of at most 1 PiB")
		}
		cfg.RepoCloneMaxBytes = n
	}
	if err := executor.ValidateWorkdir(cfg.Workdir); err != nil {
		return fmt.Errorf("EXECUTOR_WORKDIR: %w", err)
	}

	// The pool opens before the sandbox backend because the backend takes a
	// pool-backed gate-token revoker: Reap revokes a session's token before
	// removing its containers (plan 24).
	pool, err := store.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	if pool.Config().MaxConns < executor.MinPoolConns {
		return fmt.Errorf("DATABASE_URL pool_max_conns = %d: the executor needs at least %d connections", pool.Config().MaxConns, executor.MinPoolConns)
	}
	// The listener dials the pool's own parsed config, not DATABASE_URL: only
	// pgxpool's parse consumes the pool_* options the DSN may carry, and pgx
	// would forward them to the server as settings it does not have and
	// refuse the connection over. So this is set here rather than in the
	// literal above, where the pool does not exist yet.
	cfg.ReapKickConn = pool.Config().ConnConfig.Copy()

	provider, err := sandboxProvider(ctx, executor.GateTokenRevoker(pool))
	if err != nil {
		return err
	}

	blobs, err := blobbackend.FromEnv(ctx)
	if err != nil {
		return err
	}
	if blobs == nil {
		slog.Info("object storage not configured; skills will not materialize")
	}

	// The executor decrypts in two places: a github_repository resource's
	// sealed authorization token, opened per clone so the platform can fetch
	// the repository on the session's behalf (plan 25 decision 2), and a
	// vault's bearer credential for an MCP dial the URL matches (plan 29).
	// Egress substitution still decrypts controlplane-side — the gate-config
	// endpoint — never here. Constructing the cipher also fails fast on a
	// misconfigured or unreachable backend, matching the controlplane's wiring.
	// A deployment that grants this identity encrypt only therefore starts
	// clean and fails those two per session; deploy/gcp/environment/iam.tf.
	cipher, err := secretsbackend.FromEnv(ctx)
	if err != nil {
		return err
	}
	if cipher == nil {
		slog.Info("secrets cipher not configured; github_repository resources will not clone and vault-credentialed MCP dials will fail")
	}

	// A build made without `make ripgrep` still runs, and its grep answers
	// every call with a tool error saying why; this says so once, up front,
	// for each sandbox architecture whose rg this build cannot hand out.
	for _, u := range ripgrep.Check() {
		slog.Warn("the grep tool cannot run in a linux/"+u.Arch+" sandbox in this build: every grep call there will be a tool error",
			"arch", "linux/"+u.Arch, "error", u.Err)
	}
	slog.Info("starting executor", "version", version.Version)
	return executor.New(pool, events.NewLog(pool), queue.New(pool), provider, blobs, cipher, cfg).Run(ctx)
}
