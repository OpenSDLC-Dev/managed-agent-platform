package toolset

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/unknownkey"
)

// The permission policy each toolset kind resolves to when an entry sets none.
// Both are documented rather than inferred: "Each toolset kind has its own
// default: the agent toolset defaults to `always_allow`, and MCP toolsets
// default to `always_ask`", and, for the built-in kind again, "`default_config`
// is optional. If you omit it, the agent toolset is enabled with the default
// permission policy, `always_allow`" (the reference's permission-policies
// guide). MCP asks by default so that a tool newly appearing on someone else's
// server cannot execute without approval.
const (
	DefaultAgentToolsetPolicy = domain.PolicyAlwaysAllow
	DefaultMCPToolsetPolicy   = domain.PolicyAlwaysAsk
)

// The two tool types that share the default_config / configs shape. They name
// themselves in every error this package raises, so a client reading a 400
// knows which entry of tools[] to fix.
const (
	agentToolsetType = "agent_toolset_20260401"
	mcpToolsetType   = "mcp_toolset"
)

// definitions are the eight built-in tools in the order the reference lists
// them, each already in the Messages-API tool shape the provider request
// carries (name / description / input_schema). The six sandbox tools' schemas
// are the wire's, field for field — the SDK's six Input types (checked against
// anthropic-sdk-go v1.70.1 — betaagent.go
// BetaManagedAgentsAgentToolset20260401BashInput and
// BetaManagedAgentsAgentToolset20260401ReadInput and
// BetaManagedAgentsAgentToolset20260401WriteInput and
// BetaManagedAgentsAgentToolset20260401EditInput and
// BetaManagedAgentsAgentToolset20260401GlobInput and
// BetaManagedAgentsAgentToolset20260401GrepInput) are what the model's tool
// calls are validated against on the other side, so a property this platform
// invents is a property no reference client would send. What the reference
// itself hands the model differs from these six in places, as a 2026-09-02
// recording showed. Two of its keywords are adopted (#822, an owner decision):
// all six are closed with additionalProperties:false, and edit's old_string
// carries minLength:1, the floor the edit tool already holds (file.go). grep
// went further and took the recorded schema and tool description whole
// (#827). The rest stays the SDK's, and docs/DIVERGENCES.md says why. A
// closed schema is also enforced: Runner refuses any property its tool's
// schema does not declare (toolset.go unknownProperties). The two web tools
// have no such Input types (see their own comment below).
var definitions = []toolDef{
	{
		name: "bash",
		// The redirection sentence is ours, and it is behavioural rather than
		// cosmetic: a backgrounded process inherits the call's output stream and
		// holds it open after the command itself has exited, so an unredirected
		// straggler costs about two seconds per call while the daemon force-closes
		// it. Telling the model up front is cheaper than paying it every call.
		description: "Run a bash command in a persistent shell. State (cwd, env vars) persists across calls. " +
			"Redirect the output of any process you background (`cmd > /tmp/out 2>&1 &`): a straggler still " +
			"holding this call's output stream open delays the result.",
		props: map[string]any{
			"command":    prop("string", "The command to run."),
			"restart":    prop("boolean", "Restart the persistent shell before running."),
			"timeout_ms": prop("integer", "Per-call timeout in milliseconds."),
		},
		closed: true,
	},
	{
		name:        "read",
		description: "Read a UTF-8 text file. Relative paths resolve against the workdir. Cloud and the built-in worker add a line number and tab for display.",
		props: map[string]any{
			"file_path": prop("string", "Path of the file to read."),
			"view_range": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "integer"},
				"description": "[start_line, end_line] 1-indexed inclusive. end_line of 0 or less means to end of file.",
			},
		},
		required: []string{"file_path"},
		closed:   true,
	},
	{
		name:        "write",
		description: "Write a UTF-8 text file, creating parent directories as needed. Relative paths resolve against the workdir.",
		props: map[string]any{
			"file_path": prop("string", "Path of the file to write."),
			"content":   prop("string", "Full file contents to write."),
		},
		required: []string{"file_path", "content"},
		closed:   true,
	},
	{
		name:        "edit",
		description: "Replace a unique occurrence of old_string with new_string in a file (set replace_all to replace every occurrence).",
		props: map[string]any{
			"file_path":   prop("string", "Path of the file to edit."),
			"old_string":  map[string]any{"type": "string", "minLength": 1, "description": "Substring to find and replace."},
			"new_string":  prop("string", "Replacement text."),
			"replace_all": prop("boolean", "Replace every occurrence instead of requiring a unique match."),
		},
		required: []string{"file_path", "old_string", "new_string"},
		closed:   true,
	},
	{
		name:        "glob",
		description: "List paths matching a glob pattern (e.g. **/*.go), newest first.",
		props: map[string]any{
			"pattern": prop("string", "Glob pattern, e.g. **/*.go (** matches any depth)."),
			"path":    prop("string", "Directory to search in. Defaults to the workdir."),
		},
		required: []string{"pattern"},
		closed:   true,
	},
	// grep's schema is the recorded reference's, property for property and
	// description for description (#827, an owner decision): the SDK's Input
	// type has pattern and path alone, and the echo has twelve more. The
	// descriptions name ripgrep's flags because the reference runs ripgrep,
	// and so does grep.go, which hands each property to rg as the flag its
	// description names. type's mentions an `include` property the schema
	// does not have; it is kept as recorded, and a model that sends one is
	// refused with the list of the properties grep does take
	// (unknownProperties). Unlike the other five, grep's tool description is
	// the reference's too (grepDescription), now that grep is ripgrep.
	{
		name:        "grep",
		description: grepDescription,
		props: map[string]any{
			"pattern": prop("string", "The regular expression pattern to search for in file contents"),
			"path":    prop("string", "File or directory to search in (rg PATH). Defaults to current working directory."),
			"type": prop("string", "File type to search (rg --type). Common types: js, py, rust, go, java, etc. "+
				"More efficient than include for standard file types."),
			"glob": prop("string", `Glob pattern to filter files (e.g. "*.js", "*.{ts,tsx}") - maps to rg --glob`),
			"output_mode": map[string]any{
				"type": "string",
				"enum": []string{grepContent, grepFiles, grepCount},
				"description": `Output mode: "content" shows matching lines (supports -A/-B/-C context, -n line numbers, ` +
					`head_limit), "files_with_matches" shows file paths (supports head_limit), "count" shows match ` +
					`counts (supports head_limit). Defaults to "files_with_matches".`,
			},
			"-n": prop("boolean", `Show line numbers in output (rg -n). Requires output_mode: "content", ignored otherwise. `+
				`Defaults to true.`),
			"-A":      prop("number", `Number of lines to show after each match (rg -A). Requires output_mode: "content", ignored otherwise.`),
			"-B":      prop("number", `Number of lines to show before each match (rg -B). Requires output_mode: "content", ignored otherwise.`),
			"-C":      prop("number", "Alias for context."),
			"context": prop("number", `Number of lines to show before and after each match (rg -C). Requires output_mode: "content", ignored otherwise.`),
			"-i":      prop("boolean", "Case insensitive search (rg -i)"),
			"head_limit": prop("number", `Limit output to first N lines/entries, equivalent to "| head -N". Works across all `+
				`output modes: content (limits output lines), files_with_matches (limits file paths), count (limits count `+
				`entries). Defaults to 0 (unlimited).`),
			"offset": prop("number", `Skip first N lines/entries before applying head_limit, equivalent to "| tail -n +N | `+
				`head -N". Works across all output modes. Defaults to 0.`),
			"multiline": prop("boolean", "Enable multiline mode where . matches newlines and patterns can span lines "+
				"(rg -U --multiline-dotall). Default: false."),
		},
		required: []string{"pattern"},
		closed:   true,
	},
	// The two web tools execute in the executor's own process, not the sandbox
	// (docs/plan/15_web-tools.md) — web:true is what routes their work to the
	// web_exec item and keeps their names out of every sandbox-tool scan.
	// Unlike the six above, the wire carries no Input type for them (the
	// official client toolset implements only the six); these definitions are
	// the reference's as a 2026-09-02 recording echoed them — schemas keyword
	// for keyword, format, minLength and additionalProperties included, and
	// descriptions word for word (webdescriptions.go). docs/DIVERGENCES.md
	// weighs the recording.
	{
		name:        "web_fetch",
		description: webFetchDescription,
		props: map[string]any{
			"url": map[string]any{"type": "string", "format": "uri", "description": "The URL to fetch content from"},
		},
		required: []string{"url"},
		closed:   true,
		web:      true,
	},
	{
		name:     "web_search",
		describe: webSearchDescription,
		props: map[string]any{
			"query": map[string]any{"type": "string", "minLength": WebSearchMinQueryLength, "description": "The search query to use"},
		},
		required: []string{"query"},
		closed:   true,
		web:      true,
	},
}

// grepDescription is grep's: the reference's, as the 2026-09-02 recording
// echoed it. #822 kept all six sandbox descriptions ours; grep's is replaced
// (#827) because the reference's describes ripgrep, which grep now is. One
// reading the echo leaves open is settled: its
// regex examples carry one backslash each — "function\s+\w+", not
// "function\\s+\\w+". The echo spells two, in prose whose quotes it
// unescaped, which is the JSON spelling of one; Claude Code's GrepTool, whose
// text this is word for word, carries one; and only one makes the examples
// regexes that mean what they say (docs/DIVERGENCES.md, the INFERRED grep
// entry). Trailing whitespace the echo cannot show is left off, as
// webFetchDescription's is.
const grepDescription = "A powerful search tool built on ripgrep\n\n" +
	"  Usage:\n" +
	"  - ALWAYS use grep for search tasks. NEVER invoke `grep` or `rg` as a bash command. The grep tool has been optimized for correct permissions and access.\n" +
	"  - Supports full regex syntax (e.g., \"log.*Error\", \"function\\s+\\w+\")\n" +
	"  - Filter files with glob parameter (e.g., \"*.js\", \"**/*.tsx\") or type parameter (e.g., \"js\", \"py\", \"rust\")\n" +
	"  - Output modes: \"content\" shows matching lines, \"files_with_matches\" shows only file paths (default), \"count\" shows match counts\n" +
	"  - Use bash tool for open-ended searches requiring multiple rounds\n" +
	"  - Pattern syntax: Uses ripgrep (not grep) - literal braces need escaping (use `interface\\{\\}` to find `interface{}` in Go code)\n" +
	"  - Multiline matching: By default patterns match within single lines only. For cross-line patterns like `struct \\{[\\s\\S]*?field`, use `multiline: true`"

// WebSearchMinQueryLength is web_search's minLength on query, as the reference
// was recorded handing it to the model (#682). The executor's input check holds
// the same floor, counted as minLength counts: code points, untrimmed.
const WebSearchMinQueryLength = 2

// IsWebTool reports whether name is a built-in tool that executes in the
// executor's process rather than the sandbox. The executor's sandbox scan, the
// BYOC worker's, and the queue-kind decisions all consult this one predicate,
// so the split cannot drift between them.
func IsWebTool(name string) bool {
	for _, d := range definitions {
		if d.name == name {
			return d.web
		}
	}
	return false
}

// SandboxToolNames lists the built-ins that depend on the session workspace.
func SandboxToolNames() []string {
	var names []string
	for _, d := range definitions {
		if !d.web {
			names = append(names, d.name)
		}
	}
	return names
}

type toolDef struct {
	name        string
	description string
	props       map[string]any
	required    []string
	// describe, when set, renders the description per request in place of
	// description: web_search's carries the day's date.
	describe func(now time.Time) string
	// closed renders additionalProperties:false on the schema.
	closed bool
	// web marks a tool that executes in the executor's process (web_exec
	// work), never in the sandbox.
	web bool
}

func prop(typ, description string) map[string]any {
	return map[string]any{"type": typ, "description": description}
}

// marshal renders the definition as the provider request's tool shape, for a
// request made at now.
func (d toolDef) marshal(now time.Time) (json.RawMessage, error) {
	schema := map[string]any{"type": "object", "properties": d.props}
	if len(d.required) > 0 {
		schema["required"] = d.required
	}
	if d.closed {
		schema["additionalProperties"] = false
	}
	description := d.description
	if d.describe != nil {
		description = d.describe(now)
	}
	return json.Marshal(map[string]any{
		"name": d.name, "description": description, "input_schema": schema,
	})
}

// entry is an agent's agent_toolset_20260401 tool, as stored on the resolved
// agent. Every field is optional here though the reference renders them on every
// resolved agent: this platform stores the client's tools verbatim, so a bare
// entry is what a bare entry arrives as. Omitted enabled means the reference's
// resolved default — the toolset is on; omitted permission_policy means
// DefaultAgentToolsetPolicy.
type entry struct {
	DefaultConfig *struct {
		Enabled          *bool         `json:"enabled"`
		PermissionPolicy *policyConfig `json:"permission_policy"`
	} `json:"default_config"`
	Configs []struct {
		Name             string          `json:"name"`
		AllowedDomains   json.RawMessage `json:"allowed_domains"`
		BlockedDomains   json.RawMessage `json:"blocked_domains"`
		MaxContentTokens json.RawMessage `json:"max_content_tokens"`
		UserLocation     json.RawMessage `json:"user_location"`
		Enabled          *bool           `json:"enabled"`
		PermissionPolicy *policyConfig   `json:"permission_policy"`
	} `json:"configs"`
}

// policyConfig is the wire's {"type":…} permission_policy object.
type policyConfig struct {
	Type string `json:"type"`
}

// resolved pairs an enabled built-in tool's definition with its resolved
// permission policy.
type resolved struct {
	def    toolDef
	policy domain.PermissionPolicyType
	web    WebOptions
}

// resolveToolset applies an agent_toolset_20260401 entry's default_config and
// per-tool configs onto the built-in definitions, returning the enabled tools in
// the wire's order with each tool's resolved enable state dropped and its policy
// kept. Enable and policy resolve independently: a per-tool config overrides
// default_config, which overrides the toolset default (on / DefaultAgentToolsetPolicy).
func resolveToolset(raw json.RawMessage) ([]resolved, error) {
	var e entry
	if err := json.Unmarshal(raw, &e); err != nil {
		return nil, fmt.Errorf("%s: %w", agentToolsetType, err)
	}
	if err := rejectUnknownToolsetKeys(agentToolsetType, raw); err != nil {
		return nil, err
	}

	enabled := true
	var defaultPolicy *policyConfig
	if e.DefaultConfig != nil {
		if e.DefaultConfig.Enabled != nil {
			enabled = *e.DefaultConfig.Enabled
		}
		defaultPolicy = e.DefaultConfig.PermissionPolicy
	}

	type override struct {
		enabled *bool
		policy  *policyConfig
		web     WebOptions
	}
	overrides := make(map[string]override, len(e.Configs))
	for i, c := range e.Configs {
		o := overrides[c.Name]
		// Validate each list before decoding it into memory. Fields on separate
		// entries for one tool merge just like enabled and permission_policy.
		if v, set := present(c.AllowedDomains); set {
			if err := json.Unmarshal(v, &o.web.AllowedDomains); err != nil {
				return nil, err
			}
		}
		if v, set := present(c.BlockedDomains); set {
			if err := json.Unmarshal(v, &o.web.BlockedDomains); err != nil {
				return nil, err
			}
		}
		if v, set := present(c.MaxContentTokens); set {
			if err := json.Unmarshal(v, &o.web.MaxContentTokens); err != nil {
				return nil, err
			}
		}
		if v, set := present(c.UserLocation); set {
			// A later location replaces the entire object, including an omitted country.
			var loc struct {
				Country string `json:"country"`
			}
			if err := json.Unmarshal(v, &loc); err != nil {
				return nil, err
			}
			o.web.Country = loc.Country
		}
		if len(o.web.AllowedDomains) > 0 && len(o.web.BlockedDomains) > 0 {
			return nil, webDomainConflict(i, c.Name)
		}
		if c.Enabled != nil {
			o.enabled = c.Enabled
		}
		if c.PermissionPolicy != nil {
			o.policy = c.PermissionPolicy
		}
		overrides[c.Name] = o
	}

	var out []resolved
	for _, d := range definitions {
		o := overrides[d.name]
		on := enabled
		if o.enabled != nil {
			on = *o.enabled
		}
		if !on {
			continue
		}
		// Resolve and validate the policy only for tools that are actually
		// enabled: a per-tool config's policy overrides default_config's, which
		// overrides DefaultAgentToolsetPolicy. An unevaluable policy is a hard
		// error, but only when a live tool would carry it — a malformed policy
		// on a disabled or overridden-away tool has no effect and is ignored.
		pc := defaultPolicy
		if o.policy != nil {
			pc = o.policy
		}
		policy := DefaultAgentToolsetPolicy
		if pc != nil {
			p, err := policyType(agentToolsetType, pc.Type)
			if err != nil {
				return nil, err
			}
			policy = p
		}
		out = append(out, resolved{def: d, policy: policy, web: o.web})
	}
	return out, nil
}

// Check built-in fields before a map or JSONB can collapse duplicate names.
// The typed decode has already validated the JSON and the object shapes.
// MCP has separate rules for repeated members.
func configObject(kind, path string, raw json.RawMessage) (map[string]json.RawMessage, error) {
	if kind != agentToolsetType || len(raw) == 0 {
		obj, _ := jsonObject(raw)
		return obj, nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return nil, err // null
	}
	obj := make(map[string]json.RawMessage)
	for d.More() {
		tok, err := d.Token()
		if err != nil {
			return nil, err
		}
		key := tok.(string)
		if _, duplicate := obj[key]; duplicate {
			if path == "" {
				return nil, fmt.Errorf("%s: duplicate field %q", kind, key)
			}
			return nil, fmt.Errorf("%s: duplicate field %q in %s", kind, key, path)
		}
		var value json.RawMessage
		if err := d.Decode(&value); err != nil {
			return nil, err
		}
		obj[key] = value
	}
	return obj, nil
}

// rejectUnknownToolsetKeys fails on any key outside the pinned toolset wire
// schema — at the toolset object and every nested default_config, configs[]
// entry, and permission_policy. kind names the entry's type in the error and
// selects the keys the toolset object itself accepts, the one place the two
// kinds differ: an mcp_toolset carries mcp_server_name where an
// agent_toolset_20260401 carries nothing extra.
// encoding/json silently drops unknown object keys,
// so without this a misspelled permission_policy (the issue's permission_polciy) is
// discarded, PermissionPolicy stays nil, and the tool resolves to the always_allow
// default rather than the intended gate — a fail-open at the human-in-the-loop
// boundary (issue #26). It is eager, not lazy like policyType: a malformed stored
// object is the defect, so a typo on a disabled tool — a latent fail-open that
// activates when the tool is enabled — is rejected too. Errors name the field's
// path so a client can find the typo.
//
// The accepted keys are those of the SDK's request (*Params) types:
// type/configs/default_config on the toolset, enabled/permission_policy on its
// default_config, name/type/enabled/permission_policy on the eight per-tool
// variants of the union, and type only on the always_allow/always_ask policy
// params, checked against anthropic-sdk-go v1.70.1 — betaagent.go
// BetaManagedAgentsAgentToolset20260401Params and
// BetaManagedAgentsAgentToolsetDefaultConfigParams and
// BetaManagedAgentsAgentToolConfigParamsUnion and
// BetaManagedAgentsAlwaysAllowPolicyParam and
// BetaManagedAgentsAlwaysAskPolicyParam. The two web variants carry
// allowed_domains / blocked_domains and max_content_tokens / user_location as
// well. Check those fields against the selected tool, including disabled entries.
func rejectUnknownToolsetKeys(kind string, raw json.RawMessage) error {
	top, err := configObject(kind, "", raw)
	if err != nil {
		return err
	}
	allowed := []string{"type", "configs", "default_config"}
	if kind == mcpToolsetType {
		allowed = append(allowed, "mcp_server_name")
	}
	if err := rejectKeysOutside(kind, top, "", allowed...); err != nil {
		return err
	}
	if err := rejectConfigKeys(kind, top["default_config"], -1); err != nil {
		return err
	}
	for i, item := range jsonArray(top["configs"]) {
		if err := rejectConfigKeys(kind, item, i); err != nil {
			return err
		}
	}
	return nil
}

// ErrUnknownConfigField identifies an unsupported option inside a tool configuration.
var ErrUnknownConfigField = errors.New("unknown field")

// A negative index selects default_config. Only configs[] admit name,
// and only built-in configs admit the matching type discriminator.
func rejectConfigKeys(kind string, raw json.RawMessage, index int) error {
	path := "default_config"
	perTool := index >= 0
	if perTool {
		path = fmt.Sprintf("configs[%d]", index)
	}
	obj, err := configObject(kind, path, raw)
	if err != nil || obj == nil {
		return err
	}
	allowed := []string{"enabled", "permission_policy"}
	builtinTool := perTool && kind == agentToolsetType
	if perTool {
		allowed = append(allowed, "name")
	}
	if builtinTool {
		allowed = append(allowed, "type")
	}
	// Visit optional fields in byte order so an unknown key cannot
	// mask a more specific error on an earlier web option.
	var name string
	var named bool
	if builtinTool {
		name, named = builtinName(obj["name"])
	}
	for {
		k, extra := unknownkey.Least(obj, allowed...)
		if !extra {
			break
		}
		ours := fmt.Errorf("%s: %w %q in %s", kind, ErrUnknownConfigField, k, path)
		if slices.Contains(webToolFields[name], k) {
			if _, set := present(obj[k]); set {
				if err := webOptionError(obj, index, name, k, ours); err != nil {
					return err
				}
			}
			allowed = append(allowed, k)
			continue
		}
		if !named {
			return ours
		}
		// 2026-09-02 batch2 agent.create.config-unknown-key (#540).
		return &ConfigError{Path: path + "." + k,
			Reason: fmt.Sprintf("Extra inputs are not permitted for name %q", name), msg: ours.Error()}
	}
	if builtinTool {
		if err := checkToolType(kind, obj, path); err != nil {
			return err
		}
	}
	path += ".permission_policy"
	pp, err := configObject(kind, path, obj["permission_policy"])
	if err != nil {
		return err
	}
	return rejectKeysOutside(kind, pp, path, "type")
}

// checkToolType requires a built-in configs[] entry's discriminator to name the
// tool the entry configures. The union tags each variant with one constant for
// both name and type, so an entry whose two disagree names two variants at once
// and there is no way to tell which the client meant: rejecting it beats
// silently configuring whichever key this platform happens to read. The
// reference refuses both recorded cases — a type with no name, and a type
// disagreeing with a built-in name — and those two are answered in its words
// (2026-09-02 batch2 `agent.create.config-type-only` and
// `agent.create.config-name-type-mismatch`, #540); a null or non-string name,
// and a type beside a name that selects no variant, keep this platform's. An
// absent type is fine, the request marking it omitzero. Both are read as
// *string because encoding/json accepts a JSON null into a plain string as its
// zero value, and {"name":null,"type":""} would otherwise pass as two equal
// empty strings.
func checkToolType(kind string, obj map[string]json.RawMessage, path string) error {
	raw, ok := obj["type"]
	if !ok {
		return nil
	}
	var typ *string
	if err := json.Unmarshal(raw, &typ); err != nil || typ == nil {
		return fmt.Errorf("%s: %s.type must be a string", kind, path)
	}
	rawName, hasName := obj["name"]
	var name *string
	if err := json.Unmarshal(rawName, &name); err != nil || name == nil {
		ours := fmt.Errorf("%s: %s.type needs a string name to equal", kind, path)
		if _, builtin := builtinName(raw); !hasName && builtin {
			return &ConfigError{Path: path + ".name",
				Reason: fmt.Sprintf("must be %q on a config of type %q", *typ, *typ), msg: ours.Error()}
		}
		return ours
	}
	if *typ != *name {
		ours := fmt.Errorf("%s: %s.type is %q but must equal name %q", kind, path, *typ, *name)
		if _, builtin := builtinName(rawName); builtin {
			return &ConfigError{Path: path + ".type",
				Reason: fmt.Sprintf("%q does not match name %q", *typ, *name), msg: ours.Error()}
		}
		return ours
	}
	return nil
}

// ConfigError keeps the local Error text for session overrides. Agent
// routes use AgentMessage for the recorded field path and reason.
type ConfigError struct {
	Path, Reason string
	msg          string
	stage        configStage
}

func (e *ConfigError) Error() string { return e.msg }

type configStage uint8

const (
	configParse configStage = iota
	configSchema
	configDomain
)

// AgentMessage renders the observed paths for agent create and update.
// Domain entry validation omits the update prefix even on an agent patch.
func (e *ConfigError) AgentMessage(prefix string, index int) string {
	switch e.stage {
	case configParse:
		return fmt.Sprintf("Failed to parse request: %stools[%d].%s: %s", prefix, index, e.Path, e.Reason)
	case configDomain:
		prefix = ""
	}
	return fmt.Sprintf("%stools.%d.%s.%s: %s", prefix, index, agentToolsetType, e.Path, e.Reason)
}

// builtinName reports the tool a raw name or type value selects: a string
// naming one of the eight built-ins.
func builtinName(raw json.RawMessage) (string, bool) {
	var name string
	if json.Unmarshal(raw, &name) != nil {
		return "", false
	}
	return name, slices.ContainsFunc(definitions, func(d toolDef) bool { return d.name == name })
}

// webToolFields are the config fields the SDK gave each web tool (checked
// against anthropic-sdk-go v1.70.1 — betaagent.go
// BetaManagedAgentsWebFetchToolConfigParams and
// BetaManagedAgentsWebSearchToolConfigParams). Null means unset, as on
// 2026-09-12/batch1.json [68,77,81]. Only search accepts paths in its domain lists.
var webToolFields = map[string][]string{
	"web_fetch":  {"allowed_domains", "blocked_domains", "max_content_tokens"},
	"web_search": {"allowed_domains", "blocked_domains", "user_location"},
}

// rejectKeysOutside fails on the first key of obj not in allowed, naming its path
// (the toolset object itself for the empty path).
func rejectKeysOutside(kind string, obj map[string]json.RawMessage, path string, allowed ...string) error {
	k, ok := unknownkey.Least(obj, allowed...)
	switch {
	case !ok:
		return nil
	case path == "":
		return fmt.Errorf("%s: unknown field %q", kind, k)
	default:
		return fmt.Errorf("%s: unknown field %q in %s", kind, k, path)
	}
}

// jsonObject decodes raw as a JSON object, reporting false for null, a non-object,
// or absent input — the cases resolveToolset's typed unmarshal has already accepted
// or rejected, so they carry no unknown-key check of their own.
func jsonObject(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

// jsonArray decodes raw as a JSON array, returning nil for null / non-array /
// absent input (again already handled by the typed unmarshal).
func jsonArray(raw json.RawMessage) []json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var a []json.RawMessage
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil
	}
	return a
}

// policyType validates a permission_policy's type against the wire enum. An
// unknown value (including empty) is a rejection, never a silent default: a
// policy this platform cannot evaluate must not resolve to "run it anyway".
func policyType(kind, s string) (domain.PermissionPolicyType, error) {
	switch p := domain.PermissionPolicyType(s); p {
	case domain.PolicyAlwaysAllow, domain.PolicyAlwaysAsk:
		return p, nil
	default:
		return "", fmt.Errorf("%s: unknown permission_policy type %q", kind, s)
	}
}

// Validate checks that an agent_toolset_20260401 entry resolves — its enable
// flags and the permission policies of its enabled tools are well-formed. It is
// the create-time counterpart to Tools/Policies: an entry that fails here would
// otherwise be stored on the agent and wedge every turn when the brain resolves
// it, so the API validates at agent creation to make a malformed toolset a 400
// instead.
func Validate(raw json.RawMessage) error {
	_, err := resolveToolset(raw)
	return err
}

// Tools returns the model-facing definitions of the built-in tools an
// agent_toolset_20260401 entry enables, in the wire's order, for a request made
// at now. now matters to one definition: web_search's description carries the
// day's date, so the brain builds them per request rather than once.
func Tools(raw json.RawMessage, now time.Time) ([]json.RawMessage, error) {
	bs, err := Resolve(raw, now)
	if err != nil {
		return nil, err
	}
	var out []json.RawMessage
	for _, b := range bs {
		out = append(out, b.Definition)
	}
	return out, nil
}

// Builtin is one built-in tool an agent_toolset_20260401 entry enables: its
// name, its model-facing definition, and its resolved permission policy.
type Builtin struct {
	Name       string
	Definition json.RawMessage
	Policy     domain.PermissionPolicyType
}

// Resolve is Tools and Policies in one pass over the entry, for a caller that
// needs both: the enabled built-ins in the wire's order, each rendered for a
// request made at now.
func Resolve(raw json.RawMessage, now time.Time) ([]Builtin, error) {
	rs, err := resolveToolset(raw)
	if err != nil {
		return nil, err
	}
	out := make([]Builtin, 0, len(rs))
	for _, r := range rs {
		def, err := r.def.marshal(now)
		if err != nil {
			return nil, err
		}
		out = append(out, Builtin{Name: r.def.name, Definition: def, Policy: r.policy})
	}
	return out, nil
}

// Policies resolves the permission policy of every built-in tool an
// agent_toolset_20260401 entry enables, keyed by tool name. It mirrors Tools'
// enable resolution, so disabled tools are absent; the brain reads it to stamp
// evaluated_permission on each tool_use and to decide whether a turn's calls
// suspend for human confirmation.
func Policies(raw json.RawMessage) (map[string]domain.PermissionPolicyType, error) {
	rs, err := resolveToolset(raw)
	if err != nil {
		return nil, err
	}
	out := make(map[string]domain.PermissionPolicyType, len(rs))
	for _, r := range rs {
		out[r.def.name] = r.policy
	}
	return out, nil
}

// ReadUsable says an agent's tools[] offers the read tool: an
// agent_toolset_20260401 entry that enables it. An entry whose policies no
// longer resolve offers no tool, read included; its error comes back beside
// the answer, for the caller to log.
func ReadUsable(tools []json.RawMessage) (bool, error) {
	var unresolved []error
	for _, t := range tools {
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(t, &head) != nil || head.Type != agentToolsetType {
			continue
		}
		policies, err := Policies(t)
		if err != nil {
			unresolved = append(unresolved, err)
			continue
		}
		if _, ok := policies["read"]; ok {
			return true, errors.Join(unresolved...)
		}
	}
	return false, errors.Join(unresolved...)
}
