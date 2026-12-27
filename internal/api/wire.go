package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/skills"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/unknownkey"
)

// maxBodyBytes bounds request bodies; agent specs are small configuration
// documents, not payloads.
const maxBodyBytes = 4 << 20

// nulEscape is the six bytes of the JSON escape for U+0000, spelled as a byte
// slice so no editor or tool can rewrite the sequence into the byte it denotes.
var nulEscape = []byte{'\\', 'u', '0', '0', '0', '0'}

// decodeObject reads the request body as a single JSON object, keyed by raw
// field so handlers can distinguish omitted / null / value — the reference
// updates are patches where that distinction is semantic.
func decodeObject(r *http.Request) (map[string]json.RawMessage, error) {
	raw, err := readBody(r)
	if err != nil {
		return nil, err
	}
	return decodeBodyObject(raw)
}

// readBody and decodeBodyObject are decodeObject's two halves. They are split
// because the two creates whose parse-and-insert the dream runner shares
// (insertAgentInTx, insertEnvironmentInTx) take the request JSON itself rather
// than the decoded map: the handler reads the bytes, the shared body decodes
// them, and both callers get the same rejections in the same order.
func readBody(r *http.Request) (json.RawMessage, error) {
	// Read one byte past the limit so oversize bodies are detected as such
	// instead of being truncated into a misleading JSON parse error.
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		return nil, errInvalid("could not read request body")
	}
	if len(raw) > maxBodyBytes {
		return nil, &apiError{http.StatusRequestEntityTooLarge, errTypeRequestTooLarge,
			fmt.Sprintf("request body larger than %d bytes", maxBodyBytes)}
	}
	return raw, nil
}

func decodeBodyObject(raw json.RawMessage) (map[string]json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	// JSON is UTF-8 (RFC 8259), so this refuses nothing legal — and it sits
	// here, beside rejectNULBody and for its reason, because no later parser
	// can: encoding/json silently rewrites an invalid byte in a string to
	// U+FFFD, so by the time a field validator such as memsync.ValidateContent
	// runs, the value is already valid and already not what the client sent.
	// A lone-surrogate escape ("\ud800") is replaced the same way and is
	// deliberately not covered: that is the decoder's documented behavior on an
	// escape the client wrote, not a byte it sent.
	if !utf8.Valid(raw) {
		return nil, errInvalid("request body must be valid UTF-8")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, errInvalid("request body must be a JSON object")
	}
	if obj == nil {
		return map[string]json.RawMessage{}, nil
	}
	if err := rejectNULBody(raw); err != nil {
		return nil, err
	}
	return obj, nil
}

// rejectNULBody rejects U+0000 anywhere in the request body. It is valid JSON
// (the \u0000 escape) but Postgres can store it in neither a text column
// (SQLSTATE 22021) nor a jsonb value (22P05), nor bind it in the text[] the
// work endpoint's metadata deletes use — so letting it through turns a
// well-formed request into a 500 at insert time.
//
// The guard sits here, on the decode every JSON *object* body passes through,
// rather than on the individual field parsers: the unstorable byte is a property
// of the request, not of any one field, and the nested raw-JSON payloads (the
// agent spec's tools/mcp_servers/skills, the environment config's package lists
// and allowed_hosts) never reach stringField at all. One chokepoint is also what
// keeps the endpoints from diverging — the Go-side metadata merge behind
// agents/environments/sessions would otherwise drop an unstorable delete key as
// a silent no-op while the identical patch against the work endpoint's SQL-side
// merge failed. internal/events applies the same rule to inbound event payloads.
//
// Two body reads are deliberately not covered, neither of which can reach
// Postgres: parseStopForce reads the stop body's single bool directly, and the
// archive/ack/heartbeat handlers read no body at all. Path IDs and query
// parameters are a separate surface carrying the same defect — see #135.
func rejectNULBody(raw []byte) error {
	// A raw 0x00 byte in a JSON string is itself invalid JSON, so the object
	// decode above has already rejected it: the six-byte escape is the only way
	// a NUL survives into a decoded string. Its absence therefore proves the
	// body clean without a second parse, which on the events endpoint — the one
	// carrying megabyte tool output — is the difference between ~14ms and ~0.04ms.
	if !bytes.Contains(raw, nulEscape) {
		return nil
	}
	// UseNumber keeps number literals as their source text. Decoding into the
	// default float64 would reject an out-of-range literal such as 1e400 — legal
	// JSON that Postgres stores happily, and that reaches here through any
	// passthrough field (a custom tool's input_schema, the environment config) —
	// turning a working request into a 400 on a body this guard should only ever
	// have inspected. json.Number is a distinct type, so the walk ignores it.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return errInvalid("request body must be a JSON object")
	}
	return rejectNUL(v, "")
}

// rejectNUL walks every decoded string — object keys and values alike — and
// names the offending path, so a client can find the value instead of hunting
// through its own request.
func rejectNUL(v any, path string) error {
	const rule = `must not contain U+0000 (the \u0000 escape): it cannot be stored`
	switch x := v.(type) {
	case string:
		if strings.ContainsRune(x, 0) {
			return errInvalid("%s %s", fieldPath(path), rule)
		}
	case []any:
		for i, elem := range x {
			if err := rejectNUL(elem, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case map[string]any:
		for k, elem := range x {
			// A NUL-bearing key is reported by its parent: echoing the key back
			// would put the byte we just rejected into the error message.
			if strings.ContainsRune(k, 0) {
				return errInvalid("%s keys %s", fieldPath(path), rule)
			}
			child := k
			if path != "" {
				child = path + "." + k
			}
			if err := rejectNUL(elem, child); err != nil {
				return err
			}
		}
	}
	return nil
}

// fieldPath names the request itself when the offending value sits at the root
// (a top-level key), where there is no field path to quote.
func fieldPath(path string) string {
	if path == "" {
		return "the request body"
	}
	return path
}

// checkID rejects a malformed path id with the 404 an unknown id already gets.
// Path IDs and id-shaped query parameters are the separate surface rejectNULBody
// flags: http.ServeMux decodes %00 into a real NUL in PathValue / URL.Query, and
// — like an invalid-UTF-8 byte — it binds straight into Postgres and fails as a
// 500 (SQLSTATE 22021). domain.Valid admits only this platform's minting
// alphabet, which holds neither, so validating the id's shape before it reaches
// a bind parameter closes the whole class. resource names the resource in the
// wire message, so a malformed id is indistinguishable from a merely-absent one
// (see #135). Where the reference tells the two apart, the id is read by
// domain.WellFormedID instead (checkAgentPathID, threadIDs).
func checkID(id, resource string) error {
	if !domain.ID(id).Valid() {
		return errNotFound("%s %s not found", resource, id)
	}
	return nil
}

// checkAgentPathID is checkID for an agent path id, which the reference
// answers apart from an absent one: 400, "Invalid agent ID." (2026-09-02
// batch2 #115 `agent.get.coordinator.after-member-update`, a prefix-less
// `undefined`; #841). Malformed is domain.WellFormedID's: a reference-format
// id (batch2 #136 read `agent_01UreT9PZKHtpNLgeSGzPCQh`) and the fixed
// agent_dreamrunner go on to the lookup and its 404, the hidden row's
// included. Every agent path route shares it, though only the get was
// recorded (INFERRED, docs/DIVERGENCES.md).
func checkAgentPathID(id string) error {
	if !domain.WellFormedID(id, domain.PrefixAgent) {
		return errInvalid("Invalid agent ID.")
	}
	return nil
}

// checkWorkID is checkID for the work API. An id carrying none of the prefixes
// the reference accepts is its recorded 400 (2026-09-12 batch1 #59
// `rec91.work.poll.post-metadata`, a POST to …/work/poll read as work_id
// "poll"; #841), on every {work_id} route, though only the update was recorded
// (INFERRED, docs/DIVERGENCES.md). The accepted set is the sentence's three
// plus sesn_, which the reference's own work ids carry and its routes were
// recorded taking. An accepted id that domain.Valid refuses is then the 404
// without a lookup — every cse_ id, cse being no prefix this platform knows,
// and a sesn_ or session_ token outside its alphabet: this platform mints none
// of them, so none can name an item. The not-found message omits the id
// (matching mapWorkErr's ErrWorkNotFound) so a worker cannot tell a malformed
// token from an item it is not allowed to see.
func checkWorkID(id domain.ID) error {
	switch {
	case id.HasPrefix(domain.PrefixWork), id.HasPrefix(domain.PrefixSession), id.Prefix() == "cse":
	default:
		return errInvalid(`Invalid work ID format: expected session_*, cse_*, or work_* prefix, got "%s".`, id)
	}
	if !id.Valid() {
		return errNotFound("work item not found")
	}
	return nil
}

// storableText reports whether s can be stored as Postgres text: valid UTF-8
// with no U+0000. An id-shaped query value is validated with domain.ID.Valid
// instead; this covers a free-form filter such as the event types[] list, whose
// members are compared against stored event names — an unknown-but-storable
// value filters to empty, so only the unstorable byte is rejected (with a 400).
func storableText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// rejectUnknownKeys mirrors the reference API's strict parameter validation:
// unrecognized body fields are an error, not a silent no-op — a typo'd field
// name must not vanish into accepted-but-ignored input. The sentence is the
// reference's strict decoder's, recorded on agents, sessions, deployments,
// vaults and vault credentials (#540) and answered by every caller, recorded
// or not (INFERRED, docs/DIVERGENCES.md), and like that decoder it names the bare
// key even inside a nested object (`resources[0].mount_path` is reported as
// "mount_path"). Two surfaces speak another dialect and do not call this:
// environments, recorded with pydantic's sentence, and the console and work
// routes, pydantic surfaces whose unknown-key sentence no recording holds.
func rejectUnknownKeys(obj map[string]json.RawMessage, allowed ...string) error {
	if key, ok := unknownkey.Least(obj, allowed...); ok {
		return errInvalid("Failed to parse request body: unknown field %q", key)
	}
	return nil
}

// fieldRequired refuses obj when key is absent from it, in the words pydantic
// gives a missing field — path, the field as the sentence names it, then
// ": Field required" — which the reference was recorded answering on the
// routes that call this (#540). Absence only: a null or empty value is each
// caller's own refusal.
func fieldRequired(obj map[string]json.RawMessage, key, path string) error {
	if _, ok := obj[key]; !ok {
		return errInvalid("%s: Field required", path)
	}
	return nil
}

// parseDecimalInt reads s as an integer spelled in decimal — an optional sign,
// then digits, and nothing else — so ok is false for anything else. A
// well-formed integer outside int64 is overflow, n then saturated at the
// bound its sign points to. The shape is judged before the value because
// strconv.ParseInt reports the overflow of a run of digits before it reads
// what follows it, which would call "99999999999999999999x" out of range
// rather than not an integer at all.
func parseDecimalInt(s string) (n int64, ok, overflow bool) {
	digits := s
	if digits != "" && (digits[0] == '+' || digits[0] == '-') {
		digits = digits[1:]
	}
	if digits == "" || strings.Trim(digits, "0123456789") != "" {
		return 0, false, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if errors.Is(err, strconv.ErrRange) {
		return n, true, true
	}
	return n, err == nil, false
}

func isNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// present reports whether an optional raw value carries something: neither
// absent (empty) nor an explicit null.
func present(raw json.RawMessage) bool {
	return len(raw) > 0 && !isNull(raw)
}

// stringField parses an optional string field. Returns set=false when the key
// is absent; null=true when explicitly null.
func stringField(obj map[string]json.RawMessage, key string) (val string, set, null bool, err error) {
	raw, ok := obj[key]
	if !ok {
		return "", false, false, nil
	}
	if isNull(raw) {
		return "", true, true, nil
	}
	if e := json.Unmarshal(raw, &val); e != nil {
		return "", true, false, errInvalid("%s must be a string", key)
	}
	return val, true, false, nil
}

// requiredString parses a required, non-empty string field.
func requiredString(obj map[string]json.RawMessage, key string) (string, error) {
	val, set, null, err := stringField(obj, key)
	if err != nil {
		return "", err
	}
	if !set || null || val == "" {
		return "", errInvalid("%s is required", key)
	}
	return val, nil
}

// parseMetadata parses a full metadata object (create semantics: all values
// must be strings). Unstorable U+0000 in a key or value is already gone:
// rejectNULBody rejects it for the whole body, before any parser runs.
func parseMetadata(obj map[string]json.RawMessage) (map[string]string, error) {
	md := map[string]string{}
	raw, ok := obj["metadata"]
	if !ok || isNull(raw) {
		return md, nil
	}
	if err := json.Unmarshal(raw, &md); err != nil {
		return nil, errInvalid("metadata must be an object of string values")
	}
	if md == nil {
		md = map[string]string{}
	}
	if _, ok := md[""]; ok {
		return nil, errEmptyMetadataKey
	}
	return md, nil
}

// The documented key range is 1–64 characters. The lower bound is enforced on
// what a caller sends — a create's bag here, a patch's upserts in
// splitMetadataPatch — and not on the merged map validateMetadataCaps sees,
// so a row that acquired an empty key before the bound was checked (#484)
// stays patchable and `{"": null}` is the way to shed it.
var errEmptyMetadataKey = errInvalid("metadata keys cannot be empty")

// splitMetadataPatch partitions a metadata patch object into per-key upserts and
// deletes: a string value upserts the key, an explicit null deletes it, and when
// emptyDeletes is set an empty string also deletes (the reference's environment
// rule). It is the shared string-or-null parse behind both patchMetadata (the
// Go-side merge for agents/environments/sessions) and the work endpoint's
// SQL-side merge, so the two can never drift.
func splitMetadataPatch(raw json.RawMessage, emptyDeletes bool) (upserts map[string]string, deletes []string, err error) {
	var patch map[string]*string
	if err := json.Unmarshal(raw, &patch); err != nil {
		return nil, nil, errInvalid("metadata must be an object of string-or-null values")
	}
	upserts = map[string]string{}
	for k, v := range patch {
		if v == nil || (emptyDeletes && *v == "") {
			deletes = append(deletes, k)
			continue
		}
		if k == "" {
			return nil, nil, errEmptyMetadataKey
		}
		upserts[k] = *v
	}
	return upserts, deletes, nil
}

// patchMetadata applies update semantics onto existing metadata: a string
// value upserts the key, an explicit null deletes it. emptyDeletes matches
// the environment-update rule, where an empty string also deletes (the
// reference documents this for environments only).
func patchMetadata(existing map[string]string, raw json.RawMessage, emptyDeletes bool) (map[string]string, error) {
	if isNull(raw) {
		return existing, nil
	}
	upserts, deletes, err := splitMetadataPatch(raw, emptyDeletes)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for k, v := range existing {
		out[k] = v
	}
	for _, k := range deletes {
		delete(out, k)
	}
	for k, v := range upserts {
		out[k] = v
	}
	return out, nil
}

// The metadata caps the reference documents identically for vaults (the
// public vaults guide's limits table, plan 12 D7), agents (the SDK's
// create/update params, checked against anthropic-sdk-go v1.70.1 — betaagent.go
// BetaAgentNewParams.Metadata and BetaAgentUpdateParams.Metadata, #66), and
// sessions (#289): at most 16 pairs, keys up to 64 chars, values up to 512.
// Environments document none — recorded in docs/DIVERGENCES.md.
const (
	metadataMaxPairs = 16
	metadataKeyMax   = 64
	metadataValueMax = 512
)

// validateMetadataCaps enforces the documented caps on a full metadata map —
// called on create and after every patch, so an update cannot grow past them.
// Lengths count runes, not bytes (the filesupload.go precedent for
// character-documented limits); which unit the reference counts is
// unobserved — recorded in docs/DIVERGENCES.md (#66). The pair-count refusal
// is the reference's sentence on agents (validateAgentMetadataCaps) and ours
// on every other resource, where it is unrecorded.
func validateMetadataCaps(md map[string]string) error {
	if len(md) > metadataMaxPairs {
		return errInvalid("metadata cannot exceed %d pairs", metadataMaxPairs)
	}
	// In byte order, so a bag over both bounds draws the same refusal on
	// every request.
	for _, k := range slices.Sorted(maps.Keys(md)) {
		v := md[k]
		if utf8.RuneCountInString(k) > metadataKeyMax {
			return errInvalid("metadata keys cannot exceed %d characters", metadataKeyMax)
		}
		if utf8.RuneCountInString(v) > metadataValueMax {
			return errInvalid("metadata values cannot exceed %d characters", metadataValueMax)
		}
	}
	return nil
}

// validateAgentMetadataCaps is validateMetadataCaps on agent create and
// update, whose pair-count refusal is the reference's recorded sentence
// (2026-09-02 batch2 `agent.create.metadata-17-keys`, #540). It counts the
// bag the write would store — on update the post-patch one, which "would
// have" fits too.
func validateAgentMetadataCaps(md map[string]string) error {
	if len(md) > metadataMaxPairs {
		return errInvalid("invalid metadata: metadata map would have %d entries, exceeding the maximum of %d",
			len(md), metadataMaxPairs)
	}
	return validateMetadataCaps(md)
}

// Only agent responses default the speed. Keep the request, execution
// snapshots and Dream model unchanged.
func renderAgentModel(m domain.Model) domain.Model {
	if m.ID != "" && m.Speed == "" {
		m.Speed = "standard"
	}
	return m
}

// Raw roster members and new session.updated events may contain fields
// unknown to this binary. Patch just the missing speed on object models.
func materializeAgentModel(agent map[string]json.RawMessage) {
	raw := agent["model"]
	var m domain.Model
	if json.Unmarshal(raw, &m) != nil || m.ID == "" || m.Speed != "" {
		return
	}
	var fields map[string]json.RawMessage
	m = renderAgentModel(m)
	if json.Unmarshal(raw, &fields) != nil { // legacy model ID string
		agent["model"] = mustJSON(m)
		return
	}
	fields["speed"] = mustJSON(m.Speed)
	agent["model"] = mustJSON(fields)
}

// parseModel parses the wire's string-or-object model form and validates it.
func parseModel(raw json.RawMessage) (domain.Model, error) {
	var m domain.Model
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, errInvalid("model must be a model id string or a {id, speed, effort, inference_geo} object: %s", err)
	}
	if m.ID == "" {
		return m, errInvalid("model.id is required")
	}
	if m.Speed != "" && m.Speed != "standard" && m.Speed != "fast" {
		return m, errInvalid(`model.speed must be "standard" or "fast"`)
	}
	return m, nil
}

// parseAgentModel is parseModel on agent create and update, which answer a bad
// effort level string and a bad inference_geo string in the reference's
// recorded words (2026-09-12 batch1 `rec91.model.update.effort-bogus` and
// `rec91.model.update.geo-bogus`, #540). prefix opens the effort path, as
// agentUpdatePath does on update; the inference_geo sentence names no path on
// either route. Session overrides and dreams keep parseModel's sentences, the
// reference's being unrecorded there.
func parseAgentModel(raw json.RawMessage, prefix string) (domain.Model, error) {
	var m domain.Model
	err := json.Unmarshal(raw, &m)
	var effort *domain.EffortLevelError
	switch {
	case errors.As(err, &effort):
		return m, errInvalid("Failed to parse request: %smodel.effort: %q is not a valid value; "+
			"expected one of high, low, max, medium, xhigh", prefix, effort.Level)
	case errors.Is(err, domain.ErrInferenceGeoValue):
		return m, errInvalid("`inference_geo`: must be one of %q: invalid inference_geo value",
			[]string{"global", "us"})
	}
	return parseModel(raw)
}

// rawList parses a JSON array field into its raw elements. Explicit null is
// treated as an empty list (the reference's "send empty/null to clear").
func rawList(raw json.RawMessage, key string) ([]json.RawMessage, error) {
	if isNull(raw) {
		return []json.RawMessage{}, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, errInvalid("%s must be an array", key)
	}
	if items == nil {
		items = []json.RawMessage{}
	}
	return items, nil
}

// parseTools validates the tools[] union: each entry must carry a known type
// discriminator and that variant's required fields. The full raw objects are
// handed on for storage unchanged, so what an update merges against is what the
// client sent; the response is rendered from them rather than being them, since
// renderAgent resolves the toolset configuration first (toolset.Materialize).
// prefix opens the path a custom tool's name is refused under, as the session
// route names it (checkCustomToolName).
func parseTools(raw json.RawMessage, prefix string) ([]json.RawMessage, error) {
	return parseToolsWith(raw, false, prefix)
}

// Agent routes use the recorded field paths for config errors (#540, #481).
// Session overrides retain local messages.
func parseAgentTools(raw json.RawMessage, prefix string) ([]json.RawMessage, error) {
	return parseToolsWith(raw, true, prefix)
}

func parseToolsWith(raw json.RawMessage, agentRoute bool, prefix string) ([]json.RawMessage, error) {
	items, err := rawList(raw, "tools")
	if err != nil {
		return nil, err
	}
	for i, item := range items {
		var probe struct {
			Type          string          `json:"type"`
			Name          *string         `json:"name"`
			Description   string          `json:"description"`
			MCPServerName string          `json:"mcp_server_name"`
			InputSchema   json.RawMessage `json:"input_schema"`
		}
		if err := json.Unmarshal(item, &probe); err != nil {
			return nil, errInvalid("tools entries must be objects")
		}
		switch probe.Type {
		case "agent_toolset_20260401":
			// configs/default_config are optional, but a malformed enable flag
			// or permission_policy must be a 400 here rather than a toolset that
			// wedges every turn when the brain resolves it.
			if err := toolset.Validate(item); err != nil {
				var cfg *toolset.ConfigError
				if agentRoute && errors.As(err, &cfg) {
					return nil, errInvalid("%s", cfg.AgentMessage(prefix, i))
				}
				return nil, errInvalid("%s", err)
			}
		case "custom":
			if probe.Name == nil || probe.Description == "" || len(probe.InputSchema) == 0 || isNull(probe.InputSchema) {
				return nil, errInvalid("custom tools require name, description, and input_schema")
			}
			// The name's bound comes before the reserved prefix, as the
			// reference was recorded putting it (2026-10-24
			// tool-name-page-tokens idx 14; #987), and after the required
			// fields, an order of ours.
			if err := checkCustomToolName(*probe.Name, i, agentRoute, prefix); err != nil {
				return nil, uncachedError(err)
			}
			// The frame an MCP tool's model-facing name is composed in is
			// reserved, in the reference's words (2026-09-03 batch2
			// `agent.create.mcp-name-collision`; #573), so no custom tool can
			// take an MCP tool's name. Recorded on agent create, it binds every
			// route that takes tools[] from a request, the path opened as that
			// route opens it: a session's override or mid-session update would
			// otherwise hand a custom tool the name, and the brain gives a
			// custom tool the name over any MCP tool (resolveTools). A stored
			// tools[] is never parsed again, so an agent stored before this
			// check still resolves.
			if strings.HasPrefix(*probe.Name, domain.MCPModelNamePrefix) {
				return nil, uncachedError(errInvalid("%stools.%d.custom.name: custom tool name %q uses reserved MCP tool prefix",
					prefix, i, *probe.Name))
			}
		case "mcp_toolset":
			if probe.MCPServerName == "" {
				return nil, errInvalid("mcp_toolset tools require mcp_server_name")
			}
			// The same eager shape check the agent toolset gets above, for the
			// same reason: encoding/json drops a misspelled key, so an
			// unchecked `permission_polciy` would leave the tool on the
			// toolset's default — and this toolset's default is the one that
			// gates on human confirmation (issue #26, extended to the MCP arm).
			if err := toolset.ValidateMCPToolset(item); err != nil {
				invalid := errInvalid("%s", err)
				if errors.Is(err, toolset.ErrUnknownConfigField) {
					return nil, uncachedError(invalid)
				}
				return nil, invalid
			}
		default:
			return nil, errInvalid("unknown tool type %q", probe.Type)
		}
	}
	return items, nil
}

// A custom tool's name is "1-128 characters; letters, digits, underscores, and
// hyphens" (checked against anthropic-sdk-go v1.70.1 — betaagent.go
// BetaManagedAgentsCustomToolParams.Name), the Messages tool-name pattern, which
// the reference quotes when it refuses one (2026-10-24 tool-name-page-tokens
// idx 3; #987).
const (
	customToolNamePattern  = `^[a-zA-Z0-9_-]{1,128}$`
	maxCustomToolNameRunes = 128
)

var customToolNameRE = regexp.MustCompile(customToolNamePattern)

// checkCustomToolName holds a request's custom tool name to its bound, the
// length refused first (2026-10-24 tool-name-page-tokens idx 1–15; #987).
// Agent create and update answer the length and an empty name at the bare
// tools.N.name (idx 2, 8, 9), and the class under prefix, as the reserved
// prefix is. The session routes answer the length in their override words
// under prefix (idx 10, 13); there an empty name fails the class, which needs
// one character. The class and the empty name are recorded on agent create
// alone. The length counts characters, as capRunes does. A stored tools[] is
// never parsed again, so an agent stored over the bound before #987 still
// resolves.
func checkCustomToolName(name string, i int, agentRoute bool, prefix string) error {
	if customToolNameRE.MatchString(name) {
		return nil
	}
	path := fmt.Sprintf("%stools.%d.custom.name", prefix, i)
	if agentRoute {
		bare := fmt.Sprintf("tools.%d.name", i)
		if err := capRunes(bare, name, maxCustomToolNameRunes); err != nil {
			return err
		}
		if name == "" {
			return errInvalid("%s: minimum string length is 1", bare)
		}
	} else if err := capOverrideRunes(path, name, maxCustomToolNameRunes); err != nil {
		return err
	}
	return errInvalid("%s: does not match regex pattern `%s`", path, customToolNamePattern)
}

// parseMCPServers validates mcp_servers[]: only {type:"url", name, url}, the
// name at most maxMCPServerNameRunes and the url free of non-ASCII. prefix opens
// the path the name's cap is refused under, as parseTools' prefix does, and
// capName words the refusal. urlPrefix opens the url's path, which differs from
// prefix on agent update alone: the name's length sentence is bare there, and
// the url's schema sentence takes agentUpdatePath.
func parseMCPServers(raw json.RawMessage, prefix, urlPrefix string, capName func(path, val string, limit int) error) ([]json.RawMessage, error) {
	items, err := rawList(raw, "mcp_servers")
	if err != nil {
		return nil, err
	}
	for i, item := range items {
		var probe struct {
			Type string `json:"type"`
			Name string `json:"name"`
			URL  string `json:"url"`
		}
		if err := json.Unmarshal(item, &probe); err != nil {
			return nil, errInvalid("mcp_servers entries must be objects")
		}
		if probe.Type != "url" || probe.Name == "" || probe.URL == "" {
			return nil, errInvalid(`mcp_servers entries require type "url", name, and url`)
		}
		if err := capName(fmt.Sprintf("%smcp_servers.%d.name", prefix, i), probe.Name, maxMCPServerNameRunes); err != nil {
			return nil, uncachedError(err)
		}
		// The reference refuses a url whose host is a U-label, in these words,
		// on every route that takes one (#614). A URI cannot hold a non-ASCII
		// character anywhere, so the check is on the whole string. That is an
		// inference past the host, the only place it was recorded. A
		// percent-encoded host must still decode to a valid endpoint.
		// Session policy also checks the spelling on the wire.
		if hasNonASCII(probe.URL) {
			return nil, uncachedError(errInvalid("%smcp_servers.%d.url: must be a valid URI", urlPrefix, i))
		}
		if _, err := declaredMCPHost(probe.URL, urlPrefix, i); err != nil {
			return nil, err
		}
	}
	return items, nil
}

// hasNonASCII reports whether s holds a byte outside ASCII. It is the one test
// behind the refusal of a Unicode host on the wire (#614): an allowed_hosts
// entry on either list, and an MCP server url.
func hasNonASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= utf8.RuneSelf {
			return true
		}
	}
	return false
}

// maxMCPServerNameRunes is the server name's documented "1-255 characters"
// (checked against anthropic-sdk-go v1.70.1 — betaagent.go
// BetaManagedAgentsURLMCPServerParams.Name), refused past it on agent create
// in capRunes' words (2026-10-22 mcp-name-ceiling `server256.agent.create`;
// #980). The other routes are not recorded for it, so each answers as it was
// recorded answering a custom tool name's length (2026-10-24
// tool-name-page-tokens idx 9, 10, 13; #987): agent update in the create
// words, bare, and the two session routes in capOverrideRunes' words under
// their own path. Like the
// agent's other string bounds it binds what a request supplies, never a
// stored spec.
const maxMCPServerNameRunes = 255

// The reference's documented agent caps (the SDK's create/update params,
// checked against anthropic-sdk-go v1.70.1 — betaagent.go
// BetaAgentNewParams.Tools and BetaAgentNewParams.MCPServers and
// BetaAgentUpdateParams.Tools and BetaAgentUpdateParams.MCPServers): at most
// 128 tools and 20 MCP servers. Its exact reject statuses
// and messages are unobserved, so the messages here are ours, and 128 counts
// entries of tools[] — both recorded in docs/DIVERGENCES.md (#66).
const (
	maxAgentTools      = 128
	maxAgentMCPServers = 20
)

// The agent create and update params' string bounds, which live in the spec's
// maxLength and nowhere in the generated Go doc comments (checked against
// anthropic-sdk-go v1.70.1 — spec
// components.schemas.BetaManagedAgentsCreateAgentParams.properties and checked
// against anthropic-sdk-go v1.70.1 — spec
// components.schemas.BetaManagedAgentsUpdateAgentParams.properties). They bind
// the value a request supplies and never a stored one, because the spec puts
// them on the request params: an agent stored over one before #665 enforced it
// keeps resolving — at session create, in a roster, at a deployment fire,
// under a session patch — and an update that does not resend the field lands.
// Counted in runes. Recorded 2026-09-02 for system on agent create: 100,001
// ASCII characters refused with 400 invalid_request_error, 100,000 "é" (200,000
// bytes) accepted, which rules out bytes. Code points rather than UTF-16 units
// is the session override's recorded unit, assumed here; update, name and
// description were never probed (#665). capRunes answers in the reference's
// generic maxLength sentence, recorded for system on agent create and for a
// vault credential's auth.secret_name (#540).
const (
	maxAgentNameRunes        = 256
	maxAgentDescriptionRunes = 2048
	maxAgentSystemRunes      = 100_000
)

// capRunes refuses a request-supplied string of more than limit code points,
// in the reference's words (2026-09-02 batch2 `agent.create.system-100001-ascii`,
// #540). path is the field's bare path on create and update alike: the
// reference's update route was recorded giving this sentence without its
// "agent." (2026-10-24 tool-name-page-tokens idx 9; #987).
func capRunes(path, val string, limit int) error {
	if utf8.RuneCountInString(val) > limit {
		return errInvalid("%s: maximum string length is %d", path, limit)
	}
	return nil
}

// capOverrideRunes is capRunes in the words of the reference's session
// override validator, which are not agent create's (2026-09-02 batch2
// `session.create.overrides.system-100001-ascii`; #540).
func capOverrideRunes(path, val string, limit int) error {
	if utf8.RuneCountInString(val) > limit {
		return errInvalid("%s: must be at most %d characters", path, limit)
	}
	return nil
}

// validateAgentSpec enforces the caps and cross-checks that need the whole
// spec rather than one entry: the tools and mcp_servers caps, server-name
// uniqueness, every server referenced by an mcp_toolset, and tool names
// unique once the agent_toolset expands — a duplicate would otherwise reach
// the Messages API, which 400s it on every turn of the agent. Runs on the
// resulting spec — the create body, or the update merge — which is exactly
// the reference's update wording ("the agent's resulting tools"). Entry
// shapes were already checked one-by-one (parseTools, parseMCPServers).
func validateAgentSpec(spec agentSpec) error {
	return checkAgentSpec(spec, true, true)
}

// validatePatchedSessionAgent is validateAgentSpec for what a session update
// leaves behind. The two halves of the MCP pairing bind it differently:
//   - A declared server that no mcp_toolset references is allowed. The SDK
//     states that rule on agent create and update and not on this route's
//     params, and the reference took such a patch (2026-10-31-mcp-listing
//     `null-retry.attempt.1.tools.update`; #1018). The server stays declared,
//     so discovery still dials it, and it offers no tools, because tools come
//     from the toolsets.
//   - A toolset the patch sends must name a declared server, because the SDK
//     states that rule on the toolset param this route's tools embed (checked
//     against anthropic-sdk-go v1.70.1 — betaagent.go
//     BetaManagedAgentsMCPToolsetParams.MCPServerName). A patch that sends
//     mcp_servers alone may leave a stored toolset naming no server, as the
//     reference did (2026-11-07-empty-tools-followup
//     `control.clear-mcp-servers`; #1028). Nothing dials a server no spec
//     declares, so that toolset has no listing, and the brain offers no tools
//     from it.
func validatePatchedSessionAgent(spec agentSpec, toolsSent bool) error {
	return checkAgentSpec(spec, toolsSent, false)
}

// checkAgentSpec holds spec to the dangling-toolset rung when toolsetsNamed is
// true, and to the unreferenced-server rung when serversReferenced is true.
func checkAgentSpec(spec agentSpec, toolsetsNamed, serversReferenced bool) error {
	if len(spec.Tools) > maxAgentTools {
		return errInvalid("tools lists at most %d entries", maxAgentTools)
	}
	if len(spec.MCPServers) > maxAgentMCPServers {
		return errInvalid("mcp_servers lists at most %d entries", maxAgentMCPServers)
	}
	serverNames := make([]string, 0, len(spec.MCPServers))
	seen := map[string]bool{}
	for _, item := range spec.MCPServers {
		var probe struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(item, &probe); err != nil {
			return errInvalid("mcp_servers entries must be objects")
		}
		if seen[probe.Name] {
			return errInvalid("mcp_servers names must be unique: %q appears twice", probe.Name)
		}
		seen[probe.Name] = true
		serverNames = append(serverNames, probe.Name)
	}
	toolNames := map[string]bool{}
	referenced := map[string]bool{}
	for _, item := range spec.Tools {
		var probe struct {
			Type          string `json:"type"`
			Name          string `json:"name"`
			MCPServerName string `json:"mcp_server_name"`
		}
		if err := json.Unmarshal(item, &probe); err != nil {
			return errInvalid("tools entries must be objects")
		}
		names := []string{probe.Name}
		switch probe.Type {
		case "mcp_toolset":
			// The server's tools materialize at run time; nothing to name here.
			// The guide rejects both halves of the pairing in an agent definition
			// — "every `mcp_toolset` must reference a declared server" as well as
			// the unreferenced-server direction checked below — so a toolset
			// naming a server this spec does not declare is a 400 rather than a
			// toolset the brain would have no server to expand. A session update
			// is held to it only for the toolsets it sends
			// (validatePatchedSessionAgent).
			if toolsetsNamed && !seen[probe.MCPServerName] {
				return errInvalid("mcp_toolset references mcp_server %q, which is not declared in mcp_servers",
					probe.MCPServerName)
			}
			// Re-check the entry's shape here and not only in parseTools, so
			// that a *stored* entry is held to it too. The agent_toolset arm
			// below gets that for free — toolset.Policies re-runs the same
			// unknown-key walk on every resolve — and without the same rung an
			// mcp_toolset written before this validation existed would keep
			// resolving a misspelled permission_polciy to the toolset default,
			// which is the fail-open (#26) this slice closes for the one kind
			// whose default is to stop and ask a human.
			if err := toolset.ValidateMCPToolset(item); err != nil {
				return errInvalid("%s", err)
			}
			referenced[probe.MCPServerName] = true
			continue
		case "agent_toolset_20260401":
			// The names the toolset actually enables, not the static list — a
			// custom tool may shadow a built-in the config turned off.
			policies, err := toolset.Policies(item)
			if err != nil {
				return errInvalid("%s", err)
			}
			names = names[:0]
			for name := range policies {
				names = append(names, name)
			}
		}
		for _, name := range names {
			if toolNames[name] {
				return errInvalid("tool name %q appears more than once across toolsets", name)
			}
			toolNames[name] = true
		}
	}
	if !serversReferenced {
		return nil
	}
	for _, name := range serverNames {
		if !referenced[name] {
			return errInvalid("mcp_servers entry %q is not referenced by any mcp_toolset in tools", name)
		}
	}
	return nil
}

// maxSkillsPerSession is the reference's published cap, counted across every
// agent. It binds per agent spec — base spec and session override alike, and
// each roster member's on its own. A coordinator session materializes the
// union of those specs' skills into its one sandbox (plan 35 decision 11) and
// re-counts nothing, so a full roster can put more than the cap in one
// sandbox: the cross-agent count the reference's wording implies has no home
// here yet.
const maxSkillsPerSession = 500

// parseSkills validates skills[]: {type:"anthropic"|"custom", skill_id,
// version?}. The response-side skill carries a required version, and the
// reference defaults an omitted one to the latest — we normalize to the
// literal "latest"; resolution happens at use time (materialization,
// injection), never at create.
func parseSkills(raw json.RawMessage) ([]json.RawMessage, error) {
	items, err := rawList(raw, "skills")
	if err != nil {
		return nil, err
	}
	if len(items) > maxSkillsPerSession {
		return nil, errInvalid("skills lists at most %d entries per session", maxSkillsPerSession)
	}
	for i, item := range items {
		var probe struct {
			Type    string `json:"type"`
			SkillID string `json:"skill_id"`
			Version string `json:"version"`
		}
		if err := json.Unmarshal(item, &probe); err != nil {
			return nil, errInvalid("skills entries must be objects")
		}
		if (probe.Type != "anthropic" && probe.Type != "custom") || probe.SkillID == "" {
			return nil, errInvalid(`skills entries require type "anthropic" or "custom" and skill_id`)
		}
		if probe.Version == "" {
			probe.Version = skills.LatestAlias
		}
		normalized, err := json.Marshal(map[string]string{
			"type": probe.Type, "skill_id": probe.SkillID, "version": probe.Version,
		})
		if err != nil {
			return nil, err
		}
		items[i] = normalized
	}
	return items, nil
}

// utc normalizes a nullable timestamp for rendering: the wire carries UTC
// ("Z"), never a server-local offset.
func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// agentSpec is the stored (and rendered) agent configuration — the domain
// wire shape (always-present fields, raw collection entries).
type agentSpec = domain.AgentSpec
