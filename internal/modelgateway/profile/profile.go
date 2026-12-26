// Package profile holds the model gateway's compiled-in vendor profiles
// (docs/plan/59_model-gateway.md, "Vendor profiles"): for each vendor the
// protocols it speaks and the hosts it publishes for each, in each region it
// runs a console for. A provider names one profile and takes each endpoint
// from the profile's hosts or from the operator; the generic profiles publish
// no host, so a provider on one always names its own.
//
// The hosts are the vendors' own (Ground truth, "Vendors", verified
// 2026-10-04): DeepSeek's API docs (api-docs.deepseek.com, guides/anthropic_api),
// MiniMax's CN and international API references, Zhipu's BigModel and Z.ai
// docs, Kimi's platform docs (platform.kimi.ai, api/messages; its CN OpenAI
// host from platform.kimi.com, 2026-10-14), and the API
// definition Gitee AI publishes at ai.gitee.com/v1/yaml, and Google's Gemini
// API reference. A host here is a base URL: the Anthropic SDKs append
// /v1/messages to one, the OpenAI SDKs /chat/completions and /embeddings, a
// rerank client /rerank, and a Gemini client /models/{model}:generateContent
// — the same paths on every profile's hosts.
//
// A profile also says what the gateway changes on its way to the vendor's
// Anthropic endpoint, under the plan's edit policy: pass through by default,
// edit only what the platform's own traffic needs, refuse only what the
// vendor documents it ignores, or the live tier shows it ignoring, where the
// result depends on it. Each edit cites its evidence where it is set.
package profile

import (
	"encoding/json"
	"maps"
	"regexp"
	"strings"
)

// Protocol is an upstream wire protocol.
type Protocol string

const (
	Anthropic Protocol = "anthropic" // Anthropic Messages
	OpenAI    Protocol = "openai"    // OpenAI-compatible APIs
	Gemini    Protocol = "gemini"    // the Gemini API's generateContent
)

// Known reports whether p is one of the protocols above.
func (p Protocol) Known() bool { return p == Anthropic || p == OpenAI || p == Gemini }

// Region is the console a host belongs to. A vendor's CN and international
// sites issue their own keys, so a provider, one account, uses one region's
// hosts.
type Region string

const (
	RegionCN            Region = "cn"
	RegionInternational Region = "international"
)

// Host is one published endpoint. Region is empty for a vendor with one host.
type Host struct {
	Protocol Protocol `json:"protocol"`
	Region   Region   `json:"region,omitempty"`
	BaseURL  string   `json:"base_url"`
}

// Profile is one vendor's data. What the gateway changes on the way to the
// vendor is its own business, outside the admin API's view of a profile.
type Profile struct {
	Name        string     `json:"name"`
	DisplayName string     `json:"display_name"`
	Protocols   []Protocol `json:"protocols"`
	Hosts       []Host     `json:"hosts"`

	// BearerAuth sends the provider's key to its Anthropic endpoint as
	// Authorization: Bearer rather than x-api-key, Anthropic's own header.
	BearerAuth bool `json:"-"`
	// CloseConnections sends each request on a connection of its own, which
	// no other request has used or will, for a vendor that drops idle
	// connections.
	CloseConnections bool `json:"-"`
	// FlattenSearchResults sends each search_result block in a tool_result
	// as text, for a vendor that refuses the block, in the rendering the
	// brain's flatten_search_results uses (internal/provider/anthropic).
	FlattenSearchResults bool `json:"-"`
	// ChatThinking is the thinking.type the vendor's OpenAI endpoint takes
	// for each of the Messages API's, for a request the gateway converts
	// (internal/modelgateway/convert); nil drops thinking, which Chat
	// Completions has no field for.
	ChatThinking map[string]string `json:"-"`
	// ThinkingAnyPrefix marks a vendor whose Anthropic endpoint checks a
	// thinking block against neither its signature nor the request prefix it
	// was produced under, so the gateway tells the caller its answers'
	// thinking may go back under any prefix (provider.ThinkingPrefixHeader;
	// docs/plan/61_thinking-replay-via-gateway.md). Unset keeps the Messages
	// API's rule, the brain's default.
	ThinkingAnyPrefix bool `json:"-"`
	// Ignores names what in a Messages request to model, a deployment's
	// upstream model id, the vendor ignores although the answer depends on
	// it — by its documentation or the live tier — or "" for nothing; no
	// such deployment serves the request. ChatIgnores is its twin for a
	// Chat Completions request to the vendor's OpenAI endpoint.
	Ignores     func(model string, request map[string]json.RawMessage) string `json:"-"`
	ChatIgnores func(model string, request map[string]json.RawMessage) string `json:"-"`
	// ModelList is, for each protocol a vendor profile speaks, what a
	// credential check (the admin API's check route) may learn from the
	// vendor's list-models route there: true where the route lists models
	// and refuses a bad key, so a listing shows the key works; false where
	// the vendor serves no such route, so no check is made. Every vendor
	// profile records each of its protocols, citing the evidence. A generic
	// profile records none: its endpoint is the operator's, so a check tries
	// the route and reads a 404 as its having none.
	ModelList map[Protocol]bool `json:"list_models"`
}

// Supports reports whether a provider of this profile may have an endpoint on
// proto.
func (p Profile) Supports(proto Protocol) bool {
	for _, have := range p.Protocols {
		if have == proto {
			return true
		}
	}
	return false
}

var both = []Protocol{Anthropic, OpenAI}

var profiles = []Profile{
	// DeepSeek's Anthropic API guide lists x-api-key alone among the headers,
	// "Fully Supported". The endpoint refuses a search_result block with a
	// 422, ``unknown variant `search_result` `` (probed 2026-10-07).
	{Name: "deepseek", DisplayName: "DeepSeek", Protocols: both, Hosts: []Host{
		{Protocol: Anthropic, BaseURL: "https://api.deepseek.com/anthropic"},
		{Protocol: OpenAI, BaseURL: "https://api.deepseek.com"},
	}, FlattenSearchResults: true, Ignores: deepseekIgnores, ChatIgnores: deepseekChatIgnores,
		// DeepSeek's thinking guide gives both its formats one toggle,
		// {"thinking": {"type": "enabled/disabled"}}, enabled by default.
		ChatThinking: map[string]string{"enabled": "enabled", "adaptive": "enabled", "disabled": "disabled"},
		// Its Anthropic endpoint answers a thinking block with a made-up
		// signature, or none, and one under a changed prefix, but refuses a
		// tool loop whose thinking is gone unless the tool ids are its own
		// (#883, probed 2026-10-04).
		ThinkingAnyPrefix: true,
		// Its API docs list models on the OpenAI host (List Models), which
		// answers a bad key 401; its Anthropic host answers the account's own
		// key 404 on /v1/models (probed 2026-10-18).
		ModelList: map[Protocol]bool{OpenAI: true, Anthropic: false}},
	// MiniMax's Messages API reference takes either header and says
	// "Authorization: Bearer <API_KEY> is recommended". It refuses a
	// search_result block in a tool_result with a 400, "invalid tool_result
	// content (2013)" (#565; probed 2026-10-07).
	{Name: "minimax", DisplayName: "MiniMax", Protocols: both, Hosts: []Host{
		{Protocol: Anthropic, Region: RegionCN, BaseURL: "https://api.minimax.cn/anthropic"},
		{Protocol: Anthropic, Region: RegionInternational, BaseURL: "https://api.minimax.io/anthropic"},
		{Protocol: OpenAI, Region: RegionCN, BaseURL: "https://api.minimax.cn/v1"},
		{Protocol: OpenAI, Region: RegionInternational, BaseURL: "https://api.minimax.io/v1"},
	}, BearerAuth: true, FlattenSearchResults: true, Ignores: minimaxIgnores, ChatIgnores: minimaxChatIgnores,
		// MiniMax's OpenAI Chat Completions reference (text-chat-openai)
		// takes thinking.type disabled or adaptive, adaptive by default.
		ChatThinking: map[string]string{"enabled": "adaptive", "adaptive": "adaptive", "disabled": "disabled"},
		// Every host answers /v1/models or /models without a key 401 and a
		// made-up path 404 (#953, probed 2026-10-17 and 2026-10-18); a CN
		// key lists models on both protocols, and a bad key gets a 401.
		ModelList: map[Protocol]bool{Anthropic: true, OpenAI: true}},
	// BigModel's Claude API compatibility guide sends the key as x-api-key.
	{Name: "zhipu", DisplayName: "Zhipu (GLM)", Protocols: both, Hosts: []Host{
		{Protocol: Anthropic, Region: RegionCN, BaseURL: "https://open.bigmodel.cn/api/anthropic"},
		{Protocol: Anthropic, Region: RegionInternational, BaseURL: "https://api.z.ai/api/anthropic"},
		{Protocol: OpenAI, Region: RegionCN, BaseURL: "https://open.bigmodel.cn/api/paas/v4"},
		{Protocol: OpenAI, Region: RegionInternational, BaseURL: "https://api.z.ai/api/paas/v4"},
	},
		// Z.ai's thinking guide: thinking.type enabled (the default) or
		// disabled, from GLM-4.5; GLM-5.3 refuses disabled itself.
		ChatThinking: map[string]string{"enabled": "enabled", "adaptive": "enabled", "disabled": "disabled"},
		ChatIgnores:  zhipuChatIgnores,
		// A BigModel key lists models on both protocols (probed 2026-10-18).
		// A bad key gets a 401 on the OpenAI host and, on the Anthropic one,
		// a 200 whose body is {"code":401,...} and holds no list, which a
		// check reads as the refusal it is. No key has listed models on the
		// Z.ai hosts, which answer every path alike without one, so the
		// record is BigModel's; a Z.ai host without the route would answer
		// a check 404, which reads as the route's absence.
		ModelList: map[Protocol]bool{Anthropic: true, OpenAI: true}},
	// Kimi documents a Bearer token as the one way to send a key: its Claude
	// Code guide says to remove ANTHROPIC_API_KEY, which sends x-api-key. Its
	// CN site documents the OpenAI-compatible host api.moonshot.cn/v1
	// (platform.kimi.com, "发起第一次调用"), and a CN key works there and on
	// api.moonshot.cn/anthropic, and is refused with a 401 on the
	// international hosts (probed 2026-10-14). Its Anthropic endpoint refuses
	// a search_result block in a tool_result with a 400, "cannot unmarshal
	// string into Go struct field ContentBlockParamUnion.content.source of
	// type anthropic.ImageSource" (probed 2026-10-14).
	{Name: "moonshot", DisplayName: "Moonshot (Kimi)", Protocols: both, Hosts: []Host{
		{Protocol: Anthropic, Region: RegionCN, BaseURL: "https://api.moonshot.cn/anthropic"},
		{Protocol: Anthropic, Region: RegionInternational, BaseURL: "https://api.moonshot.ai/anthropic"},
		{Protocol: OpenAI, Region: RegionCN, BaseURL: "https://api.moonshot.cn/v1"},
		{Protocol: OpenAI, Region: RegionInternational, BaseURL: "https://api.moonshot.ai/v1"},
	}, BearerAuth: true, FlattenSearchResults: true, Ignores: moonshotIgnores, ChatIgnores: moonshotChatIgnores,
		// Kimi's thinking-models guide: thinking.type enabled (the default) or
		// disabled, for kimi-k2.6, the models without the toggle answering
		// for themselves. kimi-k3 honors disabled as kimi-k2.6 does: no
		// thinking in 6 of 6 answers across both endpoints (docs/HISTORY.md,
		// 2026-10-14), so neither refuses it.
		ChatThinking: map[string]string{"enabled": "enabled", "adaptive": "enabled", "disabled": "disabled"},
		// Its OpenAI hosts list models for a CN key and answer a bad key 401;
		// its Anthropic hosts answer /v1/models 404 url.not_found, the CN key
		// included (#953, probed 2026-10-17 and 2026-10-18).
		ModelList: map[Protocol]bool{OpenAI: true, Anthropic: false}},
	// Gitee AI is v1's embeddings and rerank vendor, the knowledge-base
	// client's default for both. It drops idle keep-alive connections in the
	// middle of a batch, which that client works around with a fresh
	// connection per request, and its rerank answers say Connection: close
	// (probed 2026-10-08).
	{Name: "gitee", DisplayName: "Gitee AI", Protocols: []Protocol{OpenAI}, Hosts: []Host{
		{Protocol: OpenAI, BaseURL: "https://ai.gitee.com/v1"},
	}, CloseConnections: true,
		// /models lists Gitee's public catalogue to a request without a key,
		// but answers a bad key 401 (#953, probed 2026-10-17 and 2026-10-18),
		// so a listing with the provider's key shows the key works.
		ModelList: map[Protocol]bool{OpenAI: true}},
	// Google's Gemini API (AI Studio), reached with an API key sent as
	// x-goog-api-key; a Messages request to it is converted
	// (docs/plan/62_gemini-upstream-protocol.md). Its host is the base the
	// gateway appends /models/{model}:generateContent to.
	{Name: "gemini", DisplayName: "Google Gemini API", Protocols: []Protocol{Gemini}, Hosts: []Host{
		{Protocol: Gemini, BaseURL: "https://generativelanguage.googleapis.com/v1beta"},
	},
		// models lists the key's models, and answers a bad key 400
		// API_KEY_INVALID (probed 2026-10-18).
		ModelList: map[Protocol]bool{Gemini: true}},
	// The generic profiles stay last: GET /admin/v1/profiles lists profiles in
	// this order, and their names read "Other …" after the vendors above.
	{Name: "anthropic-generic", DisplayName: "Other Anthropic-compatible Endpoint", Protocols: []Protocol{Anthropic}},
	{Name: "openai-generic", DisplayName: "Other OpenAI-compatible Endpoint", Protocols: []Protocol{OpenAI}},
}

// The Ignores hooks refuse only what bounds the answer itself, which a
// caller's code may rely on. A vendor's documented ignoring of a sampling
// knob (top_k), of what shapes the context rather than the answer
// (context_management, cache_control), or of a server-side feature the
// model then answers without (mcp_servers, container) passes through, as
// does DeepSeek's of tool_result's is_error: a failed tool's result says so
// in its text, the brain's included. Fields are read by their exact keys,
// as the vendors read them.
//
// deepseekIgnores: DeepSeek's Anthropic API guide has tool_choice auto, any
// and tool "Supported (disable_parallel_tool_use is ignored)", and a model
// free to call tools in parallel may answer with several calls where the
// caller allowed one. Its "any" is ignored as well, whatever the guide says:
// the live tier (docs/HISTORY.md, 2026-10-08) asked deepseek-flash and
// deepseek-v4-pro for a fun fact with get_time offered and tool_choice any,
// three times in each thinking mode, and got no tool call in any of the 18
// answers, nor in 6 from deepseek-chat and deepseek-reasoner, which answer
// as deepseek-v4-flash. Its "tool" passes through: honored with thinking
// disabled, and refused with a 400 of DeepSeek's own otherwise ("Thinking
// mode does not support this tool_choice"), as the Messages API refuses
// forced tool use with thinking on.
func deepseekIgnores(_ string, req map[string]json.RawMessage) string {
	var choice map[string]json.RawMessage
	var ban bool
	if json.Unmarshal(req["tool_choice"], &choice) == nil &&
		json.Unmarshal(choice["disable_parallel_tool_use"], &ban) == nil && ban {
		return "tool_choice.disable_parallel_tool_use"
	}
	if choiceType(choice) == "any" {
		return "tool_choice.type"
	}
	return ""
}

// choiceType is a tool_choice's type, read by its exact key; empty when
// there is none.
func choiceType(choice map[string]json.RawMessage) string {
	var typ string
	_ = json.Unmarshal(choice["type"], &typ)
	return typ
}

// minimaxIgnores: MiniMax's Anthropic SDK guide (text-anthropic-api) has
// stop_sequences "This parameter will be ignored", so an answer runs past
// the sequence the caller stops at; and for its M2.x models thinking
// disabled is "Accepted but ignored; thinking remains on", so an answer
// spends the caller's max_tokens on thinking it turned off. MiniMax-M3
// honors disabled, and M3.1-Flash-Preview refuses it with a 400 of its own.
// Its two API pages disagree on tool_choice; the live tier (docs/HISTORY.md,
// 2026-10-08) settles it: MiniMax-M3 and M3.1-Flash-Preview, asked for a fun
// fact with get_time offered, answered without calling it in every one of 30
// asks forcing a call — tool_choice any or tool, three times in each thinking
// mode either model accepts — and MiniMax-M2, M2.1, M2.5 and M2.7 in all 24
// of theirs, so both are ignored. Its none passes through: a lapse of
// MiniMax-M3's in a few of its asks, not an ignored field. The type is read
// by its exact key, as MiniMax reads it: {"Type": "none"} is MiniMax's 400.
// Its disable_parallel_tool_use is ignored too: asked for the time in two
// timezones at once, M3 and M3.1-Flash-Preview called the tool twice in
// each of 6 answers that set it (docs/HISTORY.md, 2026-10-08).
func minimaxIgnores(model string, req map[string]json.RawMessage) string {
	var stops []json.RawMessage
	if json.Unmarshal(req["stop_sequences"], &stops) == nil && len(stops) > 0 {
		return "stop_sequences"
	}
	var choice map[string]json.RawMessage
	if json.Unmarshal(req["tool_choice"], &choice) == nil {
		if typ := choiceType(choice); typ == "any" || typ == "tool" {
			return "tool_choice.type"
		}
		var ban bool
		if json.Unmarshal(choice["disable_parallel_tool_use"], &ban) == nil && ban {
			return "tool_choice.disable_parallel_tool_use"
		}
	}
	return m2ThinkingDisabled(model, req)
}

// m2ThinkingDisabled names thinking.type when it is disabled for one of
// MiniMax's M2.x models, which think regardless.
func m2ThinkingDisabled(model string, req map[string]json.RawMessage) string {
	if minimaxM2.MatchString(model) && thinkingDisabled(req) {
		return "thinking.type"
	}
	return ""
}

// thinkingDisabled reports whether a request's thinking.type, read by its
// exact keys, is disabled.
func thinkingDisabled(req map[string]json.RawMessage) bool {
	var thinking map[string]json.RawMessage
	var typ string
	return json.Unmarshal(req["thinking"], &thinking) == nil && json.Unmarshal(thinking["type"], &typ) == nil && typ == "disabled"
}

// minimaxM2 matches MiniMax's M2.x model ids, MiniMax-M2 and MiniMax-M2.7
// alike, in any case.
var minimaxM2 = regexp.MustCompile(`(?i)^minimax-m2([.-]|$)`)

// moonshotIgnores: Kimi's Anthropic endpoint ignores disable_parallel_tool_use
// — asked for the time in two timezones at once with it set, kimi-k3 and
// kimi-k2.6 called the tool twice in all 12 answers, thinking on and off — and
// kimi-k3 ignores tool_choice tool with thinking disabled, answering a fun-fact
// question in full without the call it forces in all 3 asks, where kimi-k2.6
// honored it in all 3 (docs/HISTORY.md, 2026-10-14). Its any they honored with
// thinking disabled, and with thinking on each either honored a forcing choice
// or refused it with a 400 of its own, so those pass through; Kimi's Messages
// reference lists tool_choice auto, any and none.
func moonshotIgnores(model string, req map[string]json.RawMessage) string {
	var choice map[string]json.RawMessage
	if json.Unmarshal(req["tool_choice"], &choice) != nil {
		return ""
	}
	var ban bool
	if json.Unmarshal(choice["disable_parallel_tool_use"], &ban) == nil && ban {
		return "tool_choice.disable_parallel_tool_use"
	}
	if kimiK3.MatchString(model) && choiceType(choice) == "tool" && thinkingDisabled(req) {
		return "tool_choice.type"
	}
	return ""
}

// moonshotChatIgnores: the same on Kimi's OpenAI endpoint (docs/HISTORY.md,
// 2026-10-14) — parallel_tool_calls false, which both models ignored in all
// 12 answers, and on kimi-k3 with thinking disabled a tool_choice naming a
// function, which it answered without calling in all 3 asks; required it
// honored, as kimi-k2.6 honored both.
func moonshotChatIgnores(model string, req map[string]json.RawMessage) string {
	if f := parallelBanned(req); f != "" {
		return f
	}
	var named map[string]json.RawMessage
	if kimiK3.MatchString(model) && json.Unmarshal(req["tool_choice"], &named) == nil && choiceType(named) == "function" && thinkingDisabled(req) {
		return "tool_choice"
	}
	return ""
}

// zhipuChatIgnores: BigModel's chat-completion reference lists auto as
// tool_choice's only option, and defines no parallel_tool_calls. Its live
// probes bear both out (docs/HISTORY.md, 2026-10-14): glm-5.3 and
// glm-5.3-flash answered a fun-fact question without
// the call that required or a named function forces in all 12 asks,
// glm-5.3-flash called the tool in all 3 asks under none, and both called it
// twice in all 6 answers with parallel_tool_calls false. So every tool_choice
// but auto, or null, which sets nothing, is refused where the request offers
// a tool — except none on glm-5.3 itself, not glm-5.3-flash, which answered
// all 3 asks without the tool, saying it had none.
func zhipuChatIgnores(model string, req map[string]json.RawMessage) string {
	if f := parallelBanned(req); f != "" {
		return f
	}
	var choice any
	var tools []json.RawMessage
	if json.Unmarshal(req["tool_choice"], &choice) == nil && choice != nil && choice != "auto" &&
		(choice != "none" || !strings.EqualFold(model, "glm-5.3")) &&
		json.Unmarshal(req["tools"], &tools) == nil && len(tools) > 0 {
		return "tool_choice"
	}
	return ""
}

// SupportsCacheTTL recognizes the models and protocols with documented
// 5m and 1h writes. A family prefix alone cannot establish this capability.
// https://platform.kimi.ai/docs/api/chat.md
// https://platform.kimi.ai/docs/api/messages.md
func (p Profile) SupportsCacheTTL(model string, proto Protocol) bool {
	if p.Name != "moonshot" || (proto != Anthropic && proto != OpenAI) {
		return false
	}
	return model == "kimi-k3" || model == "kimi-k3.1-pro" || model == "kimi-k3.1-pro-highspeed"
}

// kimiK3 matches kimi-k3 and the ids named after it, its snapshots among
// them, in any case.
var kimiK3 = regexp.MustCompile(`(?i)^kimi-k3([.-]|$)`)

// The ChatIgnores hooks rest on the live probes of the vendors' OpenAI
// endpoints (docs/HISTORY.md, 2026-10-08), under the same rule as Ignores.
// Asked for the time in two timezones at once with parallel_tool_calls
// false, both of DeepSeek's models and both of MiniMax's called the tool
// twice in every one of their 12 answers. DeepSeek honors stop, and honors
// tool_choice required and a named function with thinking disabled (12 of
// 12) while refusing both with its own 400 otherwise, so those pass through.

// deepseekChatIgnores: parallel_tool_calls false.
func deepseekChatIgnores(_ string, req map[string]json.RawMessage) string {
	return parallelBanned(req)
}

// minimaxChatIgnores: parallel_tool_calls false; stop, which M3 and
// M3.1-Flash-Preview counted past in all 6 asks to stop at " 5"; a
// tool_choice forcing a call — required or naming a function, which they
// answered a fun-fact question without calling in all 12 asks, and
// allowed_tools in required mode, in all 6; and, for the M2.x models,
// thinking disabled, which the Chat Completions reference has "accepted but
// ignored" as the Messages one does. A custom tool they refuse with a 400 of
// their own. Every value is read by its exact key.
func minimaxChatIgnores(model string, req map[string]json.RawMessage) string {
	if f := parallelBanned(req); f != "" {
		return f
	}
	var stop string
	var stops []json.RawMessage
	if json.Unmarshal(req["stop"], &stop) == nil && stop != "" || json.Unmarshal(req["stop"], &stops) == nil && len(stops) > 0 {
		return "stop"
	}
	var choice string
	var named map[string]json.RawMessage
	if json.Unmarshal(req["tool_choice"], &choice) == nil && choice == "required" ||
		json.Unmarshal(req["tool_choice"], &named) == nil && (choiceType(named) == "function" || allowedRequired(named)) {
		return "tool_choice"
	}
	return m2ThinkingDisabled(model, req)
}

// allowedRequired reports whether a tool_choice is allowed_tools in required
// mode, which forces a call among the tools it names.
func allowedRequired(choice map[string]json.RawMessage) bool {
	var allowed map[string]json.RawMessage
	var mode string
	return choiceType(choice) == "allowed_tools" && json.Unmarshal(choice["allowed_tools"], &allowed) == nil &&
		json.Unmarshal(allowed["mode"], &mode) == nil && mode == "required"
}

// parallelBanned names parallel_tool_calls when it is false; null, which
// decodes into a bool as false, sets nothing.
func parallelBanned(req map[string]json.RawMessage) string {
	var parallel *bool
	if json.Unmarshal(req["parallel_tool_calls"], &parallel) == nil && parallel != nil && !*parallel {
		return "parallel_tool_calls"
	}
	return ""
}

// All returns every profile, as copies the caller may keep and change.
func All() []Profile {
	out := make([]Profile, len(profiles))
	for i, p := range profiles {
		out[i] = clone(p)
	}
	return out
}

// Lookup returns the profile named name.
func Lookup(name string) (Profile, bool) {
	for _, p := range profiles {
		if p.Name == name {
			return clone(p), true
		}
	}
	return Profile{}, false
}

func clone(p Profile) Profile {
	p.Protocols = append([]Protocol(nil), p.Protocols...)
	p.Hosts = append([]Host(nil), p.Hosts...)
	p.ChatThinking = maps.Clone(p.ChatThinking)
	p.ModelList = maps.Clone(p.ModelList)
	return p
}
