package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
)

// agentJSON is the BetaManagedAgentsAgent wire shape: every field is
// api:"required" and always rendered.
type agentJSON struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Version int64  `json:"version"`

	domain.AgentSpec

	Metadata   map[string]string `json:"metadata"`
	CreatedAt  time.Time         `json:"created_at"`
	UpdatedAt  time.Time         `json:"updated_at"`
	ArchivedAt *time.Time        `json:"archived_at"`
}

func renderAgent(id, name string, version int64, spec agentSpec, metadata map[string]string,
	createdAt, updatedAt time.Time, archivedAt *time.Time) agentJSON {
	spec.Normalize()
	// The response carries resolved toolset configuration: both toolset kinds
	// come back with configs and default_config present and every enabled /
	// permission_policy inside them concrete. Resolution happens here rather
	// than at write, so the store keeps the client's own bytes — see
	// toolset.Materialize.
	spec.Tools = toolset.MaterializeTools(spec.Tools)
	spec.Model = renderAgentModel(spec.Model)
	if metadata == nil {
		metadata = map[string]string{}
	}
	return agentJSON{
		ID: id, Type: "agent", Name: name, Version: version, AgentSpec: spec,
		Metadata: metadata, CreatedAt: createdAt.UTC(), UpdatedAt: updatedAt.UTC(),
		ArchivedAt: utcPtr(archivedAt),
	}
}

// agentUpdatePath opens the path of a field the update route refuses. The
// reference names a refused field by its path, bare on create and under
// "agent." on update — recorded on update for its parse layer
// ("Failed to parse request: agent.model.effort: …", 2026-09-12 batch1
// `rec91.model.update.effort-bogus`; "… agent.tools[0].configs[0]…",
// `rec91.web.config.fetch-empty`) and its schema layer ("agent.tools.0.…",
// `rec91.web.config.fetch-65`). Its length sentence ("tools.0.name: maximum
// string length is 128", 2026-10-24 tool-name-page-tokens idx 9; #987) names
// the bare path on both routes, so capRunes takes no prefix. Its semantic layer
// ("Agent has invalid configuration: …", "invalid metadata: …",
// "`inference_geo`: …") names no path on either route (#540).
const agentUpdatePath = "agent."

// parseAgentSpecFields reads the spec-shaped fields shared by create and
// update bodies into spec, tracking which keys were present. `multiagent` is
// not read here: its resolution needs the write transaction (resolveRoster),
// so create/update handle it beside their INSERT/UPDATE. prefix opens every
// field path a refusal names but a length's (capRunes): "" on create,
// agentUpdatePath on update.
func parseAgentSpecFields(obj map[string]json.RawMessage, spec *agentSpec, prefix string) error {
	if raw, ok := obj["model"]; ok {
		if isNull(raw) {
			return errInvalid("model cannot be cleared")
		}
		m, err := parseAgentModel(raw, prefix)
		if err != nil {
			return err
		}
		// An omitted effort survives only while the model ID stays the same;
		// a new model uses its own default. The public guide refines the SDK's
		// shorter "omitting it leaves the stored value unchanged" comment:
		// https://platform.claude.com/docs/en/managed-agents/agent-setup#update-semantics
		if m.Effort == "" && m.ID == spec.Model.ID {
			m.Effort = spec.Model.Effort
		}
		spec.Model = m
	}
	// A fixed order, so a body with both fields over their bounds names the
	// same one on every request: the SDK params' own field order, description
	// before system on create and update alike (checked against
	// anthropic-sdk-go v1.70.1 — betaagent.go BetaAgentNewParams.Description
	// and BetaAgentUpdateParams.Description). Which one the reference names
	// first is unrecorded.
	for _, f := range []struct {
		key   string
		dst   *string
		limit int
	}{
		{"description", &spec.Description, maxAgentDescriptionRunes},
		{"system", &spec.System, maxAgentSystemRunes},
	} {
		val, set, null, err := stringField(obj, f.key)
		if err != nil {
			return err
		}
		if set {
			if null {
				val = ""
			} else if err := capRunes(f.key, val, f.limit); err != nil {
				return err
			}
			*f.dst = val
		}
	}
	if raw, ok := obj["tools"]; ok {
		items, err := parseAgentTools(raw, prefix)
		if err != nil {
			return err
		}
		spec.Tools = items
	}
	if raw, ok := obj["mcp_servers"]; ok {
		items, err := parseMCPServers(raw, "", prefix, capRunes)
		if err != nil {
			return err
		}
		spec.MCPServers = items
	}
	if raw, ok := obj["skills"]; ok {
		items, err := parseSkills(raw)
		if err != nil {
			return err
		}
		spec.Skills = items
	}
	return nil
}

func (s *server) createAgent(r *http.Request) (any, error) {
	ctx := r.Context()
	body, err := readBody(r)
	if err != nil {
		return nil, err
	}
	id := domain.NewID(domain.PrefixAgent).String()

	tx, err := s.beginResourceWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// The conflict arm cannot fire here: the id was minted a line ago.
	if _, err := s.insertAgentInTx(ctx, tx, body, id, false); err != nil {
		return nil, err
	}
	// Read back rather than returned: the insert body is shared with the dream
	// runner, which wants no response, so the render takes its values from the
	// rows just written — inside the same transaction, so it sees exactly them.
	var (
		name                 string
		specJSON, metaJSON   []byte
		createdAt, updatedAt time.Time
	)
	if err := tx.QueryRow(ctx,
		`SELECT name, spec, metadata, created_at, updated_at FROM agents WHERE agents.workspace_id = $2 AND id = $1`, id, workspace.ID(ctx)).
		Scan(&name, &specJSON, &metaJSON, &createdAt, &updatedAt); err != nil {
		return nil, err
	}
	spec, metadata, err := decodeSpecAndMetadata(specJSON, metaJSON)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return renderAgent(id, name, 1, spec, metadata, createdAt, updatedAt, nil), nil
}

// insertAgentInTx is create's parse-and-insert: the request JSON POST /v1/agents
// accepts, normalized the way the handler normalizes it (resolveRoster and the
// rest), written under the caller's id into `agents` and `agent_versions`
// version 1 — a session's foreign key points at the version row — inside the
// caller's transaction, which it never commits.
//
// The handler passes the id it just minted and internal=false. The dream runner
// passes its fixed id, internal=true and the request body of plan 41 §4.3, so
// its hidden agent is normalized by the handler's own code and no plan text has
// to spell out a stored row (§4.2 step 3). An existing ID leaves both rows
// unchanged for that caller: the first dream on a fresh platform writes the rows
// and every later one finds them. inserted is false when the id already
// existed, and the rows are then whatever the first writer left.
func (s *server) insertAgentInTx(ctx context.Context, tx pgx.Tx, body json.RawMessage,
	id string, internal bool) (inserted bool, err error) {
	obj, err := decodeBodyObject(body)
	if err != nil {
		return false, err
	}
	if err := rejectUnknownKeys(obj, "name", "model", "system", "description",
		"tools", "mcp_servers", "skills", "metadata", "multiagent"); err != nil {
		return false, err
	}
	name, err := requiredString(obj, "name")
	if err != nil {
		return false, err
	}
	if err := capRunes("name", name, maxAgentNameRunes); err != nil {
		return false, err
	}
	if raw, ok := obj["model"]; !ok || isNull(raw) {
		return false, errInvalid("model is required")
	}
	var spec agentSpec
	if err := parseAgentSpecFields(obj, &spec, ""); err != nil {
		return false, err
	}
	spec.Normalize()
	if err := validateAgentSpec(spec); err != nil {
		return false, err
	}
	metadata, err := parseMetadata(obj)
	if err != nil {
		return false, err
	}
	if err := validateAgentMetadataCaps(metadata); err != nil {
		return false, err
	}

	// The roster resolves inside the transaction (FOR SHARE on its members),
	// with `self` pinned to the version this create produces.
	if raw, ok := obj["multiagent"]; ok && !isNull(raw) {
		if spec.Multiagent, err = resolveRoster(ctx, tx, raw, id, 1, ""); err != nil {
			return false, err
		}
	}
	if err := validateSkillRefs(ctx, tx, obj["skills"]); err != nil {
		return false, err
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return false, err
	}

	// A cross-agent cursor uses the snapshot time. Stamp it after
	// the roster locks, once for both the Agent and its first version.
	tag, err := tx.Exec(ctx,
		`WITH inserted AS (
			INSERT INTO agents (workspace_id, id, name, version, spec, metadata, internal, created_at, updated_at)
			VALUES ($6, $1, $2, 1, $3, $4, $5, statement_timestamp(), statement_timestamp())
			ON CONFLICT DO NOTHING
			RETURNING id, version, name, spec, created_at
		 )
		 INSERT INTO agent_versions (agent_id, version, name, spec, created_at)
		 SELECT id, version, name, spec, created_at FROM inserted`,
		id, name, specJSON, metadata, internal, workspace.ID(ctx))
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

func (s *server) getAgent(r *http.Request) (any, error) {
	ctx := r.Context()
	id := r.PathValue("id")
	if err := checkAgentPathID(id); err != nil {
		return nil, err
	}
	q, err := queryValues(r)
	if err != nil {
		return nil, err
	}
	if v := q.Get("version"); v != "" {
		version, err := strconv.ParseInt(v, 10, 64)
		if err != nil || version < 1 {
			return nil, errInvalid("version must be a positive integer")
		}
		return s.getAgentVersion(ctx, id, version)
	}

	var (
		name                 string
		version              int64
		specJSON, metaJSON   []byte
		createdAt, updatedAt time.Time
		archivedAt           *time.Time
	)
	err = s.pool.QueryRow(ctx,
		`SELECT name, version, spec, metadata, created_at, updated_at, archived_at
		 FROM agents WHERE agents.workspace_id = $2 AND id = $1`+notInternal, id, workspace.ID(ctx)).
		Scan(&name, &version, &specJSON, &metaJSON, &createdAt, &updatedAt, &archivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("agent %s not found", id)
	}
	if err != nil {
		return nil, err
	}
	spec, metadata, err := decodeSpecAndMetadata(specJSON, metaJSON)
	if err != nil {
		return nil, err
	}
	return renderAgent(id, name, version, spec, metadata, createdAt, updatedAt, archivedAt), nil
}

// getAgentVersion renders a pinned immutable snapshot. The snapshot's
// created_at doubles as updated_at: that is when this version came to exist
// and it never changed afterwards.
func (s *server) getAgentVersion(ctx context.Context, id string, version int64) (any, error) {
	var (
		name               string
		specJSON, metaJSON []byte
		createdAt, vAt     time.Time
		archivedAt         *time.Time
	)
	err := s.pool.QueryRow(ctx,
		`SELECT v.name, v.spec, a.metadata, a.created_at, v.created_at, a.archived_at
		 FROM agents a JOIN agent_versions v ON v.agent_id = a.id
		 WHERE a.workspace_id = $3 AND a.id = $1 AND v.version = $2`+notInternal, id, version, workspace.ID(ctx)).
		Scan(&name, &specJSON, &metaJSON, &createdAt, &vAt, &archivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("agent %s version %d not found", id, version)
	}
	if err != nil {
		return nil, err
	}
	spec, metadata, err := decodeSpecAndMetadata(specJSON, metaJSON)
	if err != nil {
		return nil, err
	}
	return renderAgent(id, name, version, spec, metadata, createdAt, vAt, archivedAt), nil
}

func decodeSpecAndMetadata(specJSON, metaJSON []byte) (agentSpec, map[string]string, error) {
	var spec agentSpec
	if err := json.Unmarshal(specJSON, &spec); err != nil {
		return spec, nil, fmt.Errorf("decode stored agent spec: %w", err)
	}
	metadata := map[string]string{}
	if err := json.Unmarshal(metaJSON, &metadata); err != nil {
		return spec, nil, fmt.Errorf("decode stored metadata: %w", err)
	}
	return spec, metadata, nil
}

func (s *server) updateAgent(r *http.Request) (any, error) {
	ctx := r.Context()
	id := r.PathValue("id")
	obj, err := decodeObject(r)
	if err != nil {
		return nil, err
	}
	if err := rejectUnknownKeys(obj, "version", "name", "model", "system", "description",
		"tools", "mcp_servers", "skills", "metadata", "multiagent"); err != nil {
		return nil, err
	}
	// version is the optimistic-concurrency check, and it is opt-in: supplied, the
	// update must match the stored version (which is at least 1); *omitted*, the
	// update applies unconditionally. An explicit null is omission — a 2026-09-02
	// recording answered {"version": null} with 200 and an unchanged version
	// (#78), which reverses the argument this code used to make from the wire
	// typing the field as an integer.
	var expected *int64
	if raw, ok := obj["version"]; ok && !isNull(raw) {
		var v int64
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, errInvalid("version must be an integer")
		}
		if v < 1 {
			return nil, errInvalid("version must be at least 1")
		}
		expected = &v
	}
	if err := checkAgentPathID(id); err != nil {
		return nil, err
	}

	tx, err := s.beginResourceWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var (
		name                 string
		current              int64
		specJSON, metaJSON   []byte
		createdAt, updatedAt time.Time
		archivedAt           *time.Time
	)
	err = tx.QueryRow(ctx,
		`SELECT name, version, spec, metadata, created_at, updated_at, archived_at
		 FROM agents WHERE agents.workspace_id = $2 AND id = $1`+notInternal+` FOR UPDATE`, id, workspace.ID(ctx)).
		Scan(&name, &current, &specJSON, &metaJSON, &createdAt, &updatedAt, &archivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("agent %s not found", id)
	}
	if err != nil {
		return nil, err
	}
	if archivedAt != nil {
		// The reference's sentence (2026-09-02 batch2 `agent.update.archived`,
		// #540); the id it drops is the request's own path.
		return nil, errInvalid("Cannot modify archived agent")
	}
	if expected != nil && *expected != current {
		// The wire carries the reference's recorded sentence, which names
		// neither version (#540); the operator's log keeps both, so a stale
		// caller one revision behind is still told apart from one twenty behind.
		slog.InfoContext(ctx, "agent update refused: stale version",
			"request_id", requestIDFrom(ctx), "agent_id", id,
			"expected_version", *expected, "current_version", current)
		return nil, errConflict("Concurrent modification detected. Please fetch the latest version and retry.")
	}

	spec, metadata, err := decodeSpecAndMetadata(specJSON, metaJSON)
	if err != nil {
		return nil, err
	}
	// A body that names no mutating field is a no-op, not a version bump: the
	// reference answers {} and {"version": null} with 200 and an unchanged
	// version, updated_at and snapshot list (recorded 2026-09-02, #78). It runs
	// after the existence, archived and optimistic checks above, so a no-op body
	// still 404s on a missing agent, refuses an archived one, and honours the
	// precondition it carries.
	//
	// The test is the body's SHAPE, not whether the merge would change anything.
	// THREE bodies reach it, because the condition reads key presence and not
	// value: {} and {"version": null}, both recorded, and a version-only body
	// carrying an integer, which is ours by the same reasoning — the precondition
	// above has already accepted or rejected it, so nothing is left for it to do
	// — and which did bump before this change. Bodies that name a mutating field
	// but leave the value equal — {"metadata": {}} on a metadata-less agent,
	// {"name": "<the current name>"} — still bump and write a snapshot, exactly
	// as before. That much is deliberate: outside the version-only case the
	// recording pins nothing, so an unpinned body keeps the behavior it had
	// rather than inheriting a guess about value comparison, which the reference
	// is unrecorded on.
	//
	// Returning without committing is deliberate: the deferred Rollback releases
	// the FOR UPDATE lock, and there is nothing to commit.
	if _, hasVersion := obj["version"]; len(obj) == 0 || (len(obj) == 1 && hasVersion) {
		return renderAgent(id, name, current, spec, metadata, createdAt, updatedAt, archivedAt), nil
	}
	newName, set, null, err := stringField(obj, "name")
	if err != nil {
		return nil, err
	}
	if set {
		if null || newName == "" {
			return nil, errInvalid("name cannot be cleared")
		}
		if err := capRunes("name", newName, maxAgentNameRunes); err != nil {
			return nil, err
		}
		name = newName
	}
	if err := parseAgentSpecFields(obj, &spec, agentUpdatePath); err != nil {
		return nil, err
	}
	if err := validateSkillRefs(ctx, tx, obj["skills"]); err != nil {
		return nil, err
	}
	spec.Normalize()
	// Validated on the merged result: the reference's update wording is "the
	// agent's resulting tools", so an update that clears tools while keeping
	// stored servers answers for what it leaves behind.
	if err := validateAgentSpec(spec); err != nil {
		return nil, err
	}
	if raw, ok := obj["metadata"]; ok {
		metadata, err = patchMetadata(metadata, raw, false)
		if err != nil {
			return nil, err
		}
		if err := validateAgentMetadataCaps(metadata); err != nil {
			return nil, err
		}
	}

	newVersion := current + 1
	// The roster is replaced as a whole when sent (`null` clears it) and left
	// as stored when omitted — it never follows later member updates (docs).
	// `self` pins the version this update produces, in both cases: a kept
	// roster's self entry moves from the current version to the new one, so
	// "self" keeps meaning this coordinator at the version a session resolves.
	if raw, ok := obj["multiagent"]; ok {
		if isNull(raw) {
			spec.Multiagent = nil
		} else if spec.Multiagent, err = resolveRoster(ctx, tx, raw, id, newVersion, agentUpdatePath); err != nil {
			return nil, err
		}
	} else if spec.Multiagent, err = repinSelf(spec.Multiagent, id, current, newVersion); err != nil {
		return nil, err
	}
	newSpecJSON, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	// The transaction can predate a lock wait. Return the same write
	// time on this response, version reads and cross-agent cursors.
	if err := tx.QueryRow(ctx,
		`WITH changed AS (
			UPDATE agents SET name = $2, version = $3, spec = $4, metadata = $5, updated_at = clock_timestamp()
			WHERE agents.workspace_id = $6 AND id = $1
			RETURNING id, version, name, spec, updated_at
		 )
		 INSERT INTO agent_versions (agent_id, version, name, spec, created_at)
		 SELECT id, version, name, spec, updated_at FROM changed
		 RETURNING created_at`,
		id, name, newVersion, newSpecJSON, metadata, workspace.ID(ctx)).Scan(&updatedAt); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return renderAgent(id, name, newVersion, spec, metadata, createdAt, updatedAt, archivedAt), nil
}

func (s *server) listAgents(r *http.Request) (any, error) {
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
	gte, err := parseTimeParam(q, "created_at[gte]")
	if err != nil {
		return nil, err
	}
	lte, err := parseTimeParam(q, "created_at[lte]")
	if err != nil {
		return nil, err
	}

	query := `SELECT id, name, version, spec, metadata, created_at, updated_at, archived_at FROM agents WHERE workspace_id = $1` + notInternal
	args := []any{workspace.ID(ctx)}
	if !includeArchived {
		query += ` AND archived_at IS NULL`
	}
	if gte != nil {
		args = append(args, *gte)
		query += fmt.Sprintf(` AND created_at >= $%d`, len(args))
	}
	if lte != nil {
		args = append(args, *lte)
		query += fmt.Sprintf(` AND created_at <= $%d`, len(args))
	}
	if page.cur != nil {
		// Unidirectional list: only its own forward time cursors are valid.
		if page.cur.foreignToTime(cursorAgents) || page.cur.dir != dirNext {
			return nil, foreignCursorError(cursorAgents, page.cur, pageTokenEmptyCursor)
		}
		args = append(args, page.cur.t, page.cur.id)
		query += fmt.Sprintf(` AND (created_at, id) < ($%d, $%d)`, len(args)-1, len(args))
	}
	args = append(args, page.limit+1)
	query += fmt.Sprintf(` ORDER BY created_at DESC, id DESC LIMIT $%d`, len(args))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var data []any
	var lastT time.Time
	var lastID string
	fetched := 0
	for rows.Next() {
		fetched++
		if fetched > page.limit {
			break
		}
		var (
			id, name             string
			version              int64
			specJSON, metaJSON   []byte
			createdAt, updatedAt time.Time
			archivedAt           *time.Time
		)
		if err := rows.Scan(&id, &name, &version, &specJSON, &metaJSON, &createdAt, &updatedAt, &archivedAt); err != nil {
			return nil, err
		}
		spec, metadata, err := decodeSpecAndMetadata(specJSON, metaJSON)
		if err != nil {
			return nil, err
		}
		data = append(data, renderAgent(id, name, version, spec, metadata, createdAt, updatedAt, archivedAt))
		lastT, lastID = createdAt, id
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := pageJSON{Data: data}
	if out.Data == nil {
		out.Data = []any{}
	}
	if fetched > page.limit {
		c := encodeTimeCursor(page.space, cursorAgents, dirNext, lastT, lastID)
		out.NextPage = &c
	}
	return out, nil
}

func (s *server) listAgentVersions(r *http.Request) (any, error) {
	ctx := r.Context()
	id := r.PathValue("id")
	if err := checkAgentPathID(id); err != nil {
		return nil, err
	}
	q, err := queryValues(r)
	if err != nil {
		return nil, err
	}
	page, err := parsePage(workspace.ID(ctx), q)
	if err != nil {
		return nil, pageParseError(err)
	}

	var (
		metaJSON   []byte
		createdAt  time.Time
		archivedAt *time.Time
	)
	err = s.pool.QueryRow(ctx,
		`SELECT metadata, created_at, archived_at FROM agents WHERE agents.workspace_id = $2 AND id = $1`+notInternal, id, workspace.ID(ctx)).
		Scan(&metaJSON, &createdAt, &archivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("agent %s not found", id)
	}
	if err != nil {
		return nil, err
	}
	metadata := map[string]string{}
	if err := json.Unmarshal(metaJSON, &metadata); err != nil {
		return nil, err
	}

	query := `SELECT version, name, spec, created_at FROM agent_versions WHERE agent_id = $1`
	args := []any{id}
	var before time.Time
	if page.cur != nil {
		if page.cur.list != cursorAgentVersions || !page.cur.versioned || page.cur.dir != dirNext {
			return nil, foreignCursorError(cursorAgentVersions, page.cur, "invalid page cursor")
		}
		// Versions are local to an agent. Across agents only the snapshot
		// time transfers. Never use the cursor's source to fetch rows.
		if page.cur.id != "" && page.cur.id != id {
			before = page.cur.t
		} else {
			args = append(args, page.cur.version)
			query += ` AND version < $2`
			before = page.cur.versionBefore
		}
		// Historical timestamps can be out of version order after lock
		// waits. Preserve the selection across every page of this walk.
		if !before.IsZero() {
			args = append(args, before)
			query += fmt.Sprintf(` AND created_at < $%d`, len(args))
		}
	}
	args = append(args, page.limit+1)
	query += fmt.Sprintf(` ORDER BY version DESC LIMIT $%d`, len(args))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var data []any
	var lastVersion int64
	var lastTime time.Time
	fetched := 0
	for rows.Next() {
		fetched++
		if fetched > page.limit {
			break
		}
		var (
			version  int64
			name     string
			specJSON []byte
			vAt      time.Time
		)
		if err := rows.Scan(&version, &name, &specJSON, &vAt); err != nil {
			return nil, err
		}
		var spec agentSpec
		if err := json.Unmarshal(specJSON, &spec); err != nil {
			return nil, err
		}
		data = append(data, renderAgent(id, name, version, spec, metadata, createdAt, vAt, archivedAt))
		lastVersion, lastTime = version, vAt
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := pageJSON{Data: data}
	if out.Data == nil {
		out.Data = []any{}
	}
	if fetched > page.limit {
		c := encodeVersionCursor(page.space, id, lastVersion, lastTime, before)
		out.NextPage = &c
	}
	return out, nil
}

// refuseDeploymentsPinningAgent answers 400 while a deployment that can still
// fire pins the agent. The reference archives those deployments in the same
// operation; this platform refuses instead, because the cascade is
// unrecoverable here — nothing unarchives a deployment and there is no
// DELETE /v1/deployments, so one mistaken archive would destroy every schedule
// pinning the agent past recovery (plan 37 decision 7). Teardown becomes
// ordered: archive the deployments, then the agent.
//
// An archived deployment never blocks. It is terminal and can never fire, and
// blocking on one would build a dead end of its own — an agent no operator
// could ever archive, because nothing clears the deployment.
//
// The LIMIT bounds the output and not the work: count(*) OVER () reads every
// live deployment of the agent whatever index serves it. What an index can take
// off is the rest, and deployments_agent_live_idx (0035) is shaped to — the
// seek, the archived_at predicate and this ORDER BY in one partial index, so
// the planner has an ordered index-only path here and does not have to read the
// agent's archived deployments to discard them (#523).
//
// Runs inside archiveAgent's transaction, which already holds FOR UPDATE on the
// agent row. The querier parameter would take the pool just as happily, and
// passing it there would drop that guarantee without a word.
func refuseDeploymentsPinningAgent(ctx context.Context, db querier, agentID string) error {
	rows, err := db.Query(ctx,
		`SELECT id, count(*) OVER () FROM deployments
		  WHERE deployments.workspace_id = $3 AND agent_id = $1 AND archived_at IS NULL
		  ORDER BY created_at, id LIMIT $2`, agentID, blockingDeploymentsNamed, workspace.ID(ctx))
	if err != nil {
		return err
	}
	defer rows.Close()

	var named []string
	var total int
	for rows.Next() {
		var id string
		if err := rows.Scan(&id, &total); err != nil {
			return err
		}
		named = append(named, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	switch {
	case total == 0:
		return nil
	case total == 1:
		return errInvalid("agent %s is pinned by deployment %s; archive it first", agentID, named[0])
	case total > len(named):
		return errInvalid("agent %s is pinned by %d deployments (%s and %d more); archive them first",
			agentID, total, strings.Join(named, ", "), total-len(named))
	default:
		return errInvalid("agent %s is pinned by %d deployments (%s); archive them first",
			agentID, total, strings.Join(named, ", "))
	}
}

func (s *server) archiveAgent(r *http.Request) (any, error) {
	ctx := r.Context()
	id := r.PathValue("id")
	if err := checkAgentPathID(id); err != nil {
		return nil, err
	}
	tx, err := s.beginResourceWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// FOR UPDATE, then the check, then the write, all in one transaction, so a
	// deployment cannot appear between "none pins this agent" and the archive.
	// Deployment create always takes FOR SHARE on the agent it pins, and a
	// deployment update takes it whenever the body carries `agent` — those two
	// are the only paths that can establish a pin, which is what has to be
	// locked out. An update omitting `agent` rewrites agent_id to the value it
	// already held and takes no agent lock; it needs none, because the pin it
	// preserves is already visible to the count below. Locking create alone
	// would not have been enough: a deployment's agent cannot be cleared but can
	// be repinned, so a repin racing this would leave a live deployment pinning
	// an archived agent.
	var archivedAt *time.Time
	err = tx.QueryRow(ctx, `SELECT archived_at FROM agents WHERE agents.workspace_id = $2 AND id = $1`+notInternal+` FOR UPDATE`, id, workspace.ID(ctx)).Scan(&archivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("agent %s not found", id)
	}
	if err != nil {
		return nil, err
	}
	// The refusal guards the transition, so an agent that is already archived
	// skips it and re-archives idempotently rather than answering 400 about a
	// state it is already in. Nothing is lost by the skip: create and update
	// both refuse an archived agent, so no live deployment can come to pin one.
	if archivedAt == nil {
		if err := refuseDeploymentsPinningAgent(ctx, tx, id); err != nil {
			return nil, err
		}
	}

	var (
		name                 string
		version              int64
		specJSON, metaJSON   []byte
		createdAt, updatedAt time.Time
	)
	// An earlier update can finish while this transaction waits for the agent.
	// Stamp both fields in this statement and keep the first archive time.
	err = tx.QueryRow(ctx,
		`UPDATE agents SET
		   updated_at  = CASE WHEN archived_at IS NULL THEN statement_timestamp() ELSE updated_at END,
		   archived_at = COALESCE(archived_at, statement_timestamp())
		 WHERE agents.workspace_id = $2 AND id = $1
		 RETURNING name, version, spec, metadata, created_at, updated_at, archived_at`, id, workspace.ID(ctx)).
		Scan(&name, &version, &specJSON, &metaJSON, &createdAt, &updatedAt, &archivedAt)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	spec, metadata, err := decodeSpecAndMetadata(specJSON, metaJSON)
	if err != nil {
		return nil, err
	}
	return renderAgent(id, name, version, spec, metadata, createdAt, updatedAt, archivedAt), nil
}
