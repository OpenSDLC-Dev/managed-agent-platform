package api

import (
	"context"
	"net/http"
	"strings"
	"sync"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/federation"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gateconfig"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/login"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/telemetry"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"
)

type server struct {
	pool      *pgxpool.Pool
	log       *events.Log
	broker    *events.Broker
	queue     *queue.Queue
	blobs     blob.Store
	cipher    secrets.Cipher
	login     *login.Manager
	rp        *identity.RelyingParty
	verifier  *identity.Verifier
	workloads *federation.Resolver
	authMode  login.Mode
	// dreamRunner records that this process ticks a dream runner (plan 41
	// §4.7). False is DREAM_TICK_INTERVAL="0", the one configuration in which
	// a created dream would never reach a terminal state — the timeout is the
	// runner's too — so POST /v1/dreams then refuses. The other four routes
	// never read it.
	dreamRunner bool
	// setupMapGrantsAdmin is the verifier's immutable first-admin policy, not
	// the caller's mapped role. An unmatched person cannot bypass that policy.
	setupMapGrantsAdmin bool
	// At most one detached recovery rotation per environment.
	rotating sync.Map
	// objectDeletes is this process's sweeper wake (plan 50): a delete enqueues
	// the object keys it orphans and then asks the sweeper to look now. Nil
	// where no sweeper runs beside the handler, which is every test that does
	// not care how soon the bytes go, and there it means the sweep happens on
	// its interval instead. Nothing is ever lost by its absence — the queue is
	// the durable statement, and the wake only brings a drain forward.
	objectDeletes *ObjectDeleteQueue
}

// newServer is the assembly NewHandler and StartDeploymentScheduler share: a
// scheduled fire is a full session creation, so the scheduler needs the same
// server the handlers run on — minus the mux and the verifier, which are
// HTTP's.
func newServer(pool *pgxpool.Pool, blobs blob.Store, cipher secrets.Cipher) *server {
	return &server{pool: pool, log: events.NewLog(pool), broker: events.NewBroker(pool), queue: queue.New(pool), blobs: blobs, cipher: cipher}
}

// Option is an optional handler setting or collaborator.
type Option func(*server)

// WithLogin installs native browser login. Existing private credentials remain
// available until their planned removal; public /v1 never accepts a cookie.
func WithLogin(manager *login.Manager, rp *identity.RelyingParty) Option {
	return func(s *server) {
		s.login, s.rp = manager, rp
		if manager != nil {
			s.authMode = manager.Mode()
		}
	}
}

// WithDreamRunner tells the handler that this process ticks a dream runner,
// which is what lets POST /v1/dreams accept a create (plan 41 §4.7).
func WithDreamRunner() Option { return func(s *server) { s.dreamRunner = true } }

// WithObjectDeletes hands the handler the wake of the sweeper running beside it
// (plan 50), so a delete's enqueued keys are drained now rather than at the
// sweeper's next interval. Without it the deployment is correct and a little
// slower to free bytes, which is the deliberate shape of a wake that nothing
// depends on.
func WithObjectDeletes(q *ObjectDeleteQueue) Option {
	return func(s *server) { s.objectDeletes = q }
}

// NewHandler assembles the control-plane HTTP surface over the given pool.
// blobs is the object store backing skill archives; nil deploys without
// object storage — everything serves except the storage-backed skill routes,
// which answer with a configuration error. cipher seals vault credential
// secrets; nil deploys without one — vault metadata CRUD serves, while the
// secret-bearing paths (credential create/update with secret fields, the
// validate probe) answer with a configuration error (fails closed, plan 12 D1).
// verifier authenticates IdP credentials; password mode has no JWT verifier.
// WithLogin adds native browser sessions on private routes only. With neither,
// management auth has no human lane. Owned keys still enforce roles. Two request shapes
// deliberately differ from pre-plan-31 behavior (see dispatchManagementAuth):
// requireAPIKey refuses a repeated x-api-key field in every mode, and an
// environment key offered as a Bearer on a management route is answered as the
// reference answers one (answerEnvironmentKey), in every mode for a request
// that offers no selected private human credential beside it.
func NewHandler(pool *pgxpool.Pool, blobs blob.Store, cipher secrets.Cipher, verifier *identity.Verifier, opts ...Option) http.Handler {
	s := newServer(pool, blobs, cipher)
	s.verifier, s.authMode = verifier, login.ModeDisabled
	s.workloads = federation.NewResolver()
	if verifier != nil {
		s.setupMapGrantsAdmin = verifier.RoleMapGrantsAdmin()
		s.authMode = login.Mode(verifier.Mode())
	}
	for _, opt := range opts {
		opt(s)
	}
	mux := http.NewServeMux()

	mux.HandleFunc("GET "+cliAuthorizePath, s.cliAuthorize)
	mux.HandleFunc("POST "+cliAuthorizePath, s.cliAuthorize)
	mux.HandleFunc("POST "+cliTokenPath, s.cliToken)
	mux.HandleFunc("GET /v1/organizations/workspaces", cliAdminRead(s.handle(identity.RoleAdmin, s.cliWorkspaces)))
	mux.HandleFunc("POST /v1/organizations/environments/{id}/tokens", noStore(s.handle(identity.RoleAdmin, s.createFleetKey)))
	mux.HandleFunc("GET /v1/organizations/api_keys", noStore(cliAdminRead(s.handle(identity.RoleAdmin, s.listAdminAPIKeys))))
	mux.HandleFunc("GET /v1/organizations/api_keys/{id}", noStore(cliAdminRead(s.handle(identity.RoleAdmin, s.getAdminAPIKey))))

	mux.HandleFunc("POST /v1/agents", s.handle(identity.RoleDeveloper, s.createAgent))
	mux.HandleFunc("GET /v1/agents", s.handle(identity.RoleDeveloper, s.listAgents))
	mux.HandleFunc("GET /v1/agents/{id}", s.handle(identity.RoleDeveloper, s.getAgent))
	mux.HandleFunc("POST /v1/agents/{id}", s.handle(identity.RoleDeveloper, s.updateAgent)) // update is POST on the wire, not PATCH
	mux.HandleFunc("GET /v1/agents/{id}/versions", s.handle(identity.RoleDeveloper, s.listAgentVersions))
	mux.HandleFunc("POST /v1/agents/{id}/archive", s.handle(identity.RoleDeveloper, s.archiveAgent))

	mux.HandleFunc("POST /v1/environments", s.handle(identity.RoleDeveloper, s.createEnvironment))
	mux.HandleFunc("GET /v1/environments", s.handle(identity.RoleDeveloper, s.listEnvironments))
	mux.HandleFunc("GET /v1/environments/{id}", s.handle(identity.RoleDeveloper, s.getEnvironment))
	mux.HandleFunc("POST /v1/environments/{id}", s.handle(identity.RoleDeveloper, s.updateEnvironment))
	mux.HandleFunc("DELETE /v1/environments/{id}", s.handle(identity.RoleDeveloper, s.deleteEnvironment))
	mux.HandleFunc("POST /v1/environments/{id}/archive", s.handle(identity.RoleDeveloper, s.archiveEnvironment))

	mux.HandleFunc("POST /v1/deployments", s.handle(identity.RoleDeveloper, s.createDeployment))
	mux.HandleFunc("GET /v1/deployments", s.handle(identity.RoleDeveloper, s.listDeployments))
	mux.HandleFunc("GET /v1/deployments/{id}", s.handle(identity.RoleDeveloper, s.getDeployment))
	mux.HandleFunc("POST /v1/deployments/{id}", s.handle(identity.RoleDeveloper, s.updateDeployment))
	mux.HandleFunc("POST /v1/deployments/{id}/archive", s.handle(identity.RoleDeveloper, s.archiveDeployment))
	mux.HandleFunc("POST /v1/deployments/{id}/pause", s.handle(identity.RoleDeveloper, s.pauseDeployment))
	mux.HandleFunc("POST /v1/deployments/{id}/unpause", s.handle(identity.RoleDeveloper, s.unpauseDeployment))
	// RoleDeveloper because it does session-create's work, not because it
	// looks like a read (plan 37 §5.1).
	mux.HandleFunc("POST /v1/deployments/{id}/run", s.handle(identity.RoleDeveloper, s.runDeployment))

	mux.HandleFunc("GET /v1/deployment_runs", s.handle(identity.RoleDeveloper, s.listDeploymentRuns))
	mux.HandleFunc("GET /v1/deployment_runs/{id}", s.handle(identity.RoleDeveloper, s.getDeploymentRun))

	mux.HandleFunc("POST /v1/sessions", s.handle(identity.RoleDeveloper, s.createSession))
	mux.HandleFunc("GET /v1/sessions", s.handle(identity.RoleDeveloper, s.listSessions))
	mux.HandleFunc("GET /v1/sessions/{id}", s.handle(identity.RoleDeveloper, s.getSession))
	mux.HandleFunc("POST /v1/sessions/{id}", s.handle(identity.RoleDeveloper, s.updateSession))
	mux.HandleFunc("DELETE /v1/sessions/{id}", s.handle(identity.RoleDeveloper, s.deleteSession))
	mux.HandleFunc("POST /v1/sessions/{id}/archive", s.handle(identity.RoleDeveloper, s.archiveSession))

	mux.HandleFunc("POST /v1/sessions/{id}/events", s.handle(identity.RoleDeveloper, s.sendSessionEvents))
	mux.HandleFunc("GET /v1/sessions/{id}/events", s.handle(identity.RoleDeveloper, s.listSessionEvents))
	mux.HandleFunc("GET /v1/sessions/{id}/events/stream", s.resourceHandler(identity.RoleDeveloper, s.streamSessionEvents))

	mux.HandleFunc("GET /v1/sessions/{id}/threads", s.handle(identity.RoleDeveloper, s.listThreads))
	mux.HandleFunc("GET /v1/sessions/{id}/threads/{tid}", s.handle(identity.RoleDeveloper, s.getThread))
	mux.HandleFunc("POST /v1/sessions/{id}/threads/{tid}/archive", s.handle(identity.RoleDeveloper, s.archiveThread))
	mux.HandleFunc("GET /v1/sessions/{id}/threads/{tid}/events", s.handle(identity.RoleDeveloper, s.listThreadEvents))
	mux.HandleFunc("GET /v1/sessions/{id}/threads/{tid}/stream", s.resourceHandler(identity.RoleDeveloper, s.streamThreadEvents))

	mux.HandleFunc("GET /v1/sessions/{id}/resources", s.handle(identity.RoleDeveloper, s.listSessionResources))
	mux.HandleFunc("POST /v1/sessions/{id}/resources", s.handle(identity.RoleDeveloper, s.addSessionResource))
	mux.HandleFunc("GET /v1/sessions/{id}/resources/{rid}", s.handle(identity.RoleDeveloper, s.getSessionResource))
	mux.HandleFunc("POST /v1/sessions/{id}/resources/{rid}", s.handle(identity.RoleDeveloper, s.updateSessionResource))
	mux.HandleFunc("DELETE /v1/sessions/{id}/resources/{rid}", s.handle(identity.RoleDeveloper, s.deleteSessionResource))

	mux.HandleFunc("POST /v1/vaults", s.handle(identity.RoleDeveloper, s.createVault))
	mux.HandleFunc("GET /v1/vaults", s.handle(identity.RoleDeveloper, s.listVaults))
	mux.HandleFunc("GET /v1/vaults/{id}", s.handle(identity.RoleDeveloper, s.getVault))
	mux.HandleFunc("POST /v1/vaults/{id}", s.handle(identity.RoleDeveloper, s.updateVault))
	mux.HandleFunc("DELETE /v1/vaults/{id}", s.handle(identity.RoleDeveloper, s.deleteVault))
	mux.HandleFunc("POST /v1/vaults/{id}/archive", s.handle(identity.RoleDeveloper, s.archiveVault))
	// A credential takes its vault's role: the reference lets a developer manage
	// both (plan 69 decision 4).
	mux.HandleFunc("POST /v1/vaults/{id}/credentials", s.handle(identity.RoleDeveloper, s.createVaultCredential))
	mux.HandleFunc("GET /v1/vaults/{id}/credentials", s.handle(identity.RoleDeveloper, s.listVaultCredentials))
	mux.HandleFunc("GET /v1/vaults/{id}/credentials/{cid}", s.handle(identity.RoleDeveloper, s.getVaultCredential))
	mux.HandleFunc("POST /v1/vaults/{id}/credentials/{cid}", s.handle(identity.RoleDeveloper, s.updateVaultCredential))
	mux.HandleFunc("DELETE /v1/vaults/{id}/credentials/{cid}", s.handle(identity.RoleDeveloper, s.deleteVaultCredential))
	mux.HandleFunc("POST /v1/vaults/{id}/credentials/{cid}/archive", s.handle(identity.RoleDeveloper, s.archiveVaultCredential))
	mux.HandleFunc("POST /v1/vaults/{id}/credentials/{cid}/mcp_oauth_validate", s.handle(identity.RoleDeveloper, s.validateVaultCredential))

	mux.HandleFunc("POST /v1/skills", s.handle(identity.RoleDeveloper, s.createSkill))
	mux.HandleFunc("GET /v1/skills", s.handle(identity.RoleDeveloper, s.listSkills))
	mux.HandleFunc("GET /v1/skills/{id}", s.handle(identity.RoleDeveloper, s.getSkill))
	mux.HandleFunc("DELETE /v1/skills/{id}", s.handle(identity.RoleDeveloper, s.deleteSkill))
	mux.HandleFunc("POST /v1/skills/{id}/versions", s.handle(identity.RoleDeveloper, s.createSkillVersion))
	mux.HandleFunc("GET /v1/skills/{id}/versions", s.handle(identity.RoleDeveloper, s.listSkillVersions))
	mux.HandleFunc("GET /v1/skills/{id}/versions/{version}", s.handle(identity.RoleDeveloper, s.getSkillVersion))
	mux.HandleFunc("DELETE /v1/skills/{id}/versions/{version}", s.handle(identity.RoleDeveloper, s.deleteSkillVersion))
	mux.HandleFunc("GET /v1/skills/{id}/versions/{version}/content", s.resourceHandler(identity.RoleDeveloper, s.downloadSkillVersion)) // streams the archive; not a typed handler

	mux.HandleFunc("POST /v1/files", s.handle(identity.RoleDeveloper, s.createFile))
	mux.HandleFunc("GET /v1/files", s.handle(identity.RoleDeveloper, s.listFiles))
	mux.HandleFunc("GET /v1/files/{id}", s.handle(identity.RoleDeveloper, s.getFile))
	mux.HandleFunc("DELETE /v1/files/{id}", s.handle(identity.RoleDeveloper, s.deleteFile))
	mux.HandleFunc("GET /v1/files/{id}/content", s.resourceHandler(identity.RoleDeveloper, s.downloadFile)) // streams the object; not a typed handler

	mux.HandleFunc("POST /v1/memory_stores", s.handle(identity.RoleDeveloper, s.createMemoryStore))
	mux.HandleFunc("GET /v1/memory_stores", s.handle(identity.RoleDeveloper, s.listMemoryStores))
	mux.HandleFunc("GET /v1/memory_stores/{id}", s.handle(identity.RoleDeveloper, s.getMemoryStore))
	mux.HandleFunc("POST /v1/memory_stores/{id}", s.handle(identity.RoleDeveloper, s.updateMemoryStore))
	mux.HandleFunc("DELETE /v1/memory_stores/{id}", s.handle(identity.RoleDeveloper, s.deleteMemoryStore))
	mux.HandleFunc("POST /v1/memory_stores/{id}/archive", s.handle(identity.RoleDeveloper, s.archiveMemoryStore))
	mux.HandleFunc("POST /v1/memory_stores/{id}/memories", s.handle(identity.RoleDeveloper, s.createMemory))
	mux.HandleFunc("GET /v1/memory_stores/{id}/memories", s.handle(identity.RoleDeveloper, s.listMemories))
	mux.HandleFunc("GET /v1/memory_stores/{id}/memories/{mid}", s.handle(identity.RoleDeveloper, s.getMemory))
	mux.HandleFunc("POST /v1/memory_stores/{id}/memories/{mid}", s.handle(identity.RoleDeveloper, s.updateMemory))
	mux.HandleFunc("DELETE /v1/memory_stores/{id}/memories/{mid}", s.handle(identity.RoleDeveloper, s.deleteMemory))
	mux.HandleFunc("GET /v1/memory_stores/{id}/memory_versions", s.handle(identity.RoleDeveloper, s.listMemoryVersions))
	mux.HandleFunc("GET /v1/memory_stores/{id}/memory_versions/{vid}", s.handle(identity.RoleDeveloper, s.getMemoryVersion))
	// Redaction is admin, alone in this family: it is a compliance action that
	// destroys history (plan 36 decision 14, plan 69 decision 4).
	mux.HandleFunc("POST /v1/memory_stores/{id}/memory_versions/{vid}/redact", s.handle(identity.RoleAdmin, s.redactMemoryVersion))

	// Dreams (plan 41 §5.1): the memory family's consolidation job. Every route
	// is developer: the reads like every read, and create and both lifecycle
	// actions because each one starts or ends work against a memory store, which
	// is where the store surface itself puts the line.
	mux.HandleFunc("POST /v1/dreams", s.handle(identity.RoleDeveloper, s.createDream))
	mux.HandleFunc("GET /v1/dreams", s.handle(identity.RoleDeveloper, s.listDreams))
	mux.HandleFunc("GET /v1/dreams/{id}", s.handle(identity.RoleDeveloper, s.getDream))
	mux.HandleFunc("POST /v1/dreams/{id}/archive", s.handle(identity.RoleDeveloper, s.archiveDream))
	mux.HandleFunc("POST /v1/dreams/{id}/cancel", s.handle(identity.RoleDeveloper, s.cancelDream))

	// Existing environment-key management routes mirror the reference console's
	// private paths. During rollout they retain management-key and IdP lanes
	// beside native cookies (loginauth.go); this is not every private route's
	// admission policy. Issuing a worker credential is the credential surface
	// the reference gates behind console roles, and the whole SECTION is gated —
	// list included — because knowing which hosts hold keys, and their names, is
	// itself the inventory an attacker would want. `admin` rather than
	// `developer` is a local judgment recorded as INFERRED in docs/DIVERGENCES.md:
	// the reference's Developer role can manage API keys, so a future recording
	// may justify relaxing this.
	mux.HandleFunc("POST "+consoleTokensPath, noStore(s.handle(identity.RoleAdmin, s.createEnvironmentKey)))
	mux.HandleFunc("GET "+consoleTokensPath, s.handle(identity.RoleAdmin, s.listEnvironmentKeys))
	mux.HandleFunc("POST "+consoleRevokePath, s.handleNoContent(identity.RoleAdmin, s.revokeEnvironmentKey))
	for _, pattern := range []string{consoleTokensPath, consoleRevokePath} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			writeError(w, r, errMethodNotAllowed)
		})
	}

	// Management-key issuance (plan 32 slice 2, #378), on the reference's own
	// `/api/console/` prefix rather than the `/api/oauth/` one above — it uses
	// both, and each surface keeps the one it was recorded under. Developers
	// manage only their owned rows; admins manage all non-preset rows. The
	// handlers enforce row permission and fence current authority through commit.
	//
	// Key creation and updates require the browser. Only the two organization
	// audit reads above are public, both under the CLI org:admin grant.
	//
	// The update is served twice: on the reference's own route, which names no
	// workspace, and on the workspace-scoped one served first, kept as an alias
	// (#820).
	mux.HandleFunc("POST "+consoleAPIKeysPath, noStore(s.handle(identity.RoleDeveloper, s.createAPIKey)))
	mux.HandleFunc("GET "+consoleAPIKeysPath, s.handle(identity.RoleDeveloper, s.listAPIKeys))
	mux.HandleFunc("POST "+consoleOrgAPIKeyPath, s.handle(identity.RoleDeveloper, s.updateAPIKey))
	mux.HandleFunc("POST "+consoleAPIKeyPath, s.handle(identity.RoleDeveloper, s.updateWorkspaceAPIKey))
	mux.HandleFunc("GET "+consoleWorkspacesPath, s.handle(identity.RoleAdmin, s.listWorkspaces))
	mux.HandleFunc("POST "+consoleWorkspacesPath, s.handle(identity.RoleAdmin, s.createWorkspace))
	mux.HandleFunc("GET "+consoleWorkspacePath, s.handle(identity.RoleAdmin, s.getWorkspace))
	mux.HandleFunc("POST "+consoleWorkspacePath, s.handle(identity.RoleAdmin, s.editWorkspace))
	mux.HandleFunc("POST "+consoleWorkspaceArchivePath, s.handle(identity.RoleAdmin, s.archiveWorkspace))
	mux.HandleFunc("GET "+consoleWorkspaceKeyOwnersPath, s.handle(identity.RoleAdmin, s.workspaceKeyOwners))
	mux.HandleFunc("GET "+consoleWorkspaceMembersPath, s.handle(identity.RoleAdmin, s.workspaceMembers))
	mux.HandleFunc("POST "+consoleWorkspaceMembersPath, s.handle(identity.RoleAdmin, s.grantWorkspaceMember))
	mux.HandleFunc("DELETE "+consoleWorkspaceMemberPath, s.handle(identity.RoleAdmin, s.removeWorkspaceMember))
	for _, pattern := range []string{consoleAPIKeysPath, consoleAPIKeyPath, consoleOrgAPIKeyPath, consoleWorkspacesPath, consoleWorkspacePath, consoleWorkspaceArchivePath, consoleWorkspaceKeyOwnersPath, consoleWorkspaceMembersPath, consoleWorkspaceMemberPath} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			writeError(w, r, errMethodNotAllowed)
		})
	}

	// This new private surface is cookie-only. Its target re-enters dispatchAuth
	// so worker/gate lanes are never bypassed by forwarding to the shared mux.
	proxy := s.serveConsoleProxy(mux)
	mux.HandleFunc(consoleProxyPath, roleGate(identity.RoleDeveloper, proxy))
	mux.HandleFunc(consoleProxyRootPath, roleGate(identity.RoleDeveloper, proxy))

	// Webhooks have a Console route only. They never enter the public /v1 mux.
	mux.HandleFunc("POST "+consoleWebhooksPath, noStore(s.handle(identity.RoleAdmin, s.createWebhook)))
	mux.HandleFunc("GET "+consoleWebhooksPath, noStore(s.handle(identity.RoleAdmin, s.listWebhooks)))
	mux.HandleFunc("GET "+consoleWebhookPath, noStore(s.handle(identity.RoleAdmin, s.getWebhook)))
	mux.HandleFunc("POST "+consoleWebhookPath, noStore(s.handle(identity.RoleAdmin, s.updateWebhook)))
	mux.HandleFunc("DELETE "+consoleWebhookPath, noStore(s.handle(identity.RoleAdmin, s.deleteWebhook)))

	// Administration surfaces require native browser sessions.
	// Dispatch enforces cookie-only admission; each handler checks provenance too.
	mux.HandleFunc("GET "+consoleMembersPath, noStore(s.handle(identity.RoleAdmin, s.listMembers)))
	mux.HandleFunc("POST "+consoleMembersPath, noStore(s.handle(identity.RoleAdmin, s.createMember)))
	mux.HandleFunc("GET "+consoleMemberPath, noStore(s.handle(identity.RoleAdmin, s.getMember)))
	mux.HandleFunc("POST "+consoleMemberPath, noStore(s.handle(identity.RoleAdmin, s.updateMember)))
	mux.HandleFunc("DELETE "+consoleMemberPath, noStore(s.handle(identity.RoleAdmin, s.removeMember)))
	mux.HandleFunc("GET "+consoleIssuersPath, noStore(s.handle(identity.RoleAdmin, s.getFederationIssuer)))
	mux.HandleFunc("POST "+consoleIssuersPath, noStore(s.handle(identity.RoleAdmin, s.saveFederationIssuer)))
	mux.HandleFunc("GET "+consoleIssuerPath, noStore(s.handle(identity.RoleAdmin, s.getFederationIssuer)))
	mux.HandleFunc("POST "+consoleIssuerPath, noStore(s.handle(identity.RoleAdmin, s.saveFederationIssuer)))
	mux.HandleFunc("GET "+consoleRulesPath, noStore(s.handle(identity.RoleAdmin, s.getFederationRule)))
	mux.HandleFunc("POST "+consoleRulesPath, noStore(s.handle(identity.RoleAdmin, s.saveFederationRule)))
	mux.HandleFunc("GET "+consoleRulePath, noStore(s.handle(identity.RoleAdmin, s.getFederationRule)))
	mux.HandleFunc("POST "+consoleRulePath, noStore(s.handle(identity.RoleAdmin, s.saveFederationRule)))
	mux.HandleFunc("GET "+consoleServiceAccountsPath, noStore(s.handle(identity.RoleAdmin, s.listServiceAccounts)))
	mux.HandleFunc("POST "+consoleServiceAccountsPath, noStore(s.handle(identity.RoleAdmin, s.createServiceAccount)))
	mux.HandleFunc("GET "+consoleServiceAccountPath, noStore(s.handle(identity.RoleAdmin, s.getServiceAccount)))
	mux.HandleFunc("POST "+consoleServiceAccountPath, noStore(s.handle(identity.RoleAdmin, s.updateServiceAccount)))
	mux.HandleFunc("POST "+consoleServiceAccountArchivePath, noStore(s.handle(identity.RoleAdmin, s.archiveServiceAccount)))
	mux.HandleFunc("GET "+consoleAgentsOverviewPath, noStore(s.handle(identity.RoleDeveloper, s.agentsOverview)))
	mux.HandleFunc("GET "+consoleSessionsPath, noStore(s.handle(identity.RoleDeveloper, s.consoleSessions)))
	mux.HandleFunc("GET "+consoleSessionCreatorsPath, noStore(s.handle(identity.RoleDeveloper, s.sessionCreators)))
	mux.HandleFunc("GET "+consoleDeploymentInitiatorPath, noStore(s.handle(identity.RoleAdmin, s.getDeploymentInitiator)))
	mux.HandleFunc("POST "+consoleDeploymentInitiatorPath, noStore(s.handle(identity.RoleAdmin, s.setDeploymentInitiator)))
	for _, pattern := range []string{consoleWebhooksPath, consoleWebhookPath, consoleMembersPath, consoleMemberPath, consoleServiceAccountsPath, consoleServiceAccountPath, consoleServiceAccountArchivePath, consoleIssuersPath, consoleIssuerPath, consoleRulesPath, consoleRulePath, consoleDeploymentInitiatorPath, consoleAgentsOverviewPath, consoleSessionsPath, consoleSessionCreatorsPath} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			writeError(w, r, errMethodNotAllowed)
		})
	}

	mux.HandleFunc("GET /api/auth/config", noStore(s.handle(identity.RoleUser, s.authConfig)))
	mux.HandleFunc("GET /api/auth/login", noStore(roleGate(identity.RoleUser, s.loginStart)))
	mux.HandleFunc("POST /api/auth/login", noStore(roleGate(identity.RoleUser, s.loginPost)))
	mux.HandleFunc("GET /api/auth/callback", noStore(roleGate(identity.RoleUser, s.loginCallback)))
	mux.HandleFunc("GET /api/auth/workspaces", noStore(s.handle(identity.RoleUser, s.authWorkspaces)))
	mux.HandleFunc("GET /api/auth/session", noStore(s.handle(identity.RoleUser, s.authSession)))
	mux.HandleFunc("POST /api/auth/logout", noStore(roleGate(identity.RoleUser, s.logout)))
	for _, pattern := range []string{"/api/auth/config", "/api/auth/login", "/api/auth/callback", "/api/auth/workspaces", "/api/auth/session", "/api/auth/logout"} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Pragma", "no-cache")
			writeError(w, r, errMethodNotAllowed)
		})
	}

	mux.HandleFunc("POST "+consoleSetupCodePath, noStore(roleGate(identity.RoleUser, s.redeemSetup)))
	// The route completeness guard distinguishes fallback closures from typed
	// handlers by their literal shape, so keep these headers in the closure.
	mux.HandleFunc(consoleSetupCodePath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		writeError(w, r, errMethodNotAllowed)
	})

	// Internal gate-config endpoint — not on the public /v1 wire. A session's
	// egress gate authenticates with its per-session gtk_ token (its own auth
	// lane in dispatchAuth) and fetches its networking policy + resolved
	// credentials. The method-less pattern keeps the wire error envelope on a
	// non-GET.
	mux.HandleFunc("GET "+gateconfig.Path, s.handle(identity.RoleNone, s.getGateConfig))
	mux.HandleFunc(gateconfig.Path, func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, errMethodNotAllowed)
	})

	// The mux's built-in 404/405 write plain text; clients expect the wire
	// error envelope, so register explicit fallbacks: "/" for unknown paths
	// and a method-less pattern per route for unsupported methods. An unknown
	// path takes the reference's own words, which differ in one letter by
	// where the path falls (#540): "Not Found" under the deployment and dream
	// routes (2026-09-12-console-141 `deployment.final-runs`, 2026-09-05-dreams
	// `rec91.control.dreams.extra-segment`), "Not found" everywhere else that
	// was recorded (`/v1/dreamz`, `/v1/outcomes`, `/v1/work`, an unknown
	// memory-store subpath among them). An unsupported method is a 405 but on
	// one route the reference answers otherwise (errUnsupportedMethod).
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, errUnknownPath(r))
	})
	for _, pattern := range []string{
		adminAPIKeysPath, adminAPIKeysPath + "/{id}", "/v1/organizations/environments/{id}/tokens",
		"/v1/agents", "/v1/agents/{id}", "/v1/agents/{id}/versions", "/v1/agents/{id}/archive",
		"/v1/environments", "/v1/environments/{id}", "/v1/environments/{id}/archive",
		"/v1/sessions", "/v1/sessions/{id}", "/v1/sessions/{id}/archive",
		"/v1/sessions/{id}/events", "/v1/sessions/{id}/events/stream",
		"/v1/sessions/{id}/threads", "/v1/sessions/{id}/threads/{tid}", "/v1/sessions/{id}/threads/{tid}/archive",
		"/v1/sessions/{id}/threads/{tid}/events", "/v1/sessions/{id}/threads/{tid}/stream",
		"/v1/sessions/{id}/resources", "/v1/sessions/{id}/resources/{rid}",
		"/v1/vaults", "/v1/vaults/{id}", "/v1/vaults/{id}/archive",
		"/v1/vaults/{id}/credentials", "/v1/vaults/{id}/credentials/{cid}",
		"/v1/vaults/{id}/credentials/{cid}/archive",
		"/v1/vaults/{id}/credentials/{cid}/mcp_oauth_validate",
		"/v1/skills", "/v1/skills/{id}", "/v1/skills/{id}/versions",
		"/v1/skills/{id}/versions/{version}", "/v1/skills/{id}/versions/{version}/content",
		"/v1/files", "/v1/files/{id}", "/v1/files/{id}/content",
		"/v1/memory_stores", "/v1/memory_stores/{id}", "/v1/memory_stores/{id}/archive",
		"/v1/memory_stores/{id}/memories", "/v1/memory_stores/{id}/memories/{mid}",
		"/v1/memory_stores/{id}/memory_versions", "/v1/memory_stores/{id}/memory_versions/{vid}",
		"/v1/memory_stores/{id}/memory_versions/{vid}/redact",
		"/v1/dreams", "/v1/dreams/{id}",
		"/v1/dreams/{id}/archive", "/v1/dreams/{id}/cancel",
		"/v1/deployments", "/v1/deployments/{id}", "/v1/deployments/{id}/archive",
		"/v1/deployments/{id}/pause", "/v1/deployments/{id}/unpause",
		"/v1/deployments/{id}/run",
		"/v1/deployment_runs", "/v1/deployment_runs/{id}",
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			writeError(w, r, errUnsupportedMethod(r))
		})
	}

	// Execution stays on worker credentials. Developers can inspect stats
	// and read or edit one item. Authenticate before any mux redirects.
	mux.HandleFunc("GET /v1/environments/{id}/work", s.handle(identity.RoleNone, s.listWork))
	mux.HandleFunc("GET /v1/environments/{id}/work/poll", noStore(roleGate(identity.RoleNone, s.pollWork))) // emits trace headers; not a typed handler
	mux.HandleFunc("GET /v1/environments/{id}/work/stats", s.handle(identity.RoleDeveloper, s.statsWork))   // literal segment beats {work_id}
	mux.HandleFunc("GET /v1/environments/{id}/work/{work_id}", s.handle(identity.RoleDeveloper, s.getWork))
	mux.HandleFunc("POST /v1/environments/{id}/work/{work_id}", s.handle(identity.RoleDeveloper, s.updateWork)) // metadata patch
	mux.HandleFunc("POST /v1/environments/{id}/work/{work_id}/ack", s.handle(identity.RoleNone, s.ackWork))
	mux.HandleFunc("POST /v1/environments/{id}/work/{work_id}/tool-start", s.handle(identity.RoleNone, s.startWorkerTool))
	mux.HandleFunc("GET /v1/environments/{id}/work/{work_id}/stop-status", noStore(s.handle(identity.RoleNone, s.workerStopStatus)))
	mux.HandleFunc("POST /v1/environments/{id}/work/{work_id}/heartbeat", s.handle(identity.RoleNone, s.heartbeatWork))
	mux.HandleFunc("POST /v1/environments/{id}/work/{work_id}/stop", s.handle(identity.RoleNone, s.stopWork))
	// Method-less 405 fallbacks. No explicit ".../work/poll" or ".../work/stats"
	// entry: it would be ambiguous against "GET .../work/{work_id}" (more specific
	// in path, less in method — neither dominates, so the mux panics). The
	// ".../work/{work_id}" fallback answers other non-GET methods on those literal
	// paths (PUT/DELETE) with a 405 (work_id="poll"/"stats"); a POST there routes
	// to the metadata update, which — given a valid patch body — refuses "poll"
	// as a work id with the reference's 400 (checkWorkID), as the reference's own
	// POST route was recorded doing (an empty or malformed body is a 400 first,
	// since body validation precedes the id check).
	for _, pattern := range []string{
		"/v1/environments/{id}/work",
		"/v1/environments/{id}/work/{work_id}",
		"/v1/environments/{id}/work/{work_id}/ack",
		"/v1/environments/{id}/work/{work_id}/tool-start",
		"/v1/environments/{id}/work/{work_id}/stop-status",
		"/v1/environments/{id}/work/{work_id}/heartbeat",
		"/v1/environments/{id}/work/{work_id}/stop",
	} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			writeError(w, r, errMethodNotAllowed)
		})
	}
	mux.HandleFunc("/v1/environments/{id}/work/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, r, errUnknownPath(r))
	})

	return withRequestID(withTracing(s.dispatchLoginAuth(mux)))
}

// managedWorkRoute selects only the three management operations. Ask the
// same router that will dispatch them so /poll stays worker-only, including
// when a literal is percent-encoded or the method is HEAD.
func managedWorkRoute(mux *http.ServeMux, r *http.Request) bool {
	if !isWorkPath(r.URL.Path) {
		return false
	}
	switch servedPattern(mux, r) {
	case "GET /v1/environments/{id}/work/stats",
		"GET /v1/environments/{id}/work/{work_id}",
		"POST /v1/environments/{id}/work/{work_id}":
		return true
	}
	return false
}

// dispatchAuth authenticates before ServeMux redirects or routes a request.
// Worker-facing resource reads admit environment credentials or management
// keys; work management is shared, execution and Gate stay private. Public management
// accepts owned keys in either header.
// The router is needed to select the recorded environment-key refusal (#840).
func dispatchAuth(pool *pgxpool.Pool, next *http.ServeMux) http.Handler {
	work := requireEnvironmentKey(pool, next)
	workToken := requireWorkToken(pool, next)
	mgmt := dispatchManagementAuth(pool, next)
	workManagement := dualAuth(work, mgmt)
	gate := requireGateToken(pool, next)
	// Worker session reads and events have a scoped credential. Owned keys
	// and other management credentials use the shared management handler.
	sessionEvents := dualAuth(requireEnvironmentKeyForSession(pool, next), mgmt)
	skillReads := dualAuth(requireEnvironmentKey(pool, next), mgmt)
	fileReads := dualAuth(requireSelfHostedEnvironmentKey(pool, next), mgmt)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Split on real slashes, as ServeMux does. An encoded %2F must never
		// forge a worker segment. Encoded literals can instead miss this narrow
		// machine classification and land on management auth. RoleNone then
		// refuses an owned key (or an off-/v1 human) before a work/gate handler.
		p := r.URL.EscapedPath()
		switch {
		case isWorkTokenBearer(r) && isWorkTokenPath(r, p):
			// A worker's sessions token, on the families it can reach at all
			// (worktokenauth.go); first, because its wtk_ shape is what no
			// other credential carries, so nothing else is misrouted.
			workToken.ServeHTTP(w, r)
		case managedWorkRoute(next, r):
			workManagement.ServeHTTP(w, r)
		case isWorkPath(p):
			work.ServeHTTP(w, r)
		case isGateConfigPath(p):
			gate.ServeHTTP(w, r)
		case isSessionEventsPath(p), r.Method == http.MethodGet && isBareSessionPath(p):
			sessionEvents.ServeHTTP(w, r)
		case r.Method == http.MethodGet && isSkillReadPath(p):
			skillReads.ServeHTTP(w, r)
		case r.Method == http.MethodGet && isFileReadPath(p):
			fileReads.ServeHTTP(w, r)
		case isConsolePath(p):
			// Explicit, though it resolves exactly as the default arm does.
			// consoleapi.go's header comment argued that /api/ needs no arm
			// because every other predicate is a /v1/ test or an exact match on
			// the gate path — and asked that "a future off-/v1 lane must
			// re-check this rather than assume the prefix rule covers
			// everything". This is that lane, and this arm is the re-check made
			// permanent: the console namespace's auth is now a stated fact at
			// the dispatcher rather than a property inherited from a fallthrough.
			mgmt.ServeHTTP(w, r)
		default:
			mgmt.ServeHTTP(w, r)
		}
	})
}

// dispatchManagementAuth preserves verified cookie context from the private
// resource proxy. Otherwise x-api-key wins, including invalid/repeated fields.
// On public /v1, an issued-prefix Bearer selects the key lane without fallback.
// IdP credentials are used only at sign-in, never on this resource lane.
func dispatchManagementAuth(pool *pgxpool.Pool, next *http.ServeMux) http.Handler {
	mgmt := requireAPIKey(pool, next)
	oauth := requireCLIOAuth(pool, next)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only the private proxy can bring verified cookie context back into
		// this dispatcher. Its credentials were stripped before rewriting; this
		// arm preserves the human actor and every resource's original role floor.
		if session, ok := cookieSessionFrom(r.Context()); ok {
			ctx := context.WithValue(r.Context(), ctxKeyIdentity, identityPrincipal{ID: session.PrincipalID, Role: session.WorkspaceRole.ResourceRole()})
			next.ServeHTTP(w, r.WithContext(ctx))
			return
		}
		requestedPublic, routedPublic := publicAPIPaths(r)
		if apiKeyOffered(r) || issuedAPIKeyBearer(r) && (requestedPublic || routedPublic) {
			mgmt.ServeHTTP(w, r)
			return
		}
		if requestedPublic && routedPublic && cliBearer(r) {
			oauth.ServeHTTP(w, r)
			return
		}
		if answerEnvironmentKey(w, r, pool, next) {
			return
		}
		// No credential this lane admits: requireAPIKey produces the same
		// missing-key 401 it always has. Deliberately not a new message — an
		// unauthenticated caller learns nothing about whether SSO is enabled.
		mgmt.ServeHTTP(w, r)
	})
}

// dualAuth selects a worker only when no x-api-key or issued-key Bearer was
// selected. Public resource routes never dispatch a JWT to the human lane.
// A single empty x-api-key stays absent; repeated fields select key refusal.
func dualAuth(env, mgmt http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := bearerToken(r); ok && !apiKeyOffered(r) && !issuedAPIKeyBearer(r) && !cliBearer(r) {
			env.ServeHTTP(w, r)
			return
		}
		mgmt.ServeHTTP(w, r)
	})
}

// apiKeyOffered reports whether the request carries a usable management key —
// the question every lane decision turns on, asked in one place so the two
// dispatchers cannot answer it differently.
//
// It reads EVERY x-api-key field, not Header.Get's first. HTTP lets a field
// repeat, Go's server preserves each value in order, and Get returns only value
// zero — so `x-api-key:` (empty) ahead of a real one would read as "no key
// offered" and move a machine caller onto a lane the machine-first rule exists
// to keep them off.
//
// A REPEATED field counts as offered whatever its values, so it lands on the key
// lane, where requireAPIKey refuses it outright. That pairing is the point: no
// real client sends a credential header twice, and answering "which value wins"
// in two places with two different rules is what produced the bug this helper
// fixes. One rule — a duplicate is an ambiguous credential, and an ambiguous
// credential is a 401.
//
// A single empty value counts as absent so a worker Bearer credential can
// still reach the session-events handler.
//
// The selected issued-key Bearer branch also refuses repeated Authorization.
// Other machine branches retain their existing bearerToken behavior.
func apiKeyOffered(r *http.Request) bool {
	values := r.Header.Values("x-api-key")
	if len(values) > 1 {
		return true
	}
	return len(values) == 1 && values[0] != ""
}

// isConsolePath reports whether p is under the off-wire /api/ console namespace.
//
// A prefix test, not an exact match on the two console patterns: the namespace
// is the unit that dispatches, so a route added to consoleapi.go later joins the
// same lane by existing rather than by someone remembering to widen this. The
// 405 and 404 fallbacks registered on those patterns are covered too, which is
// what keeps an unauthenticated caller from learning a path exists.
func isConsolePath(p string) bool {
	return p == "/api" || strings.HasPrefix(p, "/api/")
}

// isWorkPath reports whether p is under a work API route:
// /v1/environments/{id}/work or /v1/environments/{id}/work/... . dispatchAuth
// feeds it the escaped path (URL.EscapedPath, the representation ServeMux routes
// on) so the auth choice never depends on the router or on %2F decoding.
// /v1/environments/{id} and .../{id}/archive are management paths.
func isWorkPath(p string) bool {
	const prefix = "/v1/environments/"
	if !strings.HasPrefix(p, prefix) {
		return false
	}
	rest := p[len(prefix):] // "{id}/work..."
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return false // no segment after the environment id
	}
	rest = rest[slash+1:] // "work..."
	return rest == "work" || strings.HasPrefix(rest, "work/")
}

// splitSession parses /v1/sessions/{id}[/{sub...}]. ok is true when p is under
// /v1/sessions/ with a non-empty {id}; id is the first segment and sub is the
// remainder after it ("" for the bare /v1/sessions/{id}). The collection route
// /v1/sessions is ok=false. One splitter feeds both the auth-lane predicates
// (on the escaped path) and the middleware's ownership id (on the decoded path),
// so the routed handler and the environment it checks can never drift apart.
func splitSession(p string) (id, sub string, ok bool) {
	const prefix = "/v1/sessions/"
	if !strings.HasPrefix(p, prefix) {
		return "", "", false
	}
	rest := p[len(prefix):] // "{id}" or "{id}/sub..."
	if slash := strings.IndexByte(rest, '/'); slash >= 0 {
		id, sub = rest[:slash], rest[slash+1:]
	} else {
		id = rest
	}
	if id == "" {
		return "", "", false
	}
	return id, sub, true
}

// isSessionEventsPath reports whether p is a session events route:
// /v1/sessions/{id}/events or /v1/sessions/{id}/events/stream. dispatchAuth feeds
// it the escaped path (URL.EscapedPath, the representation ServeMux routes on) so
// the auth choice never depends on the router or on %2F decoding.
func isSessionEventsPath(p string) bool {
	_, sub, ok := splitSession(p)
	return ok && (sub == "events" || sub == "events/stream")
}

// isSkillReadPath reports whether p is a skill version read route: a skill's
// versions list, a version get, or the /content download. A GET on these is
// what the reference worker's SetupSkills performs with its environment key (a
// version get resolving whatever the pin says, then a download by the concrete
// id it answered with), so they join the dual-auth set; skills are
// workspace-global resources every environment's sandboxes consume, so a valid
// key from any environment may read them — there is no per-environment scoping
// to enforce. The reference serves an environment key these routes and refuses
// it the skill itself and the collection (2026-09-03 batch2 `envkey.skills.*`),
// so GET /v1/skills/{id} (isSkillResourcePath), the collection list
// /v1/skills and every mutation stay management-only, and the management lane
// answers an environment key on the two reads as recorded
// (environmentKeyRefusals). Like the other predicates this sees the escaped
// path, so a %2F can never smuggle a skills segment past the router's view.
func isSkillReadPath(p string) bool {
	segs, ok := skillSegments(p)
	if !ok {
		return false
	}
	switch len(segs) {
	case 2: // {id}/versions
		return segs[1] == "versions"
	case 3: // {id}/versions/{version}
		return segs[1] == "versions"
	case 4: // {id}/versions/{version}/content
		return segs[1] == "versions" && segs[3] == "content"
	}
	return false
}

// isSkillResourcePath reports whether p is exactly /v1/skills/{id}, the skill's
// own read.
func isSkillResourcePath(p string) bool {
	segs, ok := skillSegments(p)
	return ok && len(segs) == 1
}

// skillSegments splits the path under /v1/skills/ into its segments, ok only
// when there is at least one and none is empty.
func skillSegments(p string) ([]string, bool) {
	const prefix = "/v1/skills/"
	if !strings.HasPrefix(p, prefix) {
		return nil, false
	}
	segs := strings.Split(p[len(prefix):], "/")
	for _, s := range segs {
		if s == "" {
			return nil, false
		}
	}
	return segs, true
}

// isFileReadPath reports whether p is the file-content read route
// /v1/files/{id}/content — and nothing else. This is the single route a BYOC
// worker's SetupFiles hits with its environment key to pull a mounted file's
// bytes, so it alone joins the dual-auth set — deliberately narrower than the
// skills read set: the metadata GET /v1/files/{id}, the list, and every mutation
// stay management-only. Unlike skills (workspace-global), file content can be
// sensitive, so admission to the env lane is not sufficient — downloadFile
// additionally scopes an environment key to files a session in that environment
// mounts. Sees the escaped path, so a %2F can never smuggle a files segment past
// the router's view.
func isFileReadPath(p string) bool {
	const prefix = "/v1/files/"
	if !strings.HasPrefix(p, prefix) {
		return false
	}
	segs := strings.Split(p[len(prefix):], "/")
	return len(segs) == 2 && segs[0] != "" && segs[1] == "content"
}

// isBareSessionPath reports whether p is exactly /v1/sessions/{id} — a single
// non-empty id segment with no subpath. A GET on it is the session read the
// reference `ant beta:worker` performs with its environment key (SetupSkills →
// Beta.Sessions.Get), so it joins the events subtree in the env-key dual-auth
// set; the collection route /v1/sessions and the subpaths (.../events,
// .../archive) are not bare.
func isBareSessionPath(p string) bool {
	_, sub, ok := splitSession(p)
	return ok && sub == ""
}

// errMethodNotAllowed is the wire 405 for a known path reached with an
// unsupported method, in the reference's words: recorded on a dream, the work
// poll, an environment key's token path and a console API key (#540). Neither
// the method nor the path is named, as the reference names neither; both are
// the client's own request.
var errMethodNotAllowed = &apiError{http.StatusMethodNotAllowed, errTypeInvalidRequest, "Method Not Allowed"}

// errUnsupportedMethod is the /v1 resource fallbacks' answer to a method no
// route on the matched path serves (the work API's fallbacks answer
// errMethodNotAllowed directly): errMethodNotAllowed, but for an agent's DELETE.
// Neither platform deletes an agent, only archives one, and the reference
// answers that DELETE a 404 of its own (#592) — "not found", lower-case, and
// without the `x-should-retry` its unknown-path 404 carries — on each of the
// sixteen live agents a teardown sweep tried (2026-09-03 batch2 idx 209–224
// `sweep.del.agent.*`). No agent is looked up, so an archived, an absent or a
// malformed id answers the same; that the reference does too is inferred. Every other
// unsupported method keeps the 405, on the agent routes too, since none was
// recorded there.
func errUnsupportedMethod(r *http.Request) error {
	if r.Method == http.MethodDelete && r.Pattern == "/v1/agents/{id}" {
		return errNotFound("not found")
	}
	return errMethodNotAllowed
}

// errUnknownPath is the wire 404 for a path no route matches — see the "/"
// fallback for the two spellings and where each was recorded. The lower-case
// spelling is noRetry's, as every recorded one carries `x-should-retry: false`
// (2026-09-05-dreams batch1 `rec91.control.nonsense-path`, `.dreamz`,
// `.memory_storez`; 2026-09-02 free_batch1 `store.unarchive`); the capital one
// was recorded without it (`rec91.control.dreams.extra-segment`).
func errUnknownPath(r *http.Request) error {
	if p := r.URL.Path; strings.HasPrefix(p, "/v1/deployments/") || strings.HasPrefix(p, "/v1/dreams/") {
		return errNotFound("Not Found")
	}
	return noRetry(errNotFound("Not found"))
}

// roleGate is the adapters' min parameter for the handful of routes that cannot
// use an adapter — the streaming and header-writing handlers, which own their
// own response. Same check, same place (beside the path), so the completeness
// test slice 3 adds can read every route's requirement from one file.
func roleGate(min identity.Role, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := requireRole(r, min); err != nil {
			writeError(w, r, err)
			return
		}
		h(w, withWriteFloor(r, min))
	}
}

// handle adapts a typed handler to http.HandlerFunc: JSON out, error envelope
// on failure. The reference returns 200 for every successful call it answers
// with a body, including creates — work Stop among them (#804). The bodiless
// exception is the console dialect's key revoke, which uses handleNoContent.
//
// min is the route's authorization requirement, and it sits here — beside the
// path, at the single place every route is declared — for the reason
// requireEnvironmentKeyForSession already established: authorization is checked
// where the route is defined, not somewhere a reader has to go find. It applies
// to owned keys and humans; scoped machine lanes keep their own checks.
// RoleNone is a live denial: encoded literals can miss a machine dispatch
// predicate while matching its ServeMux registration. The completeness test
// requires real roles on resource routes and RoleNone on worker-only and Gate routes.
func (s *server) handle(min identity.Role, fn func(*http.Request) (any, error)) http.HandlerFunc {
	return s.resourceHandler(min, func(w http.ResponseWriter, r *http.Request) {
		v, err := fn(r)
		if err != nil {
			writeError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, v)
	})
}

// handleNoContent adapts a typed handler whose success carries no body: the
// same error envelope as handle, but a bodiless 204 instead of 200 + JSON.
func (s *server) handleNoContent(min identity.Role, fn func(*http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := requireRole(r, min); err != nil {
			writeError(w, r, err)
			return
		}
		if err := fn(withWriteFloor(r, min)); err != nil {
			writeError(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// withRequestID stamps every response (success and error) with a request-id
// header and threads the ID into the context for error envelopes, beside the
// mark a lane sets once a credential verifies (withVerifiedMark).
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rid := domain.NewID("req").String()
		w.Header().Set("request-id", rid)
		ctx := withVerifiedMark(context.WithValue(r.Context(), ctxKeyRequestID, rid))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// withTracing continues the caller's W3C trace context and opens one server
// span per request (AGENTS.md: every cross-process call propagates OTel
// context). With no tracer provider installed this is a no-op passthrough.
func withTracing(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		carrier := make(map[string]string, len(r.Header))
		for k, v := range r.Header {
			if len(v) > 0 {
				carrier[k] = v[0]
			}
		}
		ctx := telemetry.Extract(r.Context(), carrier)
		ctx, span := otel.GetTracerProvider().
			Tracer("github.com/OpenSDLC-Dev/managed-agent-platform/internal/api").
			Start(ctx, r.Method+" "+r.URL.Path, trace.WithSpanKind(trace.SpanKindServer))
		defer span.End()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
