// response.go holds usage.

package llmproxy

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
)

const maxJSONBody = 16 << 20

// usage holds the token fields of both dialects.
type usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheCreation    int64 `json:"cache_creation_input_tokens"`
	CacheRead        int64 `json:"cache_read_input_tokens"`
}

func (u usage) in() int64  { return u.PromptTokens + u.InputTokens + u.CacheCreation + u.CacheRead }
func (u usage) out() int64 { return u.CompletionTokens + u.OutputTokens }

type toolCall struct {
	id   string
	name string
	args strings.Builder
}

// answer is what one response gave: the text, the tool calls and the token counts.
type answer struct {
	thinking string
	text     string
	calls    []*toolCall
	in       int64
	out      int64
}

// decoder reads a response body as it passes through the proxy.
type decoder struct {
	stream bool
	// buf holds the whole body of a plain response, or the unfinished line of a stream.
	buf bytes.Buffer
	// head holds the start of the body, for the report of an error status.
	head []byte

	thinking strings.Builder
	text     strings.Builder
	calls    map[int]*toolCall
	in       int64
	out      int64
}

func newDecoder(contentType string) *decoder {
	return &decoder{stream: strings.HasPrefix(contentType, "text/event-stream"), calls: map[int]*toolCall{}}
}

func (d *decoder) write(chunk []byte) {
	if room := errorBodyHead - len(d.head); room > 0 {
		d.head = append(d.head, chunk[:min(room, len(chunk))]...)
	}
	if !d.stream {
		if d.buf.Len()+len(chunk) <= maxJSONBody {
			d.buf.Write(chunk)
		}
		return
	}
	d.buf.Write(chunk)
	for {
		line, rest, found := bytes.Cut(d.buf.Bytes(), []byte("\n"))
		if !found {
			return
		}
		d.line(bytes.TrimRight(line, "\r"))
		d.buf.Next(len(d.buf.Bytes()) - len(rest))
	}
}

func (d *decoder) setUsage(u *usage) {
	if u == nil {
		return
	}
	if v := u.in(); v > 0 {
		d.in = v
	}
	if v := u.out(); v > 0 {
		d.out = v
	}
}

func (d *decoder) call(index int) *toolCall {
	if d.calls[index] == nil {
		d.calls[index] = &toolCall{}
	}
	return d.calls[index]
}

// streamEvent holds the fields of one stream event in both dialects.
type streamEvent struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage *usage `json:"usage"`

	Type    string `json:"type"`
	Index   int    `json:"index"`
	Message *struct {
		Usage *usage `json:"usage"`
	} `json:"message"`
	ContentBlock *struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Name string `json:"name"`
		Text string `json:"text"`
	} `json:"content_block"`
	Delta *struct {
		Text        string `json:"text"`
		Thinking    string `json:"thinking"`
		PartialJSON string `json:"partial_json"`
	} `json:"delta"`
}

// line reads one line of a server-sent event stream.
func (d *decoder) line(line []byte) {
	payload, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok {
		return
	}
	var ev streamEvent
	if json.Unmarshal(bytes.TrimSpace(payload), &ev) != nil {
		return
	}
	d.setUsage(ev.Usage)
	if ev.Message != nil {
		d.setUsage(ev.Message.Usage)
	}
	for _, choice := range ev.Choices {
		d.text.WriteString(choice.Delta.Content)
		d.thinking.WriteString(choice.Delta.ReasoningContent)
		for _, tc := range choice.Delta.ToolCalls {
			call := d.call(tc.Index)
			if tc.ID != "" {
				call.id = tc.ID
			}
			if tc.Function.Name != "" {
				call.name = tc.Function.Name
			}
			call.args.WriteString(tc.Function.Arguments)
		}
	}
	if b := ev.ContentBlock; b != nil {
		d.text.WriteString(b.Text)
		if b.Type == "tool_use" {
			call := d.call(ev.Index)
			call.id, call.name = b.ID, b.Name
		}
	}
	if delta := ev.Delta; delta != nil {
		d.text.WriteString(delta.Text)
		d.thinking.WriteString(delta.Thinking)
		if delta.PartialJSON != "" {
			d.call(ev.Index).args.WriteString(delta.PartialJSON)
		}
	}
}

// plainResponse holds the fields of a response that is one JSON document, in both dialects.
type plainResponse struct {
	Choices []struct {
		Message struct {
			Content          json.RawMessage `json:"content"`
			ReasoningContent string          `json:"reasoning_content"`
			ToolCalls        []struct {
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
	} `json:"choices"`
	Content []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		Thinking string          `json:"thinking"`
		ID       string          `json:"id"`
		Name     string          `json:"name"`
		Input    json.RawMessage `json:"input"`
	} `json:"content"`
	Usage *usage `json:"usage"`
}

func (d *decoder) plain() {
	var resp plainResponse
	if json.Unmarshal(d.buf.Bytes(), &resp) != nil {
		return
	}
	d.setUsage(resp.Usage)
	if len(resp.Choices) > 0 {
		m := resp.Choices[0].Message
		d.thinking.WriteString(m.ReasoningContent)
		d.text.WriteString(textOf(m.Content))
		for i, tc := range m.ToolCalls {
			call := d.call(i)
			call.id, call.name = tc.ID, tc.Function.Name
			call.args.WriteString(tc.Function.Arguments)
		}
	}
	for i, b := range resp.Content {
		switch b.Type {
		case "thinking":
			d.thinking.WriteString(b.Thinking)
		case "text":
			d.text.WriteString(b.Text)
		case "tool_use":
			call := d.call(i)
			call.id, call.name = b.ID, b.Name
			call.args.Write(b.Input)
		}
	}
}

// finish returns what the response gave. The tool calls come in the order of their index.
func (d *decoder) finish() answer {
	if d.stream {
		d.line(bytes.TrimRight(d.buf.Bytes(), "\r"))
	} else {
		d.plain()
	}
	out := answer{thinking: d.thinking.String(), text: d.text.String(), in: d.in, out: d.out}
	indexes := make([]int, 0, len(d.calls))
	for i := range d.calls {
		indexes = append(indexes, i)
	}
	slices.Sort(indexes)
	for _, i := range indexes {
		out.calls = append(out.calls, d.calls[i])
	}
	return out
}
