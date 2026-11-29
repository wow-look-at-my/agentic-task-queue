// request.go holds chatRequest.

package llmproxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strings"

	"github.com/wow-look-at-my/agentic-task-queue/internal/transcript"
)

// chatRequest is the part of a request both dialects share.
type chatRequest struct {
	System   json.RawMessage   `json:"system"`
	Messages []json.RawMessage `json:"messages"`
}

type chatMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
}

type contentBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Content   json.RawMessage `json:"content"`
	ToolUseID string          `json:"tool_use_id"`
}

// textOf reads a content value that is a string, or a list of blocks with text.
func textOf(raw json.RawMessage) string {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var blocks []contentBlock
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// firstTime reports whether the proxy sees this content for the first time in the run.
func (p *Proxy) firstTime(content []byte) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seen.Add(sha256.Sum256(content))
}

// logRequest writes the new messages of a request. An agent sends its whole history each time, so a message the proxy saw before is not written again.
func (p *Proxy) logRequest(body []byte) {
	var req chatRequest
	if json.Unmarshal(body, &req) != nil || req.Messages == nil {
		return
	}
	if system := textOf(req.System); system != "" && p.firstTime([]byte("system\x00"+system)) {
		p.note(transcript.KindPrompt, system, "", nil)
	}
	for _, raw := range req.Messages {
		var compact bytes.Buffer
		if json.Compact(&compact, raw) != nil || !p.firstTime(compact.Bytes()) {
			continue
		}
		var m chatMessage
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		p.logMessage(m)
	}
}

// logMessage writes one message the agent sent. The proxy writes the answers of the model from the responses, so it skips them here.
func (p *Proxy) logMessage(m chatMessage) {
	switch m.Role {
	case "system", "developer":
		p.note(transcript.KindPrompt, textOf(m.Content), "", nil)
	case "tool":
		p.note(transcript.KindToolResult, textOf(m.Content), "", map[string]any{"tool_call_id": m.ToolCallID})
	case "user":
		var blocks []contentBlock
		if json.Unmarshal(m.Content, &blocks) != nil {
			p.note(transcript.KindUser, textOf(m.Content), "", nil)
			return
		}
		for _, b := range blocks {
			switch b.Type {
			case "text":
				p.note(transcript.KindUser, b.Text, "", nil)
			case "tool_result":
				p.note(transcript.KindToolResult, textOf(b.Content), "", map[string]any{"tool_use_id": b.ToolUseID})
			default:
				p.note(transcript.KindUser, "["+b.Type+"]", "", nil)
			}
		}
	}
}
