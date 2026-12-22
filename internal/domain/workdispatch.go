package domain

// WorkDispatchHeader is offered on poll and accepted on ack. Only a worker
// that negotiated this version reports starts before running a command.
const WorkDispatchHeader = "X-Map-Tool-Dispatch"
const WorkDispatchVersion = "v1"

type WorkToolStart struct {
	ToolUseID ID `json:"tool_use_id"`
}

// WorkStopStatus binds a stop check to the exact handout the worker knows.
type WorkStopStatus struct {
	ID            ID   `json:"id"`
	EnvironmentID ID   `json:"environment_id"`
	SessionID     ID   `json:"session_id"`
	Stopping      bool `json:"stopping"`
}
