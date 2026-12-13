package domain

// WorkDispatchHeader is offered on poll and accepted on ack. Only a worker
// that negotiated this version reports starts before running a command.
const WorkDispatchHeader = "X-Map-Tool-Dispatch"
const WorkDispatchVersion = "v1"

type WorkToolStart struct {
	ToolUseID ID `json:"tool_use_id"`
}
