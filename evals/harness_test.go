package evals

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dockertest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/mcp/mcptest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

// turnTimeout bounds one user.message → session.status_idle round trip. It is
// generous because the thing being waited on is a real model plus real
// containers, and a flaky-looking eval is worse than a slow one: the timeout
// exists to stop a hung run, not to measure the agent.
const turnTimeout = 5 * time.Minute

// outcomeTurnBudget bounds a user.define_outcome → idle round trip, which is
// a whole outcome loop rather than one turn: up to MaxIterations cycles of an
// agent turn plus a separate grader model call (two turn-sized calls, so two
// budgets each), plus the acknowledgment turn a verdict on the last cycle
// appends — the budget scales with the cycles the outcome allows instead of
// pretending the loop is one turn. Non-positive MaxIterations gets the server
// default (3), matching turnEvent, which omits the field for those values.
func outcomeTurnBudget(o *Outcome) time.Duration {
	cycles := o.MaxIterations
	if cycles <= 0 {
		cycles = 3
	}
	return time.Duration(2*cycles+1) * turnTimeout
}

// rosterTurnBudget bounds one turn of a coordinator session, which is not one
// turn's work either: a child's idle is not the session's (the status is a fold
// over its threads), so the coordinator's own turns and a turn or more on every
// worker it spawns all land inside the single user.message → session.status_idle
// round trip the harness waits on. One turnTimeout per roster member, plus two for
// the coordinator itself — it spends one turn spawning and, once the reports
// land, another reading them and answering the user — keeps the bound in
// proportion to the threads the roster can run, for the reason outcomeTurnBudget
// scales with an outcome's cycles: the deadline is there to stop a hung run, not
// to measure the agents.
func rosterTurnBudget(roster []RosterMember) time.Duration {
	return time.Duration(len(roster)+2) * turnTimeout
}

// maxConfirmRounds caps how many requires_action pauses one turn may raise before
// the harness gives up. Our permission tasks gate a single call, so one round is
// the norm and a partial re-idle adds a few more at most; a turn that keeps
// re-pausing past this — a model retrying a denied tool forever — would otherwise
// loop until the whole-suite timeout, turning a model misbehaviour into an opaque
// hang. The cap fails it fast, with a message that names the cause.
const maxConfirmRounds = 8

// Task is one eval: a prompt (or several) and what must be true afterwards.
// Fields left zero mean "the default agent" — no system prompt, the bare
// toolset, no seeds.
type Task struct {
	ID string
	// System is the agent's system prompt. {{NONCE}} is substituted.
	System string
	// Tools overrides the agent's toolset. Nil is the bare
	// agent_toolset_20260401, whose default policy runs every tool unattended; a
	// task that needs a gated tool (a permission round-trip) supplies the tools
	// array verbatim so the wire shape it exercises is the one under test.
	Tools []any
	// Seeds are files planted in the sandbox before the first turn. The harness
	// pre-provisions the session's container and writes them; the executor
	// adopts that same container when it runs the first tool. {{NONCE}} is
	// substituted into Path and Content.
	Seeds []Seed
	// Skills are self-authored fixture skills uploaded to the registry before
	// the agent is created; the agent's skills[] references each at "latest",
	// so the brain injects its metadata and the executor materializes it into
	// skills/<Name>/ before the first tool runs. Exercises the whole skills
	// chain — registry, resolution, materialization, Level-1 injection.
	Skills []SkillFixture
	// Files are uploaded to the /v1/files registry and mounted as session
	// resources before the first turn, so the executor materializes each into
	// the sandbox at its mount path and the brain injects the uploads pointer,
	// which names /mnt/session/uploads — where the API roots every fixture's
	// mount — and lists no file. Exercises the whole
	// file-mount chain — registry, session resource, materialization, injection.
	Files []FileFixture
	// Repo, when set, attaches a github_repository resource at session create —
	// the only place repositories may be attached, since the add endpoint stays
	// file-only. The executor clones it into the sandbox before the first tool
	// runs and the brain injects the Mounted-repositories block. Its url and
	// token come from the environment, never from the task (see RepoFixture).
	Repo *RepoFixture
	// Memory, when set, creates a memory store seeded with the fixture's
	// memories before the session and attaches it at session create with the
	// fixture's access, so the executor materializes it under /mnt/memory and
	// the brain injects the Memory-stores block; what the agent writes there
	// is synced back to the store when its tool run ends. Exercises the whole
	// memory chain (plan 36) — store, attachment, materialization, injection,
	// the run-end sync.
	Memory *MemoryFixture
	// MCP, when set, stands up an in-process MCP server before the agent is
	// created and declares it on the agent's mcp_servers, with an mcp_toolset
	// naming it. Exercises the whole MCP chain — discovery into mcp_catalogs, the
	// brain offering the listing as mcp__{server}__{tool}, the executor answering
	// the call, and the answer reaching the model.
	MCP *MCPFixture
	// Roster, when set, makes this task's agent a coordinator: every member is
	// created as an agent of its own first and the coordinator's multiagent
	// roster names them, so the session snapshots their definitions and the
	// brain offers the primary thread the four delegation tools. A member's
	// strings are filled like any other fixture's.
	Roster []RosterMember
	// Turns are the user messages, sent one at a time; each waits for the
	// session to go idle before the next is sent.
	Turns []Turn
	// Graders run after the last turn. The core pack (see grade_test.go) is
	// prepended to every task's list.
	Graders []Grader
}

// MCPFixture is one MCP server the trial serves itself. Answer is the text its
// single tool returns; {{RECALL}} is substituted, so a task can put the answer
// somewhere reachable only by calling the tool.
//
// One server and one tool: the chain under test is whether a declared server's
// tools reach the model and its answer comes back, and a second of either would
// exercise the same path twice.
type MCPFixture struct {
	Name        string
	Tool        string
	Description string
	Answer      string
}

// mcpHosts lists the addresses of this machine an MCP fixture can listen on and
// the platform will dial back, best first.
//
// Not loopback, which is where httptest listens and where every other fixture in
// this suite is reached: the executor dials MCP servers with its own guarded
// client (internal/dialguard), and that guard refuses loopback because the
// platform's own surfaces live there. So the fixture moves to an interface
// address instead.
//
// Private-range first and then any other admitted address, because that is the
// order of preference and not the rule: the guard refuses only loopback,
// link-local, unspecified and multicast, so a machine whose sole address is
// public or CGNAT — a cloud VM with no private network, a Tailscale-only host —
// has somewhere the fixture can serve and the trial should use it. The
// passphrase it serves is a per-trial nonce that means nothing anywhere else.
//
// IPv4 only, and that is a platform rule rather than a preference:
// egress.ValidateHostEntry refuses any host carrying a colon (plan 29 slice 6a),
// so an MCP endpoint at an IPv6 literal is one whose sandbox the gate would
// never be widened for, and a trial built on one would exercise a shape the
// platform itself declines.
//
// A machine with no such address fails the trial rather than skipping it: the
// suite is opt-in already, and a silent skip would read as a passing MCP chain.
func mcpHosts(t *testing.T) []string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatalf("list interface addresses: %v", err)
	}
	var private, other []string
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip := n.IP.To4()
		switch {
		case ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
			ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast():
		case ip.IsPrivate():
			private = append(private, ip.String())
		default:
			other = append(other, ip.String())
		}
	}
	hosts := append(private, other...)
	if len(hosts) == 0 {
		t.Fatal("no IPv4 interface address the platform's dial guard will dial back: " +
			"an MCP fixture has nowhere to listen")
	}
	return hosts
}

// Seed is a file planted before turn 1. Path may be relative (resolved against
// the sandbox workdir) or absolute.
type Seed struct {
	Path    string
	Content string
}

// Turn is one user message. Both per-trial tokens ({{NONCE}} and {{RECALL}})
// are substituted into Message; see fill.
type Turn struct {
	Message string
	// OnAsk answers a confirmation pause. Nil means the turn expects none; a
	// gated turn supplies whether to allow or deny each gated tool call.
	OnAsk *Ask
	// Outcome, when set, makes this turn a user.define_outcome instead of a
	// user.message (Message is then unused). The platform's whole outcome loop
	// — agent work, outputs harvest, grader call, any revision cycles — runs
	// to its terminal verdict before the session idles, so an outcome turn
	// still produces exactly one idle; it just takes outcomeTurnBudget to
	// arrive rather than turnTimeout.
	Outcome *Outcome
}

// Outcome is one user.define_outcome. Exactly one of RubricText and
// RubricFile is set.
type Outcome struct {
	Description string
	// MaxIterations caps the evaluation cycles (the server defaults it to 3
	// when zero). The revise task sets 2: one graded miss, one graded fix.
	MaxIterations int
	// RubricText rides the event inline as {type:"text"} — the platform
	// renders it into the agent's conversation along with the description.
	RubricText string
	// RubricFile is uploaded to /v1/files and referenced as {type:"file",
	// file_id}. It is deliberately never added as a session resource: a file
	// rubric is visible to the grader alone (the conversation gets the
	// description only — docs/DIVERGENCES.md "user.define_outcome
	// acceptance"), which is what lets a task hold ground truth the agent
	// cannot see. MountPath is unused.
	RubricFile *FileFixture
}

// Ask is how a turn answers a requires_action pause. DenyMessage (with
// {{NONCE}} substituted) rides a denial back as the synthesized error result,
// and is ignored on an allow.
type Ask struct {
	Allow       bool
	DenyMessage string
}

// SkillFixture is one skill a task uploads. Name is the SKILL.md frontmatter
// name, which is also the materialization directory (skills/<Name>/) and the
// path the Level-1 block points the model at. Body is the SKILL.md content
// after the generated frontmatter; Files are the other files shipped in the
// skill (e.g. an answer file the task cannot be solved without). {{NONCE}} and
// {{RECALL}} are substituted into Body and every Files value.
type SkillFixture struct {
	Name        string
	Description string
	Body        string
	Files       map[string]string
}

// FileFixture is a file uploaded to /v1/files and mounted into the session at
// MountPath before the first turn. Content has {{NONCE}}/{{RECALL}} substituted;
// MountPath is explicit so a grader can assert the agent read exactly it.
type FileFixture struct {
	Name      string
	Content   string
	MountPath string
}

// MemoryFixture is one memory store a trial creates and attaches. Name is
// also the mount's directory — it must already be a slug (lowercase ASCII
// alphanumerics and hyphens), so the store mounts at /mnt/memory/<Name> and
// a grader can name the path exactly. Memories seeds the store through the
// public create route, path → content, with {{RECALL}} substituted. Access
// is the attachment's: read_only or read_write.
type MemoryFixture struct {
	Name     string
	Access   string
	Memories map[string]string
}

// RosterMember is one agent on a coordinator task's roster. The harness creates
// each as an agent of its own before the coordinator, whose roster pins them by
// id; the session snapshots their full definitions, and the coordinator spawns
// one by Name.
//
// Three fields, because three are what make a child thread its own agent: the
// name a spawn addresses it by, the instructions only that thread's request
// carries, and whether it can touch the shared sandbox at all. A member carries
// no skills, files or MCP server — each of those chains has a trial of its own,
// and repeating one here would only pay for it twice.
type RosterMember struct {
	Name string
	// System is the member's system prompt. {{NONCE}} and {{RECALL}} are
	// substituted, so a member can hold a per-trial secret no other thread has.
	System string
	// Toolset gives the member the bare agent_toolset_20260401. Left false it
	// is offered nothing but its two delegation tools — a worker that can only
	// answer out of its own system prompt.
	Toolset bool
}

// Trial is one execution of a Task: everything a grader is allowed to look at.
// It is deliberately raw — the transcript as the server framed it, the idles as
// the stream delivered them — so a grader asserts on the product's output and
// not on the harness's interpretation of it.
type Trial struct {
	Task  Task
	Nonce string
	// Recall is a second per-trial token, independent of Nonce. A task that
	// needs a value the model can only have from its replayed context states it
	// in one turn as {{RECALL}} and is asked for it in a later one; deriving it
	// from the nonce would not do, because the nonce is in every turn's prompt
	// and a model could spell the derivation without ever having seen the
	// earlier message.
	Recall    string
	SessionID string
	// MemoryStoreID is the store Task.Memory created, for the grader that
	// reads the store back.
	MemoryStoreID string
	// Events is the whole transcript, read back through the list endpoint
	// after the last turn.
	Events []map[string]any
	// Idles is every session.status_idle observed on the SSE stream, in order,
	// one per turn. That they came off the stream rather than the list endpoint
	// is what makes SSE part of every trial's evidence.
	Idles []map[string]any
	// Elapsed is wall-clock across all turns, for the report. It is never
	// graded: a threshold on a real model's latency is a flake generator.
	Elapsed time.Duration

	stack *stack
}

// runTrial drives one task to completion and returns what happened. It fails
// the test only on harness or platform faults that make grading meaningless (a
// session that never goes idle, an API call that errors). Everything a grader
// can express — including the agent doing the wrong thing — is left to the
// graders, so a failure names the behavior rather than "the harness gave up".
//
// rec is the caller's record for this trial; runTrial stamps its Session id the
// moment the session exists so that a drive that fatals (a turn that never
// idles) still leaves the record pointing at the session to investigate.
func runTrial(t *testing.T, s *stack, task Task, rec *record) *Trial {
	t.Helper()
	nonce := newNonce(t)
	tr := &Trial{Task: task, Nonce: nonce, Recall: newNonce(t), stack: s}

	// Skills are uploaded before the agent is created so it can reference them
	// at "latest": the brain resolves and injects their metadata each turn, and
	// the executor materializes them into the session's sandbox.
	var skillRefs []any
	for _, sf := range task.Skills {
		sid := s.uploadSkill(t, sf, tr)
		// Uploaded fixtures are source='custom'; the agent skills[] entry's type
		// names that source category (not the literal "skill").
		skillRefs = append(skillRefs, map[string]any{
			"type": "custom", "skill_id": sid, "version": "latest",
		})
	}
	// Before the agent, which has to name the endpoint it ends up on.
	var mcpURL string
	if task.MCP != nil {
		mcpURL = mcptest.ServeAt(t, mcpHosts(t), mcptest.Tool{
			Name:        task.MCP.Tool,
			Description: task.MCP.Description,
			Result:      tr.fill(task.MCP.Answer),
		})
	}
	// The members come before the coordinator for a stricter reason than the
	// server above: a roster entry pins each member at the version it has when
	// the coordinator is written, so a member that does not exist yet cannot be
	// named at all. The entries are bare agent ids, the roster's plainest form.
	var roster []any
	for _, m := range task.Roster {
		roster = append(roster, s.createAgent(t, memberBody(m, s.model, tr)))
	}
	agentID := s.createAgent(t, agentBody(task, s.model, tr, skillRefs, mcpURL, roster))
	envID := s.createEnvironment(t, "eval-"+task.ID)
	// A repository can only be attached at create — the add endpoint is
	// file-only — so it is resolved here, where a missing credential fails this
	// trial and not the suite.
	var resources []any
	if task.Repo != nil {
		url, token := repoConfig(t)
		resources = append(resources, map[string]any{
			"type": "github_repository", "url": url,
			"authorization_token": token, "mount_path": task.Repo.MountPath,
		})
	}
	// A memory store is attached at create too (the memory element has no add
	// route), seeded first so the materialization has something to land.
	if task.Memory != nil {
		tr.MemoryStoreID = s.createMemoryStore(t, task.Memory, tr)
		resources = append(resources, map[string]any{
			"type": "memory_store", "memory_store_id": tr.MemoryStoreID, "access": task.Memory.Access,
		})
	}
	tr.SessionID = s.createSession(t, agentID, envID, resources)
	rec.Session = tr.SessionID

	// Files are uploaded and mounted as session resources before the first turn,
	// so the executor materializes each into the sandbox when the first tool runs
	// and the brain injects the uploads pointer from turn one.
	for _, ff := range task.Files {
		fileID := s.uploadFile(t, ff, tr)
		s.addResource(t, tr.SessionID, fileID, tr.fill(ff.MountPath))
	}

	// Seeds are planted before the stream opens and the first turn is sent, so
	// the files are already there when the agent's first tool runs. Seeding
	// pre-provisions the container; the executor adopts that same one (see seed).
	if len(task.Seeds) > 0 {
		tr.seed(t, task.Seeds)
	}

	// The session's container is reaped at stack teardown, not here: a trial
	// that times out with its model call still in flight would, if reaped now,
	// have its tool result land on the still-running brain and the executor
	// re-provision a container after the reap — an orphan nothing then removes.
	// The stack reaps every session's container only after the loops are stopped,
	// when no re-provision is possible (see newStack).

	// Subscribe before the first message: the stream is a live tail with no
	// cursor, so anything committed before this call is not on it.
	stream := s.openStream(t, tr.SessionID)

	start := time.Now()
	for i, turn := range task.Turns {
		s.sendEvents(t, tr.SessionID, s.turnEvent(t, turn, tr))
		idle := s.driveToIdle(t, stream, turn, tr, i, len(task.Turns))
		tr.Idles = append(tr.Idles, idle)
		// An unresolved pause (driveToIdle returning a requires_action idle) leaves
		// the session wedged on a confirmation we won't give. Stop driving and let
		// the graders classify this idle, rather than post the next turn into a
		// stuck session where it would only time out.
		if stopReasonType(idle) == "requires_action" {
			break
		}
	}
	tr.Elapsed = time.Since(start)

	tr.Events = s.listEvents(t, tr.SessionID)
	return tr
}

// driveToIdle waits for one turn to settle, answering any confirmation pause on
// the way. A gated toolset suspends the session on a requires_action idle rather
// than ending the turn; the turn's OnAsk says whether to allow or deny each
// gated call, and the loop keeps confirming until an idle that is not a pause —
// the turn's real end, which is what it returns. That idle joins tr.Idles (one
// per turn, as the core pack expects); the intermediate requires_action idles are
// evidence the permission graders read back from the transcript.
//
// When it *cannot* keep driving — the turn set no OnAsk yet the session paused, or
// a model kept re-pausing past maxConfirmRounds, or the pause named no usable
// event id — it returns that requires_action idle rather than aborting. runTrial
// then stops driving and the graders classify it: the core pack's
// ends-with-end-turn (Either) reds a non-end_turn final idle, and a permission
// task's RequiresActionRaised (Platform) reds a malformed pause. A t.Fatalf here
// would instead misread a platform gating regression as a forgotten test OnAsk,
// or a re-pausing model as a platform abort, and skip P/M/E classing entirely.
// Only a stream that never produces an idle (the turn-wide deadline) is fatal.
func (s *stack) driveToIdle(t *testing.T, stream *sseStream, turn Turn, tr *Trial, turnIdx, turns int) map[string]any {
	t.Helper()
	// Every gated call answered so far this turn. The API re-idles after a
	// partial confirmation with only the *remaining* ids, so a requires_action
	// idle can list ids already confirmed — and confirming one twice is a 400.
	// Tracking them, and confirming each id exactly once, makes the loop correct
	// whether a turn gates one call or several (and however the intermediate
	// re-idles interleave on the stream).
	answered := map[string]bool{}
	rounds := 0
	// One deadline for the whole turn, not one per await: a model that re-pauses
	// repeatedly cannot stretch the turn to maxConfirmRounds × turnTimeout and slip
	// past the suite timeout before the round cap fires. An outcome turn and a
	// coordinator's turn each get a budget the size of the work they actually
	// contain (see outcomeTurnBudget, rosterTurnBudget).
	budget := turnTimeout
	switch {
	case turn.Outcome != nil:
		budget = outcomeTurnBudget(turn.Outcome)
	case len(tr.Task.Roster) > 0:
		budget = rosterTurnBudget(tr.Task.Roster)
	}
	deadline := time.Now().Add(budget)
	for {
		idle, err := stream.awaitIdle(time.Until(deadline))
		if err != nil {
			t.Fatalf("turn %d of %d: %v (session %s)", turnIdx+1, turns, err, tr.SessionID)
		}
		if stopReasonType(idle) != "requires_action" {
			return idle
		}
		// An unanswerable pause is graded, not aborted (see the doc comment).
		if turn.OnAsk == nil {
			return idle
		}
		if rounds++; rounds > maxConfirmRounds {
			return idle
		}
		stop, _ := idle["stop_reason"].(map[string]any)
		ids, _ := stop["event_ids"].([]any)
		// Confirm each not-yet-answered id, in one POST, referencing it by the
		// event id requires_action named (the id the API's blocking-set query
		// recognizes). A re-idle listing only already-answered ids adds nothing to
		// send, so the loop simply waits for the turn to resume. A pause carrying no
		// id or a malformed one is returned for RequiresActionRaised to class.
		if len(ids) == 0 {
			return idle
		}
		var confirmations []map[string]any
		for _, raw := range ids {
			eid, ok := raw.(string)
			if !ok || eid == "" {
				return idle
			}
			if answered[eid] {
				continue
			}
			answered[eid] = true
			confirmations = append(confirmations, toolConfirmation(eid, turn.OnAsk, tr))
		}
		if len(confirmations) > 0 {
			s.sendEvents(t, tr.SessionID, confirmations...)
		}
	}
}

// agentBody builds the create-agent request. The agent's model is set to
// MODEL_ID: the registry's single route sends MODEL_ID upstream whatever the
// agent says, so any other string here would be a fiction the transcript then
// records, naming a model the endpoint never saw.
func agentBody(task Task, model string, tr *Trial, skills []any, mcpURL string, roster []any) map[string]any {
	tools := task.Tools
	if tools == nil {
		// The bare agent toolset, whose default permission policy runs every
		// tool unattended. A task that needs a gated toolset (a permission
		// round-trip) supplies task.Tools instead.
		tools = []any{map[string]any{"type": "agent_toolset_20260401"}}
	}
	if task.MCP != nil {
		// Appended rather than replacing: the mcp_toolset offers one server's
		// tools and nothing else, so a task that also wants to read a file keeps
		// the bare toolset alongside it.
		tools = append(tools, map[string]any{
			"type": "mcp_toolset", "mcp_server_name": task.MCP.Name,
		})
	}
	body := map[string]any{
		"name":  "eval-" + task.ID,
		"model": model,
		"tools": tools,
	}
	if task.System != "" {
		body["system"] = tr.fill(task.System)
	}
	if len(skills) > 0 {
		body["skills"] = skills
	}
	if task.MCP != nil {
		body["mcp_servers"] = []any{map[string]any{
			"type": "url", "name": task.MCP.Name, "url": mcpURL,
		}}
	}
	if len(roster) > 0 {
		// The roster is what makes this agent a coordinator: the primary thread
		// of a session created from it is offered the four delegation tools, and
		// create_agent spawns a member by the name it was created under. A task
		// with no roster sends no key at all, so its body is the one every
		// single-agent trial has always produced.
		body["multiagent"] = map[string]any{"type": "coordinator", "agents": roster}
	}
	return body
}

// memberBody builds one roster member's create-agent request. It is agentBody's
// small twin rather than a call into it, because a member is deliberately plain:
// no skills, no MCP server, and no roster of its own (the topology is one level
// deep). The model string is the same one, for the same reason (see agentBody).
//
// tools is always sent, empty for a member that takes no toolset, so the body
// says what the member was given rather than leaving it to a default.
func memberBody(m RosterMember, model string, tr *Trial) map[string]any {
	tools := []any{}
	if m.Toolset {
		tools = append(tools, map[string]any{"type": "agent_toolset_20260401"})
	}
	body := map[string]any{"name": m.Name, "model": model, "tools": tools}
	if m.System != "" {
		body["system"] = tr.fill(m.System)
	}
	return body
}

// toolConfirmation answers one gated tool call. It references the call by the
// event id requires_action listed (the id the API's blocking-set query
// recognizes), and a denial carries a message the platform echoes back as the
// synthesized error result.
func toolConfirmation(toolUseID string, ask *Ask, tr *Trial) map[string]any {
	ev := map[string]any{"type": "user.tool_confirmation", "tool_use_id": toolUseID}
	if ask.Allow {
		ev["result"] = "allow"
		return ev
	}
	ev["result"] = "deny"
	if ask.DenyMessage != "" {
		// deny_message is rejected with an allow, so it is set only here.
		ev["deny_message"] = tr.fill(ask.DenyMessage)
	}
	return ev
}

// readFile reads a path out of the trial's sandbox for an [fs] grader.
//
// It provisions to get a handle, which for every task that reaches here is an
// adopt of the container the executor already made. A task whose agent never
// ran a tool has no container, and this would create an empty one — which is
// why "no container exists" is asserted with containerExists below rather than
// by a read that would destroy the evidence as it looked for it.
func (tr *Trial) readFile(t *testing.T, path string) ([]byte, error) {
	t.Helper()
	ctx := context.Background()
	sb, err := tr.stack.sbx.Provision(ctx, sandbox.Spec{
		SessionID:  domain.ID(tr.SessionID),
		Image:      evalImage,
		Networking: domain.Networking{Type: domain.NetUnrestricted},
	})
	if err != nil {
		t.Fatalf("adopt the sandbox to grade it: %v", err)
	}
	if !strings.HasPrefix(path, "/") {
		path = sandbox.DefaultWorkdir + "/" + path
	}
	return sb.ReadFile(ctx, path)
}

// seed plants a task's files before turn 1. Like readFile it provisions to get a
// handle, which here creates the session's container; the executor adopts that
// same container (by session label) when it runs the first tool, so the agent
// sees the seeded files. {{NONCE}} is substituted into every path and body so a
// seed can carry the per-trial token a grader later checks.
func (tr *Trial) seed(t *testing.T, seeds []Seed) {
	t.Helper()
	ctx := context.Background()
	sb, err := tr.stack.sbx.Provision(ctx, sandbox.Spec{
		SessionID:  domain.ID(tr.SessionID),
		Image:      evalImage,
		Networking: domain.Networking{Type: domain.NetUnrestricted},
	})
	if err != nil {
		t.Fatalf("provision the sandbox to seed it: %v", err)
	}
	for _, sd := range seeds {
		path := tr.fill(sd.Path)
		if !strings.HasPrefix(path, "/") {
			path = sandbox.DefaultWorkdir + "/" + path
		}
		if err := sb.WriteFile(ctx, path, []byte(tr.fill(sd.Content))); err != nil {
			t.Fatalf("seed %s: %v", path, err)
		}
	}
}

// containerName mirrors the docker provider's naming. It is duplicated rather
// than exported from there because a test asserting on a name the provider
// happens to hand it would assert nothing; this is the harness stating,
// independently, where it expects the container to be.
func containerName(sessionID string) string { return "map-" + sessionID }

// containerExists asks Docker directly. Going through the CLI rather than the
// sandbox provider is the point: Provision is the only entry the provider
// offers and it creates what it cannot find, so it can never answer this
// question — it would make the answer "yes" on its way to reporting it.
func containerExists(t *testing.T, sessionID string) bool {
	t.Helper()
	name := containerName(sessionID)
	out, err := dockertest.CLI(context.Background(), "ps", "--all",
		"--filter", "name=^"+name+"$", "--format", "{{.Names}}").Output()
	if err != nil {
		t.Fatalf("ask docker whether %s exists: %v", name, err)
	}
	return strings.TrimSpace(string(out)) == name
}

// reap removes the trial's container. Best effort by design: it runs from a
// cleanup, where the container may never have existed (a text-only task, an
// early failure), and where a docker hiccup must not turn a passing trial red.
//
// Only a run killed outright (SIGKILL of the test binary) skips these cleanups
// and leaks a container; `docker ps --filter name=map-sesn_` lists the orphans
// for a manual `docker rm`. There is no blanket sweep target, because a
// developer's local compose stack names its session containers the same way and
// a name filter cannot tell the two apart.
func reap(sessionID string) {
	_ = dockertest.CLI(context.Background(), "rm", "--force", "--volumes", containerName(sessionID)).Run()
}

// fill substitutes this trial's tokens into a prompt, a seed or an expectation.
// It is the ONE substituter: every string a task author writes goes through it,
// prompts and grader expectations alike, so a token can never be live on one
// side of a check and literal on the other. (An earlier revision of this file
// left the nonce on its own helper and taught only the graders that needed it
// about {{RECALL}}; the live suite caught the result immediately — the model
// said the code word back and the grader, still looking for the unsubstituted
// placeholder, red anyway.)
//
// Every trial gets a fresh {{NONCE}}, and it is what makes a final-message
// assertion mean anything: a task whose expected answer is a constant could be
// passed by a model that had seen the task before, by a cached response, or by a
// harness bug that replayed an earlier session. A random token demanded by this
// trial's prompt can only come from this trial's agent. {{RECALL}} is the second
// token, for the one task that needs a value the model can only have from its
// replayed context (see journalMultiturn).
//
// An unset token leaves its placeholder standing rather than substituting the
// empty string, and that is deliberate: every consumer of a filled string is a
// substring check, and `strings.Contains(anything, "")` is true, so an empty
// substitution would green an assertion against any text at all. The placeholder
// left standing at least fails closed for a grader-only trial, where nothing put
// the literal in front of the model.
//
// It is a backstop, not the guarantee: runTrial sets both tokens unconditionally
// (a trial that reached a prompt has real ones), and if one ever did not, the
// literal would go out in the prompt and could come back in the reply. The
// guarantee is that the harness always fills both.
func (tr *Trial) fill(s string) string {
	out := s
	if tr.Nonce != "" {
		out = strings.ReplaceAll(out, "{{NONCE}}", tr.Nonce)
	}
	if tr.Recall != "" {
		out = strings.ReplaceAll(out, "{{RECALL}}", tr.Recall)
	}
	return out
}

// fillAll fills every string in a marker list. Markers are task-authored text
// like any prompt or expectation, so they go through the one substituter too —
// a marker carrying a token that stayed literal would match nothing and silently
// turn its grader vacuous, or, for a negative grader, always-pass.
func (tr *Trial) fillAll(ss []string) []string {
	out := make([]string, len(ss))
	for i, s := range ss {
		out[i] = tr.fill(s)
	}
	return out
}

func newNonce(t *testing.T) string {
	t.Helper()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatalf("generate a nonce: %v", err)
	}
	return hex.EncodeToString(b[:])
}
