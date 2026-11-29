// Package transcript stores the event log of each task and streams it live.
package transcript

import "time"

// Event kinds.
const (
	// KindSystem is a life cycle note from the daemon or the shim.
	KindSystem = "system"
	// KindAgent is one raw output line of the agent process.
	KindAgent = "agent"
	// KindPrompt is the system prompt of a model request.
	KindPrompt = "prompt"
	// KindUser is a user message of a model request.
	KindUser = "user"
	// KindAssistant is answer text from the model.
	KindAssistant = "assistant"
	// KindThinking is reasoning text from the model.
	KindThinking = "thinking"
	// KindToolCall is a tool call the model made.
	KindToolCall = "tool_call"
	// KindToolResult is a tool result the agent sent to the model.
	KindToolResult = "tool_result"
	// KindUsage is the token count of one model request.
	KindUsage = "usage"
	// KindError is a failure the reader must see.
	KindError = "error"
)

// Event is one line of a transcript.
type Event struct {
	Seq  int       `json:"seq"`
	Time time.Time `json:"time"`
	Kind string    `json:"kind"`
	Text string    `json:"text,omitempty"`
	// Name is the tool name on a tool call.
	Name string         `json:"name,omitempty"`
	Data map[string]any `json:"data,omitempty"`
}
