package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// sessionAgentJSON is the resolved-agent snapshot embedded in a session
// (BetaManagedAgentsSessionAgent) — the domain wire shape, stored verbatim in
// sessions.resolved_agent. Rendering it is a passthrough except for tools[]
// — its own and each multiagent member's — whose toolset configuration
// renderSession resolves for the echo.
type sessionAgentJSON = domain.ResolvedAgent

type statsJSON struct {
	ActiveSeconds   float64 `json:"active_seconds"`
	DurationSeconds float64 `json:"duration_seconds"`
}

// sessionJSON is the BetaManagedAgentsSession wire shape.
type sessionJSON struct {
	ID                 string            `json:"id"`
	Type               string            `json:"type"` // "session"
	Agent              sessionAgentJSON  `json:"agent"`
	EnvironmentID      string            `json:"environment_id"`
	Status             string            `json:"status"`
	Title              string            `json:"title"`
	Metadata           map[string]string `json:"metadata"`
	Usage              sessionUsageJSON  `json:"usage"`
	Stats              statsJSON         `json:"stats"`
	OutcomeEvaluations []json.RawMessage `json:"outcome_evaluations"`
	Resources          []json.RawMessage `json:"resources"`
	VaultIDs           []string          `json:"vault_ids"`
	DeploymentID       *string           `json:"deployment_id"` // set only by a deployment fire; null otherwise
	Budget             *sessionBudget    `json:"budget"`
	CreatedAt          time.Time         `json:"created_at"`
	UpdatedAt          time.Time         `json:"updated_at"`
	ArchivedAt         *time.Time        `json:"archived_at"`
}

// normalizeSessionID maps the alternate wire spelling session_… onto the
// canonical sesn_… form we store.
func normalizeSessionID(id string) string {
	if rest, ok := strings.CutPrefix(id, "session_"); ok {
		return "sesn_" + rest
	}
	return id
}

// sessionRow carries one sessions row through scan → render.
type sessionRow struct {
	id                   string
	agentJSON            []byte
	environmentID        string
	status, title        string
	metaJSON, usageJSON  []byte
	activeSeconds        float64
	runningSince         *time.Time
	readAt               time.Time // the database's clock at the read
	resourcesJSON        []byte
	outcomesJSON         []byte
	vaultIDs             []string
	deploymentID         *string
	budgetMinor          *string
	billingCurrency      string
	createdAt, updatedAt time.Time
	archivedAt           *time.Time
}

// wireStatus is the status the wire reports for this row, which renderSession
// argues: an archived session reads terminated whatever the stored column holds.
func (r sessionRow) wireStatus() string {
	if r.archivedAt != nil {
		return string(domain.SessionTerminated)
	}
	return r.status
}

// sessionStatusExpr is renderSession's archive projection expressed in SQL, for
// the one place that cannot go through it: the list's statuses[] filter, which
// selects rows before any of them is rendered. The two have to agree —
// filtering the stored column while rendering the projection would hand back a
// session the wire calls terminated that statuses[]=terminated cannot find, and
// that statuses[]=idle returns instead.
const sessionStatusExpr = `CASE WHEN archived_at IS NOT NULL THEN 'terminated' ELSE status END`

const sessionColumns = `id, resolved_agent, environment_id, status, title,
	metadata, CASE WHEN running_since IS NOT NULL OR session_cost_has_orphan(id,'') THEN session_cost_usage(usage,id,'',running_since) ELSE usage END,
	active_seconds, running_since, statement_timestamp(), resources, outcome_evaluations, vault_ids, deployment_id, created_at, updated_at, archived_at, budget_minor, billing_currency`

func (r *sessionRow) scanFields() []any {
	return []any{&r.id, &r.agentJSON, &r.environmentID, &r.status, &r.title,
		&r.metaJSON, &r.usageJSON, &r.activeSeconds, &r.runningSince, &r.readAt, &r.resourcesJSON, &r.outcomesJSON, &r.vaultIDs,
		&r.deploymentID, &r.createdAt, &r.updatedAt, &r.archivedAt, &r.budgetMinor, &r.billingCurrency}
}

func scanSession(row pgx.Row) (sessionRow, error) {
	var r sessionRow
	err := row.Scan(r.scanFields()...)
	return r, err
}

// materializedAgentSnapshot resolves the toolset configuration inside a stored
// resolved-agent snapshot, for the one place that ships that snapshot without
// going through renderSession: the `agent` field of a `session.updated` event,
// which the reference types as the same resolved session-agent object the
// session response carries (checked against anthropic-sdk-go v1.70.1 —
// betasession.go BetaManagedAgentsSessionUpdatedEvent.Agent). Without it the
// same update answers twice in two shapes — a resolved agent in the HTTP
// response and a sparse one in the event stream.
//
// It rewrites only the `tools` key (and the members' tools inside a
// coordinator's `multiagent` roster) and leaves every other byte of the
// snapshot alone, and it never fails: a snapshot it cannot decode ships as
// stored, because an event recording that the agent changed must be appended
// either way. The store is untouched — the caller passes the bytes it already
// wrote.
func materializedAgentSnapshot(stored []byte) json.RawMessage {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(stored, &obj); err != nil || obj == nil {
		return json.RawMessage(stored)
	}
	if roster, ok := obj["multiagent"]; ok {
		obj["multiagent"] = materializeRoster(roster)
	}
	var tools []json.RawMessage
	if err := json.Unmarshal(obj["tools"], &tools); err != nil {
		return json.RawMessage(stored)
	}
	// renderSession forces an absent list to [] before materializing, and this
	// snapshot has to answer the same update in the same shape: a stored `null`
	// would otherwise reach the event as `null` while the HTTP response of that
	// very update carried `[]`, on a field the reference marks required.
	if tools == nil {
		tools = []json.RawMessage{}
	}
	resolved, err := json.Marshal(toolset.MaterializeTools(tools))
	if err != nil {
		return json.RawMessage(stored)
	}
	obj["tools"] = resolved
	out, err := json.Marshal(obj)
	if err != nil {
		return json.RawMessage(stored)
	}
	return out
}

func renderSession(r sessionRow) (sessionJSON, error) {
	var agent sessionAgentJSON
	if err := json.Unmarshal(r.agentJSON, &agent); err != nil {
		return sessionJSON{}, fmt.Errorf("decode stored resolved agent: %w", err)
	}
	if agent.Tools == nil {
		agent.Tools = []json.RawMessage{}
	}
	// The resolved-agent snapshot echoes resolved toolset configuration, the
	// same rule renderAgent applies to the agent resource itself.
	agent.Tools = toolset.MaterializeTools(agent.Tools)
	agent.Multiagent = materializeRoster(agent.Multiagent)
	if agent.MCPServers == nil {
		agent.MCPServers = []json.RawMessage{}
	}
	if agent.Skills == nil {
		agent.Skills = []json.RawMessage{}
	}
	metadata := map[string]string{}
	if err := json.Unmarshal(r.metaJSON, &metadata); err != nil {
		return sessionJSON{}, err
	}
	usage, err := readUsage(r.usageJSON)
	if err != nil {
		return sessionJSON{}, err
	}
	resources := []json.RawMessage{}
	if err := json.Unmarshal(r.resourcesJSON, &resources); err != nil {
		return sessionJSON{}, err
	}
	if resources == nil {
		resources = []json.RawMessage{}
	}
	// Stored in the wire shape (one entry per define_outcome, mutated in
	// place per evaluation cycle), so rendering is a raw echo of the column.
	outcomes := []json.RawMessage{}
	if len(r.outcomesJSON) > 0 {
		if err := json.Unmarshal(r.outcomesJSON, &outcomes); err != nil {
			return sessionJSON{}, err
		}
	}
	if outcomes == nil {
		outcomes = []json.RawMessage{}
	}
	if r.vaultIDs == nil {
		r.vaultIDs = []string{}
	}
	// The wire status is not always the stored one: the reference reports an
	// archived session `terminated` (recorded 2026-09-12). Archive projects
	// that status at render time, which reproduces everything
	// the recording could show — the status turns at the archive, no thread
	// row moves, and the session's event list gains nothing. Whether the
	// reference also announces the turn on a live stream without persisting it
	// is unknown: the probes read stored lists (#710).
	//
	// Projected here rather than in sessionColumns because this function builds
	// every session object on the wire, the create response included, and that
	// one is assembled in Go without reading its row back. The stored column is
	// untouched, so every reader that decides something — requireNotRunning,
	// the reaper, the dream arms — still sees what a settlement wrote, and a failed model request reaches them as
	// a stored, unarchived termination.
	status := r.wireStatus()
	// The running time counts the open interval up to this read, so a session
	// that runs reports time as it spends it (plan 68 decision 6) — but only
	// while the stored status says running: an interval whose close a binary
	// from before migration 0055 wrote stays open on the row until the
	// session's next status event drops it, and an idle session must not keep
	// counting it. The read's time is the database's, the one clock every replica
	// reads; the stamp is the appender's, so the two differ by their hosts'
	// skew. The create response, built before its row is read, counts no open
	// interval.
	active := r.activeSeconds
	if r.status == string(domain.SessionRunning) {
		active = events.ActiveSecondsAt(r.activeSeconds, r.runningSince, r.readAt)
	}
	budget := domain.BudgetLimit(r.budgetMinor, r.billingCurrency)
	return sessionJSON{
		ID: r.id, Type: "session", Agent: agent, EnvironmentID: r.environmentID,
		Status: status, Title: r.title, Metadata: metadata, Budget: budget,
		Usage: sessionUsageJSON{domain.NewSessionUsage(usage.Usage, active), usage.ListCost, usage.ServerToolUse},
		Stats: statsJSON{}, OutcomeEvaluations: outcomes,
		Resources: resources, VaultIDs: r.vaultIDs, DeploymentID: r.deploymentID,
		CreatedAt: r.createdAt.UTC(), UpdatedAt: r.updatedAt.UTC(), ArchivedAt: utcPtr(r.archivedAt),
	}, nil
}

// querier is the read surface shared by pgxpool.Pool and pgx.Tx, letting
// resolution run inside the caller's transaction.
type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// overrideSystemMaxRunes is the documented ceiling on an agent_with_overrides
// replacement system prompt — "Up to 100,000 characters" (checked against
// anthropic-sdk-go v1.70.1 — betasession.go
// BetaManagedAgentsAgentWithOverridesParams.System) — the agent params' own
// system bound (#665), and like it a bound on what a request supplies. Counted
// in runes: code points, the unit the 2026-09-02 recording showed for this
// override — docs/DIVERGENCES.md (#291).
const overrideSystemMaxRunes = maxAgentSystemRunes

// resolveAgent resolves the create-time agent union (plain id string,
// {type:"agent"}, or {type:"agent_with_overrides"}) into the immutable
// snapshot the session will carry. internal admits the dream runner's own
// hidden agent, which every other caller resolves as not found (§4.4); it is
// createSessionIn.internal, and no request can set it.
func (s *server) resolveAgent(ctx context.Context, db querier, raw json.RawMessage, internal bool) (sessionAgentJSON, error) {
	var snap sessionAgentJSON

	var agentID string
	var version int64 // 0 = latest
	overrides := map[string]json.RawMessage{}

	if err := json.Unmarshal(raw, &agentID); err != nil {
		var obj struct {
			Type       *string         `json:"type"`
			ID         string          `json:"id"`
			Version    *int64          `json:"version"`
			Model      json.RawMessage `json:"model"`
			System     json.RawMessage `json:"system"`
			Tools      json.RawMessage `json:"tools"`
			MCP        json.RawMessage `json:"mcp_servers"`
			Skills     json.RawMessage `json:"skills"`
			Multiagent json.RawMessage `json:"multiagent"`
		}
		if err := json.Unmarshal(raw, &obj); err != nil {
			return snap, errInvalid("agent must be an agent id string or an agent reference object")
		}
		// The discriminator is judged before the id, in the reference's words
		// (#540): a missing one as 2026-09-05 batch8
		// `probe.session.selector-enum` answered, an unknown one as 2026-09-03
		// batch2 `sess.create.mcp-initial-events` did — that body carried
		// agent_id, no id, so the type has to be read first to answer it. An
		// explicit null reads as missing. The reference parses this union
		// before it looks anything up; here it is still judged after the
		// environment lookup, since resolveAgent runs inside the create
		// transaction.
		if obj.Type == nil {
			return snap, errInvalid("Failed to parse request: agent.selector.type: Field required")
		}
		if typ := *obj.Type; typ != "agent" && typ != "agent_with_overrides" {
			return snap, errInvalid("Failed to parse request: agent.selector.type: %q is not a valid value", typ)
		}
		if obj.ID == "" {
			return snap, errInvalid("agent.id is required")
		}
		if *obj.Type == "agent_with_overrides" {
			// The override params carry no roster (absent at anthropic-sdk-go
			// v1.70.1 — betasession.go
			// BetaManagedAgentsAgentWithOverridesParams.Multiagent); the
			// coordinator's stored roster is the only one a session gets — an
			// explicit 400, not a silent drop (plan 35 decision 10, INFERRED in
			// docs/DIVERGENCES.md), worded as the reference's strict decoder
			// words a key it does not know (2026-09-02 batch2
			// `session.create.agent_with_overrides.multiagent`, #540). An
			// explicit null is the value every session response renders for a
			// single agent, so a read-modify-write echo passes.
			if present(obj.Multiagent) {
				return snap, errInvalid("Failed to parse request body: unknown field %q", "multiagent")
			}
			// The override params' field order (checked against
			// anthropic-sdk-go v1.70.1 — betasession.go
			// BetaManagedAgentsAgentWithOverridesParams), so a body with two
			// null overrides names the same one on every request.
			for _, o := range []struct {
				key string
				val json.RawMessage
			}{
				{"system", obj.System}, {"mcp_servers", obj.MCP}, {"model", obj.Model},
				{"skills", obj.Skills}, {"tools", obj.Tools},
			} {
				key, val := o.key, o.val
				if len(val) > 0 {
					// Only system documents null semantics ("set to null to
					// clear the agent's system prompt").
					if isNull(val) && key != "system" {
						return snap, errInvalid("agent override %s cannot be null", key)
					}
					overrides[key] = val
				}
			}
		}
		agentID = obj.ID
		if obj.Version != nil {
			// Explicit versions must be >= 1; only omission means "latest".
			if *obj.Version < 1 {
				return snap, errInvalid("agent.version must be a positive integer")
			}
			version = *obj.Version
		}
	}

	var (
		name       string
		specJSON   []byte
		archivedAt *time.Time
	)
	hidden := notInternal
	if internal {
		hidden = ""
	}
	if version == 0 {
		err := db.QueryRow(ctx,
			`SELECT name, version, spec, archived_at FROM agents WHERE agents.workspace_id = $2 AND id = $1`+hidden, agentID, workspace.ID(ctx)).
			Scan(&name, &version, &specJSON, &archivedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return snap, errNotFound("agent %s not found", agentID)
		}
		if err != nil {
			return snap, err
		}
	} else {
		err := db.QueryRow(ctx,
			`SELECT v.name, v.spec, a.archived_at
			 FROM agent_versions v JOIN agents a ON a.id = v.agent_id
			 WHERE v.agent_id = $1 AND v.version = $2 AND a.workspace_id = $3`+hidden, agentID, version, workspace.ID(ctx)).
			Scan(&name, &specJSON, &archivedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return snap, errNotFound("agent %s version %d not found", agentID, version)
		}
		if err != nil {
			return snap, err
		}
	}
	if archivedAt != nil {
		return snap, classified("agent_archived_error",
			&createRefusal{refusedAgentArchived, agentID, errInvalid("agent %s is archived", agentID)})
	}

	var spec agentSpec
	if err := json.Unmarshal(specJSON, &spec); err != nil {
		return snap, fmt.Errorf("decode stored agent spec: %w", err)
	}
	if raw, ok := overrides["model"]; ok {
		m, err := parseModel(raw)
		if err != nil {
			return snap, err
		}
		spec.Model = m
	}
	if raw, ok := overrides["system"]; ok {
		if isNull(raw) {
			spec.System = "" // null clears the agent's system prompt
		} else if err := json.Unmarshal(raw, &spec.System); err != nil {
			return snap, errInvalid("agent override system must be a string")
		} else if utf8.RuneCountInString(spec.System) > overrideSystemMaxRunes {
			// The SDK bounds the replacement prompt — "Up to 100,000
			// characters" (checked against anthropic-sdk-go v1.70.1 —
			// betasession.go BetaManagedAgentsAgentWithOverridesParams.System)
			// — so the check binds what the override supplies, never the
			// preserved value. The agent params' own bound (#665) binds
			// requests alike, so a stored system written over it before then
			// still resolves. Worded as the reference words it (2026-09-02
			// batch2 `session.create.overrides.system-100001-ascii`, #540).
			return snap, errInvalid("agent.agent_with_overrides.config.system: must be at most %d characters", overrideSystemMaxRunes)
		}
	}
	if raw, ok := overrides["tools"]; ok {
		// The path is opened as the override's recorded system refusal
		// opens it, above.
		items, err := parseTools(raw, "agent.agent_with_overrides.config.")
		if err != nil {
			return snap, err
		}
		spec.Tools = items
	}
	if raw, ok := overrides["mcp_servers"]; ok {
		items, err := parseMCPServers(raw, "agent.agent_with_overrides.config.", "agent.agent_with_overrides.config.", capOverrideRunes)
		if err != nil {
			return snap, err
		}
		spec.MCPServers = items
	}
	if raw, ok := overrides["skills"]; ok {
		items, err := parseSkills(raw)
		if err != nil {
			return snap, err
		}
		spec.Skills = items
	}
	spec.Normalize()
	// The resolved spec answers to the same whole-spec caps as a stored agent
	// (#66): an agent_with_overrides must not smuggle in a tools/mcp_servers
	// set that agent create would reject (#287). Runs on every resolve, not
	// just overrides — a pre-#66 stored spec that violates a cap fails here
	// too, at create rather than on every turn.
	if err := validateAgentSpec(spec); err != nil {
		return snap, err
	}

	if len(spec.Skills) > 0 {
		if err := validateSkillRefs(ctx, db, mustJSON(spec.Skills)); err != nil {
			return snap, err
		}
	}
	snap = sessionAgentJSON{
		Type: "agent", ID: domain.ID(agentID), Version: version, Name: name,
		AgentSpec: spec,
	}
	// A coordinator's roster is snapshotted as full member definitions, the
	// `self` member from this very resolution — overrides applied (roster.go).
	if present(spec.Multiagent) {
		roster, err := snapshotRoster(ctx, db, spec.Multiagent, snap)
		if err != nil {
			return snap, err
		}
		snap.Multiagent = roster
	}
	return snap, nil
}

// parseVaultIDs reads the optional top-level vault_ids array attached at session
// create. Each entry must be a well-formed vlt_ id; existence and archive state
// are checked inside the create transaction (validateAttachedVaults).
func parseVaultIDs(obj map[string]json.RawMessage) ([]string, error) {
	raw, ok := obj["vault_ids"]
	if !ok || isNull(raw) {
		return []string{}, nil
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil, errInvalid("vault_ids must be an array of vault ids")
	}
	for _, id := range ids {
		if !strings.HasPrefix(id, domain.PrefixVault+"_") {
			return nil, errInvalid("vault_ids entry %q is not a vault id", id)
		}
	}
	return ids, nil
}

// validateAttachedVaults confirms every attached vault exists and is unarchived,
// FOR SHARE so a concurrent archive/delete cannot race between the check and the
// insert. A missing or archived vault fails the create with a 400 (INFERRED —
// the docs say only that future sessions referencing such a vault fail).
func validateAttachedVaults(ctx context.Context, tx pgx.Tx, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT id, archived_at FROM vaults WHERE vaults.workspace_id = $2 AND id = ANY($1) FOR SHARE`, ids, workspace.ID(ctx))
	if err != nil {
		return err
	}
	defer rows.Close()
	archivedAt := map[string]*time.Time{}
	for rows.Next() {
		var id string
		var at *time.Time
		if err := rows.Scan(&id, &at); err != nil {
			return err
		}
		archivedAt[id] = at
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		at, ok := archivedAt[id]
		if !ok {
			return classified("vault_not_found_error", errInvalid("vault %s not found", id))
		}
		if at != nil {
			return classified("vault_archived_error", errInvalid("vault %s is archived", id))
		}
	}
	return nil
}

// initialEventsMax mirrors the reference's create-time bound: "processed in
// order. Supports `user.message` and `user.define_outcome` events. Maximum 50
// events"; more than one define_outcome, or more than 100 file-sourced
// document blocks across the list, is the documented 400.
const (
	initialEventsMax         = 50
	initialFileDocBlocksMax  = 100
	initialEventsAllowedNote = "initial_events supports user.message and user.define_outcome events only"
)

// parseInitialEvents structurally validates the create-time initial_events
// list (presence, size, the two-type allowlist, the define_outcome and
// file-document bounds); the per-type field validation runs later through
// NormalizeInitialEvents, the normalizer a posted batch gets in this
// platform's words.
// allowSystemMessage widens the type allowlist by one arm. A deployment's
// initial_events admits system.message where a session's does not — the
// reference's two schemas differ by exactly that arm — and a fired session has
// no client standing by to send one afterwards, which is why the deployment
// needs it and the session does not.
func parseInitialEvents(obj map[string]json.RawMessage, allowSystemMessage bool) ([]json.RawMessage, error) {
	raw, set := obj["initial_events"]
	if !set || isNull(raw) {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, errInvalid("initial_events must be an array of events")
	}
	if len(items) > initialEventsMax {
		return nil, errInvalid("initial_events supports at most %d events (got %d)", initialEventsMax, len(items))
	}
	defineOutcomes, fileDocs := 0, 0
	for i, item := range items {
		var head struct {
			Type    string          `json:"type"`
			Content json.RawMessage `json:"content"`
		}
		if err := json.Unmarshal(item, &head); err != nil {
			return nil, errInvalid("initial_events[%d] must be an event object", i)
		}
		var probe struct {
			Type    string `json:"type"`
			Content []struct {
				Type   string `json:"type"`
				Source struct {
					Type string `json:"type"`
				} `json:"source"`
			} `json:"content"`
		}
		// Best-effort: the count only matters for a well-formed block array;
		// a string or malformed content is NormalizeInitialEvents' to judge.
		_ = json.Unmarshal(item, &probe)
		probe.Type = head.Type
		switch probe.Type {
		case string(domain.EventUserMessage):
			for _, b := range probe.Content {
				if b.Type == "document" && b.Source.Type == "file" {
					fileDocs++
				}
			}
		case string(domain.EventUserDefineOutcome):
			defineOutcomes++
		case string(domain.EventSystemMessage):
			if !allowSystemMessage {
				return nil, errInitialEventType(i, probe.Type)
			}
		default:
			if allowSystemMessage {
				return nil, errInvalid("initial_events[%d]: %s", i, deploymentInitialEventsNote)
			}
			if probe.Type != "" {
				return nil, errInitialEventType(i, probe.Type)
			}
			return nil, errInvalid("initial_events[%d]: %s", i, initialEventsAllowedNote)
		}
	}
	if defineOutcomes > 1 {
		return nil, errInvalid("initial_events supports at most one user.define_outcome event")
	}
	if fileDocs > initialFileDocBlocksMax {
		return nil, errInvalid("initial_events supports at most %d file-sourced document blocks (got %d)", initialFileDocBlocksMax, fileDocs)
	}
	return items, nil
}

// errInitialEventType refuses a session's initial event of a type the list
// does not take, in the reference's words (2026-09-02 batch2
// `sessI.create.initial_events.interrupt-rejected`, #540). A missing type, and
// a deployment's list, are never recorded and keep ours.
func errInitialEventType(i int, typ string) error {
	return errInvalid("Failed to parse request: initial_events[%d].type: %q is not a valid value", i, typ)
}

func (s *server) createSession(r *http.Request) (any, error) {
	ctx := r.Context()
	obj, err := decodeObject(r)
	if err != nil {
		return nil, err
	}
	if err := rejectUnknownKeys(obj, "agent", "environment_id", "title", "metadata",
		"resources", "vault_ids", "initial_events", "budget"); err != nil {
		return nil, err
	}
	cap, err := parseBudget(obj["budget"])
	if err != nil {
		// Fractional amounts in the October 22 and 31 Console captures.
		return nil, uncachedError(err)
	}
	rawInitial, err := parseInitialEvents(obj, false)
	if err != nil {
		return nil, err
	}
	envID, err := requiredString(obj, "environment_id")
	if err != nil {
		return nil, err
	}
	agentRaw, ok := obj["agent"]
	if !ok || isNull(agentRaw) {
		// 2026-09-05 batch8 `item1.create.session-foreign-env.no-agent-field`
		// (#540); an explicit null is never recorded and answers alike.
		return nil, errInvalid("agent: value is required")
	}
	resourceInputs, err := parseSessionResourceInputs(obj)
	if err != nil {
		recordResourceMutation(ctx, resourceOutcomeFor(err), 1)
		return nil, err
	}
	var sealedTokens []sealedToken
	if resourceInputsHaveRepo(resourceInputs) {
		if err := refuseSelfHostedRepository(ctx, s.pool, envID); err != nil {
			recordResourceMutation(ctx, resourceOutcomeFor(err), 1)
			return nil, err
		}
		if s.cipher == nil {
			// Refused, never stored unencrypted (plan 25 decision 2).
			recordResourceMutation(ctx, resourceOutcomeError, 1)
			return nil, errRepoSecretsUnavailable
		}
		// Seal before the transaction opens — the cipher's network round trip
		// must not run under the session/environment row locks (sealRepoTokens).
		if sealedTokens, err = sealRepoTokens(ctx, s.cipher, resourceInputs); err != nil {
			recordResourceMutation(ctx, resourceOutcomeFor(err), 1)
			return nil, err
		}
	}
	vaultIDs, err := parseVaultIDs(obj)
	if err != nil {
		return nil, err
	}
	title, _, null, err := stringField(obj, "title")
	if err != nil {
		return nil, err
	}
	if null {
		title = ""
	}
	metadata, err := parseMetadata(obj)
	if err != nil {
		return nil, err
	}
	if err := validateMetadataCaps(metadata); err != nil {
		return nil, err
	}

	// One transaction around check → resolve → insert: FOR SHARE on the
	// environment row blocks a concurrent delete/archive from slipping in
	// between the check and the insert.
	tx, err := s.beginResourceWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	created, err := s.createSessionInTx(ctx, tx, createSessionIn{
		envID: envID, agentRaw: agentRaw, title: title, metadata: metadata,
		resourceInputs: resourceInputs, sealedTokens: sealedTokens,
		vaultIDs: vaultIDs, rawInitial: rawInitial, budgetMinor: cap, budgetCurrency: domain.SessionCurrency,
	})
	if err != nil {
		return nil, requestWording(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	created.recordCreated(ctx)
	return renderSession(created.row)
}

// createRefusal is a refusal createSessionInTx's three callers share but the
// reference words apart (#540). It carries this platform's words — what a
// dream's start, never recorded, keeps — classified where a deployment's run
// settles on it; requestWording gives a session create the reference's HTTP
// sentence, and runWording a deployment's run its run sentence, where each was
// recorded.
type createRefusal struct {
	what refused
	id   string
	err  error
}

func (e *createRefusal) Error() string { return e.err.Error() }
func (e *createRefusal) Unwrap() error { return e.err }

// refused is what a createRefusal refuses, by the id it carries.
type refused int

const (
	refusedEnvironmentGone refused = iota
	refusedAgentArchived
	refusedStoreGone
	refusedStoreArchived
	refusedFileGone
)

// errSessionEnvironmentNotFound is createSessionInTx's refusal of an
// environment it cannot find. It is unclassified, so a deployment's fire rolls
// back rather than settling a run (§5.2's last row); the reference's run
// sentence for a deleted environment is unreachable here while the deployments
// foreign key refuses that delete (docs/DIVERGENCES.md).
func errSessionEnvironmentNotFound(envID string) error {
	return &createRefusal{refusedEnvironmentGone, envID, errNotFound("environment %s not found", envID)}
}

// requestWording is POST /v1/sessions' answer to a createRefusal: the
// reference's recorded sentence (2026-09-05 batch8
// `item1.create.session-absent-env` and `.session-foreign-env`; 2026-09-02 batch2
// `session.create.archived-agent`, `session.create.unknown-store`,
// `session.create.archived-store`, `sessF2.create.deleted-file-mount`). The
// file sentence's list is always of one id, since files are checked one at a
// time. Any other error passes through.
func requestWording(err error) error {
	var r *createRefusal
	if !errors.As(err, &r) {
		return err
	}
	switch r.what {
	case refusedEnvironmentGone:
		return errEnvironmentNotFound(r.id)
	case refusedAgentArchived:
		return errInvalid("agent %s is archived and cannot be used to create a session", r.id)
	case refusedStoreGone:
		return errNotFound("Memory store `%s` not found.", r.id)
	case refusedStoreArchived:
		return errInvalid("Memory store %s is archived.", r.id)
	case refusedFileGone:
		return errNotFound("One or more files not found. Check that each `file_id` exists and is accessible: %s", r.id)
	}
	return err
}

// createSessionIn is what a session create needs once its caller's
// transaction is open. The HTTP-surface gates have already run: metadata is
// parseMetadata's map (never nil, caps checked), sealedTokens pairs
// positionally with resourceInputs' repositories (sealRepoTokens' output —
// sealing dials the cipher, which must not run under the row locks taken
// below), and rawInitial passed parseInitialEvents' structural caps; the
// per-type normalization runs inside, where the environment's kind is known.
// created_by is deliberately not a field: it is read from ctx (principalFrom),
// so a caller with no authenticated principal creates the session
// unattributed. deploymentID is set only by a deployment fire — the create
// surface has no deployment field on the wire and rejects the key.
type createSessionIn struct {
	// id is the session's, for a caller that must know it before the row
	// exists: the dream runner mints it so the memory clone's `created`
	// versions can be attributed to the session_actor of a session it has not
	// created yet (plan 41 §4.2 steps 4 and 6). Empty mints one below, as
	// every wire create does; a collision fails the INSERT like any other
	// unique violation, and the runner retries the start with a fresh id.
	id string
	// internal admits the runner's own hidden agent and environment, which
	// every other resolver answers 404 for (§4.4). Unreachable from the wire:
	// no request field reaches either of these two.
	internal       bool
	envID          string
	agentRaw       json.RawMessage
	title          string
	metadata       map[string]string
	resourceInputs []resourceInput
	sealedTokens   []sealedToken
	vaultIDs       []string
	rawInitial     []json.RawMessage
	deploymentID   *string
	budgetMinor    *string
	budgetCurrency string
	// The dream runner supplies these before it links dreams.session_id.
	// Public creates resolve their audit creator in the insert trigger.
	initiatorPrincipalID *string
	initiatorAPIKeyID    *string
}

// createdSession carries the response and post-commit metrics, plus any
// temporary rubric keys a deployment owes if it loses the last slot.
type createdSession struct {
	row             sessionRow
	resources       int
	initialEvents   int
	repositories    int
	rubricSnapshots []string
}

// recordCreated is the post-commit half every committer shares — the status
// metric for a session born running, and the resource-mutation metric with
// its log line. Called only after a successful Commit, because both observe
// committed state; createSession, runDeployment, the scheduler's fire and the
// dream start are the four callers, and one copy is what keeps a metric added
// here firing for all of them.
func (c createdSession) recordCreated(ctx context.Context) {
	if c.repositories > 0 {
		slog.InfoContext(ctx, "session repository credentials sealed", "session_id", c.row.id, "repos", c.repositories)
	}
	if c.initialEvents > 0 {
		events.RecordSessionStatus(ctx, domain.SessionRunning)
	}
	if c.resources > 0 {
		recordResourceMutation(ctx, resourceOutcomeOK, c.resources)
		slog.InfoContext(ctx, "session created with resources",
			"session_id", c.row.id, "resource_count", c.resources)
	}
}

// createSessionInTx creates a session — environment check, agent resolution,
// resource materialization, the session/thread/credential inserts, initial
// events — inside the caller's transaction, and never commits it (the InTx
// suffix is events.AppendInTx's; this package's …Tx helpers open their own).
// Extracted from createSession so a caller already mid-transaction (the
// deployment fire, plan 37) can create a session too; Begin, Commit and
// post-commit observability stay with the caller.
func (s *server) createSessionInTx(ctx context.Context, tx pgx.Tx, in createSessionIn) (createdSession, error) {
	var envArchivedAt *time.Time
	var envKind string
	var envConfig []byte
	hidden := notInternal
	if in.internal {
		hidden = ""
	}
	err := tx.QueryRow(ctx,
		`SELECT archived_at, kind, config FROM environments WHERE environments.workspace_id = $2 AND id = $1`+hidden+` FOR SHARE`, in.envID, workspace.ID(ctx)).
		Scan(&envArchivedAt, &envKind, &envConfig)
	if errors.Is(err, pgx.ErrNoRows) {
		return createdSession{}, errSessionEnvironmentNotFound(in.envID)
	}
	if err != nil {
		return createdSession{}, err
	}
	if envArchivedAt != nil {
		return createdSession{}, classified("environment_archived_error",
			errInvalid("environment %s is archived", in.envID))
	}
	// createSession has refused this already; a deployment's fire reaches it
	// for a row stored before the deployment routes refused it too.
	if domain.EnvironmentKind(envKind) == domain.EnvSelfHosted && resourceInputsHaveRepo(in.resourceInputs) {
		err := errSelfHostedRepository(in.envID)
		recordResourceMutation(ctx, resourceOutcomeFor(err), 1)
		return createdSession{}, err
	}
	// vault_ids and metadata are both NOT NULL, and every wire path parses a
	// value for each; a caller that has neither (the dream runner) passes nil.
	if in.vaultIDs == nil {
		in.vaultIDs = []string{}
	}
	if in.metadata == nil {
		in.metadata = map[string]string{}
	}
	if err := validateAttachedVaults(ctx, tx, in.vaultIDs); err != nil {
		return createdSession{}, err
	}

	agent, err := s.resolveAgent(ctx, tx, in.agentRaw, in.internal)
	if err != nil {
		return createdSession{}, err
	}
	if in.budgetMinor != nil {
		if in.budgetCurrency != domain.SessionCurrency {
			return createdSession{}, classified("unknown_error", errInvalid("Set or clear the deployment budget in CNY before starting a new session"))
		}
		if err := checkBudgetPrices(ctx, tx, agent); err != nil {
			return createdSession{}, err
		}
	}
	if err := admitMCPServers(envConfig, agent.MCPServers); err != nil {
		return createdSession{}, err
	}
	agentJSON, err := json.Marshal(agent)
	if err != nil {
		return createdSession{}, err
	}

	// Initial events are validated through the same per-type normalizers a
	// posted batch gets, before the row exists (fail fast); the DB-backed
	// outcome checks run after the insert, against the fresh row. They are
	// normalized ahead of the resources for the rubric file a define_outcome
	// names, which lockFileRows takes with the mounts' sources below, and a
	// refusal still answers after the resources', where it always has. The
	// define_outcomes are parsed once, here, for that lock and for the outcome
	// checks and the rubric snapshot after the insert; one that does not parse
	// is refused with those checks, ahead of them, where it always was.
	var initialEvents []events.NewEvent
	var defs []events.DefineOutcome
	var initialErr, defsErr error
	if len(in.rawInitial) > 0 {
		initialEvents, initialErr = events.NormalizeInitialEvents(envKind, events.ManagementCredential, in.rawInitial)
		defs, defsErr = events.DefineOutcomes(initialEvents)
	}
	if err := lockFileRows(ctx, tx, append(mountSourceIDs(in.resourceInputs), rubricFileIDs(defs)...)); err != nil {
		return createdSession{}, err
	}

	// The id comes ahead of the resources: each file the session mounts is
	// minted as a copy scoped to it (mountFileCopy).
	id := in.id
	if id == "" {
		id = domain.NewID(domain.PrefixSession).String()
	}
	now := time.Now().UTC()
	resources, repoIDs, err := materializeResourceInputs(ctx, tx, id, in.resourceInputs, now)
	if err != nil {
		recordResourceMutation(ctx, resourceOutcomeFor(err), 1)
		return createdSession{}, err
	}
	resourcesJSON := mustJSON(resources)
	if initialErr != nil {
		return createdSession{}, errInvalid("initial_events: %s", initialErr)
	}

	var createdBy *string
	if p := principalFrom(ctx); p != "" {
		createdBy = &p
	}
	// A non-empty initial_events list starts the agent loop in the same call:
	// the session is created directly in the running status.
	status := string(domain.SessionIdle)
	if len(initialEvents) > 0 {
		status = string(domain.SessionRunning)
	}
	row := sessionRow{
		id: id, agentJSON: agentJSON, environmentID: in.envID,
		status: status, title: in.title,
		metaJSON: mustJSON(in.metadata), usageJSON: []byte(`{}`), resourcesJSON: resourcesJSON,
		outcomesJSON: []byte(`[]`),
		vaultIDs:     in.vaultIDs,
		deploymentID: in.deploymentID, budgetMinor: in.budgetMinor, billingCurrency: domain.SessionCurrency,
	}
	err = tx.QueryRow(ctx,
		`INSERT INTO sessions (workspace_id, id, agent_id, agent_version, resolved_agent, environment_id,
		   status, title, metadata, resources, vault_ids, created_by, deployment_id,
		   initiator_principal_id, initiator_api_key_id,budget_minor)
		 VALUES ($15, $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14,$16)
		 RETURNING created_at, updated_at`,
		id, agent.ID, agent.Version, agentJSON, in.envID, row.status, in.title, in.metadata, resourcesJSON, in.vaultIDs, createdBy, in.deploymentID, in.initiatorPrincipalID, in.initiatorAPIKeyID, workspace.ID(ctx), in.budgetMinor).
		Scan(&row.createdAt, &row.updatedAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23503" { // foreign_key_violation backstop
		if strings.Contains(pgErr.ConstraintName, "environment") {
			return createdSession{}, errSessionEnvironmentNotFound(in.envID)
		}
		return createdSession{}, errNotFound("agent %s version %d not found", agent.ID, agent.Version)
	}
	if err != nil {
		return createdSession{}, err
	}

	// The primary thread is born with the session (plan 35 decision 1): its
	// id derived from the session's, no agent of its own (read through
	// resolved_agent), status and timestamps the session's.
	if _, err := tx.Exec(ctx,
		`INSERT INTO session_threads (id, session_id, agent_name, status, created_at, updated_at, workspace_id)
		 VALUES ($1, $2, $3, $4, $5, $5, $6)`,
		domain.PrimaryThreadID(domain.ID(id)).String(), id, agent.Name, row.status, row.createdAt, workspace.ID(ctx)); err != nil {
		return createdSession{}, err
	}
	// After the session INSERT (the rows FK it), inside the same transaction:
	// a repo-bearing create either stores every pre-sealed token or creates
	// nothing.
	if len(repoIDs) > 0 {
		if err := insertSessionResourceCredentials(ctx, tx, id, repoIDs, in.sealedTokens); err != nil {
			recordResourceMutation(ctx, resourceOutcomeFor(err), 1)
			return createdSession{}, err
		}
	}

	warnings, err := credentialWarnings(ctx, tx, envConfig, agent.MCPServers, in.vaultIDs)
	if err != nil {
		return createdSession{}, err
	}
	batch := warnings
	var opts events.AppendOptions
	if len(initialEvents) > 0 {
		if err := validateEventFileSources(ctx, tx, initialEvents); err != nil {
			return createdSession{}, err
		}
		err := defsErr
		if err == nil {
			err = events.ValidateDefineOutcomes(ctx, tx, domain.ID(id), defs, false)
		}
		if err != nil {
			// The client's mistake is the 400; a fault reading the log is not.
			var refusal *events.Refusal
			if errors.As(err, &refusal) {
				return createdSession{}, errInvalid("initial_events: %s", err)
			}
			return createdSession{}, err
		}
		// The running pair brackets creation warnings, followed by initial
		// input (2026-09-03 batch2, session.events.list.cred-host-conflict).
		pair, _, err := events.TransitionThread(ctx, tx, domain.ID(id), events.ThreadTransition{
			Status: domain.SessionRunning, Reemit: true})
		if err != nil {
			return createdSession{}, err
		}
		batch = slices.Concat(pair[:1], warnings, pair[1:], initialEvents)
		opts.Then = func(ctx context.Context, tx pgx.Tx) error {
			_, err := s.queue.Enqueue(ctx, tx, domain.ID(in.envID), domain.ID(id), queue.ModelTurn)
			return err
		}
		if len(defs) > 0 {
			opts.MutateOutcomes = func(evals []domain.OutcomeEvaluation) ([]domain.OutcomeEvaluation, error) {
				for _, d := range defs {
					evals = append(evals, events.NewOutcomeEntry(d))
				}
				return evals, nil
			}
		}
	}
	if len(batch) > 0 {
		// The number of credential warnings is unbounded. Keep each INSERT
		// below PostgreSQL's bind limit, in this transaction. The last append
		// owns the thread event, all initial input (at most 50) and callbacks.
		const chunk = 1024
		for len(batch) > chunk+len(initialEvents) {
			if _, err := s.log.AppendInTx(ctx, tx, domain.ID(id), batch[:chunk], events.AppendOptions{}); err != nil {
				return createdSession{}, err
			}
			batch = batch[chunk:]
		}
		if _, err := s.log.AppendInTx(ctx, tx, domain.ID(id), batch, opts); err != nil {
			return createdSession{}, err
		}
		row.outcomesJSON = nil // re-read below: MutateOutcomes moved it
		if err := tx.QueryRow(ctx,
			`SELECT outcome_evaluations, updated_at FROM sessions WHERE sessions.workspace_id = $2 AND id = $1`, id, workspace.ID(ctx)).
			Scan(&row.outcomesJSON, &row.updatedAt); err != nil {
			return createdSession{}, err
		}
	}

	// All source files are still locked. Finish the SQL work first so a
	// failed append cannot leave a snapshot behind.
	created := createdSession{row: row, resources: len(resources), initialEvents: len(initialEvents), repositories: len(repoIDs)}
	// Each deployment fire minted these outcome IDs in this transaction.
	// Even a failed Put can leave bytes if the store lost its response.
	if in.deploymentID != nil && s.blobs != nil {
		for _, d := range defs {
			if d.RubricType == "file" {
				created.rubricSnapshots = append(created.rubricSnapshots, events.RubricSnapshotKey(d.OutcomeID))
			}
		}
	}
	if err := s.snapshotRubrics(ctx, tx, defs); err != nil {
		return createdSession{rubricSnapshots: created.rubricSnapshots}, err
	}
	return created, nil
}

// rubricFileIDs is the files defs name as rubrics. A define_outcome that does
// not parse leaves defs empty, so it names none here and is refused where it
// always was.
func rubricFileIDs(defs []events.DefineOutcome) []string {
	var ids []string
	for _, d := range defs {
		if d.RubricType == "file" {
			ids = append(ids, d.RubricFileID)
		}
	}
	return ids
}

func mustJSON(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err) // map[string]string cannot fail to marshal
	}
	return raw
}

// jsonEqual compares two JSON documents by value: stored jsonb comes back
// with Postgres's own spacing, key order, and number formatting, so neither a
// byte comparison nor a literal one can tell a no-op update from a change.
// Numbers are compared as exact rationals — `1e2` equals `100` (Postgres
// rewrites one as the other), while two integers past 2^53 stay distinct
// (float64 would collapse them).
func jsonEqual(a, b []byte) bool {
	x, err := decodeJSONValue(a)
	if err != nil {
		return false
	}
	y, err := decodeJSONValue(b)
	if err != nil {
		return false
	}
	return sameJSON(x, y)
}

func decodeJSONValue(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return v, nil
}

func sameJSON(a, b any) bool {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			w, ok := y[k]
			if !ok || !sameJSON(v, w) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !sameJSON(x[i], y[i]) {
				return false
			}
		}
		return true
	case json.Number:
		y, ok := b.(json.Number)
		return ok && numberEqual(x, y)
	default:
		return a == b // string, bool, null
	}
}

func numberEqual(a, b json.Number) bool {
	if a == b {
		return true
	}
	x, xok := new(big.Rat).SetString(a.String())
	y, yok := new(big.Rat).SetString(b.String())
	return xok && yok && x.Cmp(y) == 0
}

// The Console refused a malformed session ID on GET, event send and
// stream (2026-10-31-rescheduling-lifecycle, chrome-network rows 14–20).
// Environment credentials pass the ownership check before these handlers.
func checkSessionPathID(id string) error {
	if !domain.WellFormedID(id, domain.PrefixSession) {
		return uncachedError(errInvalid("The request was invalid"))
	}
	return nil
}

// A missing session keeps the GET wording from 2026-09-05 batch3,
// `rec84.session.get.after-delete` (#540).
func (s *server) getSession(r *http.Request) (any, error) {
	ctx := r.Context()
	id := normalizeSessionID(r.PathValue("id"))
	if err := checkSessionPathID(id); err != nil {
		return nil, err
	}
	row, err := scanSession(s.pool.QueryRow(ctx,
		`SELECT `+sessionColumns+` FROM sessions WHERE sessions.workspace_id = $2 AND id = $1`, id, workspace.ID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, uncachedError(errNotFound("Session not found: %s", id))
	}
	if err != nil {
		return nil, err
	}
	return renderSession(row)
}

func (s *server) updateSession(r *http.Request) (any, error) {
	ctx := r.Context()
	id := normalizeSessionID(r.PathValue("id"))
	obj, err := decodeObject(r)
	if err != nil {
		return nil, err
	}
	if err := rejectUnknownKeys(obj, "title", "metadata", "agent", "vault_ids", "budget"); err != nil {
		return nil, uncachedError(err)
	}
	if _, ok := obj["vault_ids"]; ok {
		// The field is wholly unsupported on update ("Not yet supported;
		// requests setting this field are rejected"), so any presence — an
		// array or an explicit null — is a 400, not just a non-null value.
		return nil, errInvalid("vault_ids updates are not yet supported")
	}
	if err := checkID(id, "session"); err != nil {
		return nil, err
	}

	tx, err := s.beginResourceWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	row, err := scanSession(tx.QueryRow(ctx,
		`SELECT `+sessionColumns+` FROM sessions WHERE sessions.workspace_id = $2 AND id = $1 FOR UPDATE`, id, workspace.ID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("session %s not found", id)
	}
	if err != nil {
		return nil, err
	}
	// The dream hold answers first, whatever the status: the running sentence
	// below advises an interrupt, which a session a dream owns refuses as well.
	if err := requireNotDreamOwned(ctx, tx, id); err != nil {
		return nil, err
	}
	// What an update may do follows the session's status, by the rule the
	// reference was recorded applying rather than the "must be idle" its guide
	// states (#312). The row lock taken above holds the status still until
	// commit.
	//
	// A terminated session takes no update, in the words it was recorded
	// answering with although it was not archived
	// (2026-10-18-session-update-terminal). An archived session renders
	// terminated, so it answers the same; no recording updates one. No settlement
	// stores terminated on a session row today; #577's failed model request is
	// the one that will.
	if row.wireStatus() == string(domain.SessionTerminated) {
		return nil, uncachedError(errInvalid("Cannot modify archived session"))
	}
	// A running session refuses any non-null agent, one that would change nothing
	// too, and still takes title and metadata
	// (2026-10-18-session-update-running). Rescheduling takes all four
	// (2026-10-31-mcp-listing), so it has no arm here.
	if present(obj["agent"]) && row.status == string(domain.SessionRunning) {
		return nil, uncachedError(errInvalid("Cannot update agent while session is running. Send a `user.interrupt` event first."))
	}
	metadata := map[string]string{}
	if err := json.Unmarshal(row.metaJSON, &metadata); err != nil {
		return nil, err
	}

	prevTitle, prevMetaJSON, prevAgentJSON := row.title, row.metaJSON, row.agentJSON

	if title, set, null, err := stringField(obj, "title"); err != nil {
		return nil, err
	} else if set {
		if null {
			title = ""
		}
		row.title = title
	}
	if raw, ok := obj["metadata"]; ok {
		metadata, err = patchMetadata(metadata, raw, false)
		if err != nil {
			return nil, err
		}
		if err := validateMetadataCaps(metadata); err != nil {
			return nil, err
		}
		row.metaJSON = mustJSON(metadata)
	}
	if raw, ok := obj["agent"]; ok && !isNull(raw) {
		var patch map[string]json.RawMessage
		if err := json.Unmarshal(raw, &patch); err != nil {
			return nil, errInvalid("agent must be an object")
		}
		var agent sessionAgentJSON
		if err := json.Unmarshal(row.agentJSON, &agent); err != nil {
			return nil, err
		}
		toolsSent := false
		for key, val := range patch {
			switch key {
			case "tools":
				// The path the reference was recorded naming a custom tool's
				// name under on this route (2026-10-24 tool-name-page-tokens
				// idx 13; #987).
				items, err := parseTools(val, "session.agent.config.")
				if err != nil {
					return nil, err
				}
				agent.Tools = items
				toolsSent = true
			case "mcp_servers":
				// The path and words this route was recorded refusing a
				// custom tool name's length in (idx 13 above); for the
				// server name an inference (#987).
				items, err := parseMCPServers(val, "session.agent.config.", "session.agent.config.", capOverrideRunes)
				if err != nil {
					return nil, err
				}
				agent.MCPServers = items
			default:
				return nil, errInvalid("only agent.tools and agent.mcp_servers can be updated on a session")
			}
		}
		// Validate the merged result, as agent update does: a patch that grows
		// past a cap, or sends a toolset naming no server, rejects (#287). One
		// that leaves a server no toolset names (#1018), or that sends
		// mcp_servers alone and leaves a stored toolset naming no server
		// (#1028), lands.
		if err := validatePatchedSessionAgent(agent.AgentSpec, toolsSent); err != nil {
			return nil, err
		}
		// A patch that names servers meets the check session create runs, in the
		// order create runs it (#1017). It judges the whole list, because a patch
		// replaces the whole list. Check the same policy the dial will use.
		if _, named := patch["mcp_servers"]; named {
			var envConfig []byte
			if err := tx.QueryRow(ctx, `SELECT session_environment_config(e.config, s.networking)
                FROM sessions s JOIN environments e ON (e.workspace_id, e.id) = (s.workspace_id, s.environment_id)
                WHERE s.workspace_id = $2 AND s.id = $1`,
				row.id, workspace.ID(ctx)).Scan(&envConfig); err != nil {
				return nil, err
			}
			if err := checkMCPServers(envConfig, agent.MCPServers, true); err != nil {
				return nil, err
			}
		}
		// A coordinator's `self` copy is its resolved spec for this session,
		// so the patch reaches that member of the snapshot too (roster.go).
		if agent.Multiagent, err = patchSelfMember(agent.Multiagent, agent); err != nil {
			return nil, err
		}
		row.agentJSON, err = json.Marshal(agent)
		if err != nil {
			return nil, err
		}
		// mcp_servers is one of only two mid-session-mutable agent fields, and
		// a patch is a full replacement — so a server may have been removed or
		// repointed. A catalog row describes the tools one endpoint reported,
		// so every row this agent no longer declares at that url is dropped in
		// the same transaction as the patch: a listing that outlived its
		// endpoint would reach the model as tools that are not there. The
		// executor's discovery pass rebuilds what is still declared on the next
		// turn. A patch that clears mcp_servers leaves empty arrays, which match
		// nothing and so delete the session's rows outright — the
		// removed-everything case, and the reason this is a NOT EXISTS rather
		// than an IN list. The primary's rows alone: a child thread's rows
		// belong to its own agent snapshot, which this patch never touches.
		names, urls := []string{}, []string{}
		for _, item := range agent.MCPServers {
			var probe struct {
				Name string `json:"name"`
				URL  string `json:"url"`
			}
			if json.Unmarshal(item, &probe) != nil {
				continue
			}
			names, urls = append(names, probe.Name), append(urls, probe.URL)
		}
		if _, err := tx.Exec(ctx,
			`DELETE FROM mcp_catalogs
			  WHERE session_id = $1 AND thread_id IS NULL
			    AND NOT EXISTS (
			        SELECT 1 FROM unnest($2::text[], $3::text[]) AS s(name, url)
			         WHERE s.name = mcp_catalogs.server_name AND s.url = mcp_catalogs.url)`,
			id, names, urls); err != nil {
			return nil, err
		}
	}

	if err := tx.QueryRow(ctx,
		`UPDATE sessions SET resolved_agent = $2, title = $3, metadata = $4, updated_at = now()
		 WHERE sessions.workspace_id = $5 AND id = $1 RETURNING updated_at`,
		id, row.agentJSON, row.title, row.metaJSON, workspace.ID(ctx)).Scan(&row.updatedAt); err != nil {
		return nil, err
	}

	// session.updated is emitted only when the update changed at least one
	// field, and carries only the changed fields (metadata additionally only
	// when the new value is non-empty) — the SDK-documented shape. Appended
	// in the same transaction as the update itself. Change detection is
	// semantic, not byte-wise: the previous values come back jsonb-normalized
	// (Postgres's spacing and key order), which never byte-matches a fresh Go
	// marshal even for identical content.
	budgetChanged := false
	if raw, ok := obj["budget"]; ok {
		budgetChanged, err = changeBudget(ctx, tx, &row, raw)
		if err != nil {
			return nil, err
		}
	}
	metaChanged := !jsonEqual(row.metaJSON, prevMetaJSON)
	agentChanged := !jsonEqual(row.agentJSON, prevAgentJSON)
	payload := map[string]any{}
	if row.title != prevTitle {
		payload["title"] = row.title
	}
	if metaChanged && len(metadata) > 0 {
		payload["metadata"] = metadata
	}
	if agentChanged {
		payload["agent"] = materializedAgentSnapshot(row.agentJSON)
	}
	if budgetChanged {
		payload["budget"] = domain.BudgetLimit(row.budgetMinor, row.billingCurrency)
	}
	changed := row.title != prevTitle || metaChanged || agentChanged || budgetChanged
	if changed {
		if _, err := s.log.AppendInTx(ctx, tx, domain.ID(id), []events.NewEvent{
			{Type: domain.EventSessionUpdated, Payload: mustJSON(payload)},
		}, events.AppendOptions{}); err != nil {
			return nil, err
		}
	}

	if budgetChanged {
		if err := s.resumeBudget(ctx, tx, row); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return renderSession(row)
}

var validSessionStatuses = map[string]bool{
	string(domain.SessionIdle): true, string(domain.SessionRunning): true,
	string(domain.SessionRescheduling): true, string(domain.SessionTerminated): true,
}

func (s *server) listSessions(r *http.Request) (any, error) {
	return s.readSessions(r, false)
}

func (s *server) readSessions(r *http.Request, directory bool) (any, error) {
	ctx := r.Context()
	q, err := queryValues(r)
	if err != nil {
		return nil, err
	}
	page, err := parsePage(workspace.ID(r.Context()), q)
	if err != nil {
		return nil, pageParseError(err)
	}
	includeArchived, err := parseBoolParam(q, "include_archived")
	if err != nil {
		return nil, err
	}
	order := q.Get("order")
	switch order {
	case "":
		order = "desc"
	case "asc", "desc":
	default:
		return nil, errInvalid(`order must be "asc" or "desc"`)
	}
	statuses := append(q["statuses[]"], q["statuses"]...)
	for _, st := range statuses {
		if !validSessionStatuses[st] {
			return nil, errInvalid("invalid session status %q", st)
		}
	}

	query := `SELECT ` + sessionColumns + ` FROM sessions WHERE workspace_id = $1`
	args := []any{workspace.ID(ctx)}
	if directory {
		query = `SELECT ` + sessionColumns + `, creator_key,creator_kind,creator_name FROM (` + sessionCreatorSQL + `) dir WHERE workspace_id=$1`
		for _, key := range []string{"creator", "id"} {
			if ids, ok := q[key]; ok && (len(ids) != 1 || ids[0] == "" || len(ids[0]) > 256 || !utf8.ValidString(ids[0]) || strings.ContainsRune(ids[0], 0)) {
				return nil, errInvalid("%s must be a single ID", key)
			}
		}
		if ids, ok := q["creator"]; ok {
			key, kind := sessionCreatorKey(ids[0])
			args = append(args, key, kind)
			query += ` AND creator_key=$2 AND creator_kind=$3`
		}
		if ids, ok := q["id"]; ok {
			args = append(args, normalizeSessionID(ids[0]))
			query += fmt.Sprintf(` AND id=$%d`, len(args))
		}
	}
	if !includeArchived {
		query += ` AND archived_at IS NULL`
		if len(statuses) == 0 {
			// The reference's default listing hides a `terminated` session as
			// well as an archived one — a 2026-09-03 sweep listed 28 sessions
			// and deleted all 28, and a re-list with include_archived=true
			// returned a 29th that was `terminated` and never archived (#574).
			// Reconciling by listing is what that blind spot cost us.
			//
			// An explicit statuses[] replaces this restriction rather than
			// being narrowed by it, so naming `terminated` returns them. That
			// is ours: the sweep probed a default list and an include_archived
			// one, never a status-filtered list. The alternative — a scope no
			// filter reaches past, the way include_archived=false is scoped —
			// would leave a value both the SDK types and the spec it bundles
			// admit for statuses[] (checked against anthropic-sdk-go v1.70.1 —
			// betasession.go BetaSessionListParams.Statuses; checked against
			// anthropic-sdk-go v1.70.1 — spec
			// components.schemas.BetaManagedAgentsSessionStatus.enum) matching
			// nothing without a flag neither description mentions, and would
			// collapse "terminated by failure" and "archived" into one answer
			// only include_archived=true can ask (INFERRED, #78).
			//
			// Written against the projection rather than the column so the one
			// rule lives in one place; the clause above already makes the two
			// identical here.
			query += ` AND ` + sessionStatusExpr + ` <> 'terminated'`
		}
	}
	if deplID := q.Get("deployment_id"); deplID != "" {
		// "Filter sessions created by this deployment ID": an equality on the
		// column only a fire writes, served by the partial
		// sessions_deployment_idx (the predicate is implied by the equality).
		// Shape first, the memory_store_id rule beside it: a valid-but-absent
		// id filters to the published 200-with-empty page.
		if !domain.ID(deplID).HasPrefix(domain.PrefixDeployment) || !domain.ID(deplID).Valid() {
			return nil, errInvalid("deployment_id must be a valid deployment id")
		}
		args = append(args, deplID)
		query += fmt.Sprintf(` AND deployment_id = $%d`, len(args))
	}
	if storeID := q.Get("memory_store_id"); storeID != "" {
		// "Filter sessions whose resources contain a memory_store with this
		// memory store ID" (checked against anthropic-sdk-go v1.66.0 —
		// betasession.go BetaSessionListParams.MemoryStoreID): a containment
		// match on the resources array, the fileMountedInEnvironment precedent
		// (files.go); no index until a list needs one (plan 36 decision 7).
		// Shape first, as for agent_id (#135).
		if !domain.ID(storeID).HasPrefix(domain.PrefixMemoryStore) || !domain.ID(storeID).Valid() {
			return nil, errInvalid("memory_store_id must be a valid memory store id")
		}
		args = append(args, storeID)
		query += fmt.Sprintf(` AND resources @> jsonb_build_array(jsonb_build_object('type', 'memory_store', 'memory_store_id', $%d::text))`, len(args))
	}
	if agentID := q.Get("agent_id"); agentID != "" {
		// A malformed agent_id can never name a stored agent; reject it on shape
		// (a valid but absent one still filters to an empty page) so an unstorable
		// byte does not reach the bind parameter as a 500. See #135. The shape is
		// the one an agent path id is read by (domain.WellFormedID, #841), so the
		// reference's ids and the runner's fixed agent filter as the agent routes
		// read them.
		if !domain.WellFormedID(agentID, domain.PrefixAgent) {
			return nil, errInvalid("agent_id must be a valid agent id")
		}
		args = append(args, agentID)
		query += fmt.Sprintf(` AND agent_id = $%d`, len(args))
	}
	if v := q.Get("agent_version"); v != "" {
		version, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, errInvalid("agent_version must be an integer")
		}
		// Per the reference: "Only applies when agent_id is also set" —
		// without agent_id the parameter is ignored, not rejected.
		if q.Get("agent_id") != "" {
			args = append(args, version)
			query += fmt.Sprintf(` AND agent_version = $%d`, len(args))
		}
	}
	if len(statuses) > 0 {
		args = append(args, statuses)
		query += fmt.Sprintf(` AND %s = ANY($%d)`, sessionStatusExpr, len(args))
	}
	// A fixed order, so two malformed bounds name the same one every time.
	for _, b := range [...]struct{ key, op string }{
		{"created_at[gt]", ">"}, {"created_at[gte]", ">="},
		{"created_at[lt]", "<"}, {"created_at[lte]", "<="},
	} {
		key, op := b.key, b.op
		ts, err := parseTimeParam(q, key)
		if err != nil {
			return nil, err
		}
		if ts != nil {
			args = append(args, *ts)
			query += fmt.Sprintf(` AND created_at %s $%d`, op, len(args))
		}
	}
	sortDir := "DESC"
	if order == "asc" {
		sortDir = "ASC"
	}
	orderDir, reversed := sortDir, false
	if page.cur != nil {
		// Another list's cursor, in the reference's words for one (2026-10-24
		// tool-name-page-tokens idx 41).
		if page.cur.foreignToTime(cursorSessions) {
			return nil, foreignCursorError(cursorSessions, page.cur, pageTokenOtherEndpoint)
		}
		var clause string
		clause, orderDir, reversed = keysetClause(sortDir, page.cur, len(args))
		args = append(args, page.cur.t, page.cur.id)
		query += clause
	}
	args = append(args, page.limit+1)
	query += fmt.Sprintf(` ORDER BY created_at %s, id %s LIMIT $%d`, orderDir, orderDir, len(args))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var data []any
	type rowKey struct {
		t  time.Time
		id string
	}
	var keys []rowKey
	fetched := 0
	for rows.Next() {
		fetched++
		if fetched > page.limit {
			break
		}
		var row sessionRow
		var creator sessionCreator
		fields := row.scanFields()
		if directory {
			fields = append(fields, &creator.ID, &creator.Type, &creator.Name)
		}
		if err := rows.Scan(fields...); err != nil {
			return nil, err
		}
		rendered, err := renderSession(row)
		if err != nil {
			return nil, err
		}
		if directory {
			data = append(data, directoryEntry(rendered, creator))
		} else {
			data = append(data, rendered)
		}
		keys = append(keys, rowKey{row.createdAt, row.id})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if reversed {
		for i, j := 0, len(data)-1; i < j; i, j = i+1, j-1 {
			data[i], data[j] = data[j], data[i]
			keys[i], keys[j] = keys[j], keys[i]
		}
	}
	out := biPageJSON{Data: data}
	if out.Data == nil {
		out.Data = []any{}
	}
	out.NextPage, out.PrevPage = pageEdges(page.space, cursorSessions, len(data), fetched > page.limit, page.cur != nil, reversed,
		func(i int) (time.Time, string) { return keys[i].t, keys[i].id })
	return out, nil
}

// requireNotRunning locks the session row and refuses the mutation while the
// session is running, with what refusal returns — the reference documents that
// a running session cannot be archived or deleted (an interrupt must settle it
// idle first); the reject status and each route's sentence are the ones
// recorded from the reference (2026-09-02 batch2 `sessT.archive.while-running`
// and `sessT.delete.while-running`, #540; docs/DIVERGENCES.md, whose session
// threads entry covers rescheduling). The archive sentence says only pending or
// idle sessions may be archived, but only running is refused here. The row lock
// holds the status still until the caller's tx commits, so an approval flipping
// the session to running cannot slip between the check and the mutation.
//
// It is also the first half of a lock order the mutation depends on: the session
// row before anything that cascades from it. internal/gatetoken.Ensure takes the
// same order on purpose, and taking the two the other way round here would
// reopen the deadlock #313 closed. The work API's claim takes a session's item
// and never its row, so it has no order to keep (claimWork, #643).
func requireNotRunning(ctx context.Context, tx pgx.Tx, id string, refusal func() error) error {
	var status string
	err := tx.QueryRow(ctx, `SELECT status FROM sessions WHERE sessions.workspace_id = $2 AND id = $1 FOR UPDATE`, id, workspace.ID(ctx)).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound("session %s not found", id)
	}
	if err != nil {
		return err
	}
	if status == string(domain.SessionRunning) {
		return refusal()
	}
	return nil
}

func (s *server) archiveSession(r *http.Request) (any, error) {
	ctx := r.Context()
	id := normalizeSessionID(r.PathValue("id"))
	if err := checkID(id, "session"); err != nil {
		return nil, err
	}
	tx, err := s.beginResourceWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := requireNotDreamOwned(ctx, tx, id); err != nil {
		return nil, err
	}
	if err := requireNotRunning(ctx, tx, id, func() error {
		return errInvalid("Session %s cannot be archived while its status is %q. Only pending or idle sessions may be archived.",
			id, domain.SessionRunning)
	}); err != nil {
		return nil, err
	}
	row, moves, err := s.archiveSessionInTx(ctx, tx, id, true)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	for _, st := range moves {
		events.RecordSessionStatus(ctx, st)
	}
	return renderSession(row)
}

// archiveSessionInTx is the archive itself, without the guards the handler
// runs ahead of it: the session's end ends its live child threads (plan 35
// decision 12) — before the archive mark, which closes the log to appends.
// The primary is left exactly as it was, which is what the reference does: its
// archived session's primary stays idle, archived_at null, updated_at at
// whatever the thread's own last change set it to (#713, recorded 2026-09-12).
// Idempotent, because both of the session's stamps are COALESCEd.
//
// The dream runner's closing arm shares it (plan 41 §4.1 arm 1), where
// requireNotDreamOwned would refuse the runner itself and the not-running
// check is the arm's own decision rather than a rejected request. Both count
// the session status moves it returns — ending a child can move the status —
// after their commit (#731). Only the public archive collects outputs.
func (s *server) archiveSessionInTx(ctx context.Context, tx pgx.Tx, id string, publicArchive bool) (sessionRow, []domain.SessionStatus, error) {
	// Read ahead of the COALESCE rather than after it, because afterwards the
	// two cases are indistinguishable: the stamp is set either way, and an
	// archive that changed nothing must not claim a session just ended. One
	// round trip, and the handler's guards have already taken this row FOR
	// UPDATE by the time it runs; the dream runner's closing arm takes the
	// same lock and re-reads the status under it before calling in (#716).
	// Both callers hold this row, and a third would have to as well.
	var alreadyArchived bool
	var priorStatus string
	if err := tx.QueryRow(ctx,
		`SELECT archived_at IS NOT NULL, status FROM sessions WHERE sessions.workspace_id = $2 AND id = $1`, id, workspace.ID(ctx)).Scan(&alreadyArchived, &priorStatus); err != nil {
		return sessionRow{}, nil, err
	}
	// A failed session has already ended. The recorded archive response and
	// subsequent GET both preserve its null archived_at (#577).
	ended := priorStatus == string(domain.SessionTerminated)
	if publicArchive && ended {
		row, err := scanSession(tx.QueryRow(ctx,
			`SELECT `+sessionColumns+` FROM sessions WHERE sessions.workspace_id = $2 AND id = $1`, id, workspace.ID(ctx)))
		return row, nil, err
	}
	// The dream runner still stamps its private pipeline archived. Its
	// terminal settlement already closed the children and outcomes.
	var moves []domain.SessionStatus
	if !ended {
		var err error
		moves, err = terminateLiveChildren(ctx, tx, s.log, id)
		if err != nil {
			return sessionRow{}, nil, err
		}
	}
	// Capture the child's fold before appending any moves from settling the
	// primary. An archive that was already idle has no new snapshot to take.
	childFoldedIdle := priorStatus == string(domain.SessionRescheduling) &&
		len(moves) > 0 && moves[len(moves)-1] == domain.SessionIdle

	var flip bool
	if !alreadyArchived && !ended {
		flow, err := events.ThreadToolFlow(ctx, tx, domain.ID(id), "", platformExecuted)
		if err != nil {
			return sessionRow{}, nil, err
		}
		// The archive ends an active outcome as an interrupt does, writing its
		// span.outcome_evaluation_end, and the projection flips with it — or
		// GET would report an outcome still live on a session that can no
		// longer pursue it. That holds whatever the primary is parked on: a
		// call the archive settles below, a wait_for_agents on children the
		// archive has just ended, or nothing at all (retries_exhausted).
		var batch []events.NewEvent
		var opts events.AppendOptions
		if flow.Unsettled {
			env, err := events.SessionEnvironmentKind(ctx, tx, domain.ID(id))
			if err != nil {
				return sessionRow{}, nil, err
			}
			out, err := s.interruptThreadInTx(ctx, tx, env, interruptThreadIn{
				sessionID: domain.ID(id), status: string(domain.SessionIdle), all: true, primaryInterrupted: true,
			})
			if err != nil {
				return sessionRow{}, nil, err
			}
			opts.Then = func(ctx context.Context, tx pgx.Tx) error {
				if _, err := s.log.AdvanceThreadTools(ctx, tx, domain.ID(id), "", platformExecuted); err != nil {
					return err
				}
				return s.queue.CancelSession(ctx, tx, domain.ID(id))
			}
			// What settling wrote — the results and the outcome ends — then
			// the idle it ends in: the order an interrupt's are written in
			// (#539), with no interrupt event between, since none was posted.
			batch, flip = append(out.settled, out.idled...), out.outcomeFlip
			moves = append(moves, out.moves...)
		} else if batch, flip, err = events.InterruptOutcomes(ctx, tx, domain.ID(id), events.InterruptedExplanation); err != nil {
			return sessionRow{}, nil, err
		}
		if flip {
			opts.MutateOutcomes = events.FlipNonTerminalOutcomes(time.Now().UTC(), events.InterruptedExplanation)
		}
		if len(batch) > 0 || opts.Then != nil {
			if _, err := s.log.AppendInTx(ctx, tx, domain.ID(id), batch, opts); err != nil {
				return sessionRow{}, nil, err
			}
		}
	}
	row, err := scanSession(tx.QueryRow(ctx,
		`UPDATE sessions SET
		   updated_at  = CASE WHEN archived_at IS NULL THEN now() ELSE updated_at END,
		   archived_at = COALESCE(archived_at, now())
		 WHERE sessions.workspace_id = $2 AND id = $1 RETURNING `+sessionColumns, id, workspace.ID(ctx)))
	if err != nil {
		return sessionRow{}, nil, err
	}
	// An archived session's sandbox is the reaper's too, so the ending wakes
	// it here rather than at the handler (#354, plan 48): every caller of this
	// function archives a session, the dream runner's closing arm included,
	// and riding the transaction costs none of them a response. Only when this
	// call is what archived it — re-archiving ends nothing, and a wake that
	// reports an ending would have every executor sweep for a request that
	// changed no row.
	if !alreadyArchived {
		if publicArchive && childFoldedIdle && row.status == string(domain.SessionIdle) && !flip {
			if err := s.queueArchiveHarvest(ctx, tx, id); err != nil {
				return sessionRow{}, nil, err
			}
		}
		if err := events.NotifyReapKick(ctx, tx); err != nil {
			return sessionRow{}, nil, err
		}
	}
	return row, moves, nil
}

// queueArchiveHarvest replaces any stale work while the session row is still
// locked. A queued harvest would occupy the dedup slot, and a claimed one
// must lose its lease before the final harvest can publish the snapshot.
func (s *server) queueArchiveHarvest(ctx context.Context, tx pgx.Tx, id string) error {
	var envID domain.ID
	var kind domain.EnvironmentKind
	if err := tx.QueryRow(ctx, `SELECT e.id, e.kind FROM sessions s
		JOIN environments e ON e.id = s.environment_id WHERE s.id = $1 AND s.workspace_id = $2`, id, workspace.ID(ctx)).Scan(&envID, &kind); err != nil {
		return err
	}
	if kind != domain.EnvCloud {
		return nil
	}
	if err := s.queue.CancelSession(ctx, tx, domain.ID(id)); err != nil {
		return err
	}
	return s.queue.EnqueueArchiveHarvest(ctx, tx, envID, domain.ID(id))
}

// sessionDeleteBroadcastBudget bounds the terminal broadcasts, which run
// detached from the request: past the commit, nothing the caller does should
// decide what its fellow subscribers see. Bounded because a delete that has
// already succeeded must not hold its response open behind a pool that has
// stopped answering, and a publish is one pool acquire and one NOTIFY round
// trip — a moment is worth waiting; a minute is not.
//
// It is now the only post-commit budget here. The object cleanup that used to
// own the other one is gone: its keys are enqueued in the transaction and a
// sweeper removes them (plan 50), so bytes are no longer something this
// response can run out of time for. A dropped frame is the one loss on this
// path that nothing retries — it is owed to whoever holds a stream open at this
// moment and to nobody after, which is why it is worth a budget of its own and
// why the count of what went undelivered is logged rather than discarded.
const sessionDeleteBroadcastBudget = 5 * time.Second

// deleteSessionBeforeCommitHook is a test-only seam fired after the delete has
// enqueued its object keys and before it commits; nil in production. That
// window is where plan 50's decision 2 lives and the only place either half of
// it can be seen. A row written on the transaction is invisible to every other
// connection until the commit and one written beside it is not — and an error
// returned here fails the delete in that same window, so the rollback half
// ("a delete that does not commit owes nothing") has somewhere to happen too.
var deleteSessionBeforeCommitHook func() error

// deleteSessionAfterCommitHook is a test-only seam fired between the delete's
// commit and its terminal broadcasts; nil in production. That window is the
// whole of the case the detached context exists for — a caller that hangs up
// on a delete which has already succeeded.
var deleteSessionAfterCommitHook func()

func (s *server) deleteSession(r *http.Request) (any, error) {
	ctx := r.Context()
	id := normalizeSessionID(r.PathValue("id"))
	if err := checkID(id, "session"); err != nil {
		return nil, err
	}
	tx, err := store.BeginObjectDelete(ctx, s.pool)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockResourceWrite(ctx, tx); err != nil {
		return nil, err
	}
	if err := requireNotDreamOwned(ctx, tx, id); err != nil {
		return nil, err
	}
	if err := requireNotRunning(ctx, tx, id, func() error {
		return errInvalid("Cannot delete session while it is running. Send an interrupt event or wait for the session to complete.")
	}); err != nil {
		return nil, err
	}
	// The tombstone rides the deleting transaction, written while the row can
	// still be joined: it is the affirmative evidence the reaper's deleted
	// tier runs on — a missing row alone also describes a sandbox that was
	// never this deployment's — and it records the environment kind because
	// only a cloud session's sandbox is the platform's to destroy (plan 24).
	if _, err := tx.Exec(ctx, store.SessionTombstoneInsertSQL, id); err != nil {
		return nil, err
	}
	// And the wake for it, in the same transaction and next to the row it is
	// owed to (#354, plan 48): the sandbox goes when an executor sweeps, and
	// without this it sweeps at its next interval. Postgres holds a NOTIFY
	// until commit, so no reaper can be woken to look for a tombstone this
	// transaction has not yet made visible, and a delete that rolls back
	// wakes nobody. Losing the wake costs one reap interval, never a sandbox —
	// the tombstone is the durable statement and every sweep re-reads it.
	if err := events.NotifyReapKick(ctx, tx); err != nil {
		return nil, err
	}
	// The live children end with the session (decision 12), but their rows
	// go with it too, so the termination is broadcast below, not appended.
	liveChildren, err := liveChildThreads(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	// Its sessions tokens go with the row by migration 0043's trigger.
	if _, err := tx.Exec(ctx, `DELETE FROM sessions WHERE sessions.workspace_id = $2 AND id = $1`, id, workspace.ID(ctx)); err != nil {
		return nil, err
	}
	// The checkpoint marker row goes in the same transaction — it carries no
	// FK by design, so nothing cascades it, and the reaper cannot be its
	// owner: a session whose sandbox was already reaped (the idle tier's
	// steady state) never appears in another Owned listing, so a row left
	// here would linger forever. Found by plan 24's acceptance run.
	if _, err := tx.Exec(ctx, `DELETE FROM session_checkpoints WHERE session_id = $1`, id); err != nil {
		return nil, err
	}
	// The deliverables the session produced go with it, and files uploaded
	// through the files API do not — the reference's own split: "Files you
	// uploaded through the Files API are also unaffected, but files the session
	// itself produced are scoped to it and are permanently deleted along with
	// its filesystem." The session's rows are exactly the scope_type='session'
	// ones: internal/executor's harvest writes its outputs that way and
	// mountFileCopy (#578) its copies of the files it mounted, while an upload
	// writes neither scope column and a dream's files carry dream_id instead.
	// The copies go with the session too, which the docs' sentence does not
	// settle — a copy is scoped to the session without being produced by it —
	// so that is ours, INFERRED (docs/DIVERGENCES.md); deleting one never takes
	// its upload's bytes, which the reference count keeps while the upload
	// lives. files.scope_id is polymorphic and so carries no foreign key,
	// which is why this is by hand rather than a
	// cascade — the checkpoint row above is deleted for the same reason (#266). Since 0036 the schema does
	// hold half of that "exactly" — the two scope columns are present together
	// or not at all — but not the half this clause turns on: nothing pins the
	// type's value, so a scope_id paired with some other type would still slip
	// a DELETE that dropped `scope_type = 'session'`, which is why it stays. The
	// object keys come back because the objects outlive the rows; how
	// completely those are removed after the commit is the enqueue's own
	// paragraph below.
	//
	// Taking these rows while holding the session is the right way round, and
	// worth saying because the wrong way round is a deadlock (#313). Every
	// production path that holds both takes the session first — internal/
	// executor's settleHarvest locks it FOR UPDATE before replacing the
	// snapshot, and an outcome submission locks its own session before taking a
	// referenced rubric file FOR SHARE. The paths that touch a file row without
	// one, DELETE /v1/files/{id} among them, ask for no session lock afterwards,
	// so no reverse edge exists for this to close a cycle against. Among the
	// file rows the locks go in id order, which is the order every path that
	// holds several takes them in: a create mounting two of this session's
	// files holds them FOR SHARE in that order (lockFileRows), so this cannot
	// hold one it waits for while it waits for the other.
	deliverables, err := tx.Query(ctx,
		`DELETE FROM files
		  WHERE id IN (SELECT id FROM files WHERE scope_type = 'session' AND scope_id = $1 AND workspace_id = $2
		                ORDER BY id FOR UPDATE)
		 RETURNING `+store.FileObjectKeySQL, id, workspace.ID(ctx))
	if err != nil {
		return nil, err
	}
	fileKeys, err := pgx.CollectRows(deliverables, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	// The bytes are owed here rather than deleted here (plan 50, #645 + #320).
	// Enqueued in this transaction, from the keys of the rows it has just
	// taken, so the record of what is owed commits with the rows that stopped
	// referring to it: an enqueue after the commit would leave the crash
	// window it exists to close still open, and a delete on the request path — which is what this
	// replaces — left anything a slow or refusing store did not finish orphaned
	// for good, since nothing revisited it.
	//
	// The checkpoint key goes with them. Its old comment argued best-effort was
	// enough because the reaper's deleted tier deletes the same key first, but
	// a reap pass visits only what provider.Owned() still returns, so a session
	// whose sandbox the idle tier already destroyed has no second remover at
	// all (#320).
	//
	// Enqueued whether or not this process has a store, which is the part that
	// looks wrong and is not. Whether an object was written is a fact about the
	// deployment that wrote it, not about the configuration this replica booted
	// with: a control plane that had a store and restarts without one — an
	// env var dropped in a deploy, a config that has drifted from the
	// executor's — would otherwise take the rows away and record nothing, and
	// restoring the configuration could not recover keys nobody wrote down.
	// That is the permanent orphaning this plan exists to end, reintroduced by
	// the guard against it.
	//
	// The other direction costs nothing. For a deployment that never had a
	// store there are no deliverables to enqueue — the harvest needs one — so
	// what accumulates is a row per deleted session naming a checkpoint that
	// was never written, and the first sweeper to run deletes a missing key,
	// which every backend answers nil, and drains them.
	//
	// A copy's key is its upload's, so two copies of one upload return it
	// twice; it goes in once, and is dropped from the queue while the upload
	// or another copy still names it (EnqueueObjectDeletes).
	keys := append([]string{blob.SessionCheckpointKey(id)}, fileKeys...)
	if err := store.EnqueueObjectDeletes(ctx, tx, keys); err != nil {
		return nil, err
	}
	// Test seam: read the queue from another connection in exactly this window,
	// or fail the delete here to watch the rollback. nil in production.
	if deleteSessionBeforeCommitHook != nil {
		if err := deleteSessionBeforeCommitHook(); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	// The rows are visible the instant the commit returns, so the sweeper is
	// asked to look now — here rather than after the broadcasts below, which is
	// the difference between freeing the bytes in milliseconds and freeing them
	// after however much of sessionDeleteBroadcastBudget a database that has
	// stopped answering spends. The send is non-blocking and infallible: it
	// cannot fail a request that has already succeeded, and it is never
	// load-bearing, bringing forward only what this replica's own interval
	// would do anyway (plan 50).
	s.objectDeletes.Wake()
	// Test seam: hang up on the request in exactly this window. nil in production.
	if deleteSessionAfterCommitHook != nil {
		deleteSessionAfterCommitHook()
	}
	// The session.deleted event terminates any active event stream. It
	// cannot be persisted — the log rows just cascaded away with the
	// session — so it goes out as an ephemeral broadcast, best-effort:
	// the delete itself has already succeeded. Each live child's
	// session.thread_status_terminated goes out first, the same way, on the
	// child's own stream and cross-posted to the session's.
	//
	// Detached from the request context — the decision the object cleanup this
	// function used to run made first, for the reason plan 50 kept: past the commit, nothing
	// the caller does should decide what its fellow subscribers see. The two
	// kinds are owed differently, and the child's is why this matters. A lost
	// session.deleted still reaches its watchers a ping later, synthesized by
	// the stream's own check for a session that is gone; nothing anywhere
	// regenerates a child's termination.
	bctx, cancelBroadcast := context.WithTimeout(context.WithoutCancel(ctx), sessionDeleteBroadcastBudget)
	defer cancelBroadcast()
	var undelivered int
	var firstErr error
	note := func(err error) {
		if err == nil {
			return
		}
		undelivered++
		if firstErr == nil {
			firstErr = err
		}
	}
	for _, child := range liveChildren {
		frame := map[string]any{
			"id":                domain.NewID("sevt").String(),
			"type":              string(domain.EventSessionThreadStatusTerminated),
			"processed_at":      time.Now().UTC(),
			"session_thread_id": child.id,
			"agent_name":        child.agentName,
		}
		note(s.log.PublishThreadEventFrame(bctx, domain.ID(id), domain.ID(child.id), frame))
		note(s.log.PublishEventFrame(bctx, domain.ID(id), frame))
	}
	note(s.log.PublishEventFrame(bctx, domain.ID(id), map[string]any{
		"id":           domain.NewID("sevt").String(),
		"type":         "session.deleted",
		"processed_at": time.Now().UTC(),
	}))
	// Counted and said once for the set, the shape the sweeper's pass uses.
	// Best-effort still means the delete stands whatever this reports; it does
	// not mean nobody should be told. Past this point the only thing that can
	// drop a frame is the database the transaction just committed through, and
	// that is a condition an operator can act on and a discarded error hides.
	if undelivered > 0 {
		slog.WarnContext(ctx, "session delete broadcasts not delivered",
			"session", id, "frames", undelivered, "children", len(liveChildren),
			"error", firstErr)
	}
	return map[string]string{"id": id, "type": "session_deleted"}, nil
}
