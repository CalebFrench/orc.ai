// Package pievents parses a pi `--mode json` event stream into typed events.
package pievents

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"strings"
)

// Event is one of: Text, Thinking, ToolCall, ToolResult, Done.
type Event interface{ isEvent() }

// Text is a completed block of assistant text.
type Text struct{ Text string }

// Thinking is a completed block of assistant reasoning.
type Thinking struct{ Text string }

// ToolCall is a tool invocation requested by the model.
type ToolCall struct {
	ID   string
	Name string
	Args json.RawMessage // raw JSON; decode or pretty-print as you like
}

// ToolResult reports how a tool call went. ID matches ToolCall.ID.
type ToolResult struct {
	ID      string
	Name    string
	IsError bool
	Output  string // text content of the result, if any
}

// Done marks the end of the agent run.
type Done struct{}

func (Text) isEvent()       {}
func (Thinking) isEvent()   {}
func (ToolCall) isEvent()   {}
func (ToolResult) isEvent() {}
func (Done) isEvent()       {}

// DecodeError is yielded for a line that couldn't be parsed. It's
// non-fatal: iteration continues unless the caller breaks.
type DecodeError struct {
	Line []byte
	Err  error
}

func (e *DecodeError) Error() string { return fmt.Sprintf("pievents: %v: %s", e.Err, e.Line) }
func (e *DecodeError) Unwrap() error { return e.Err }

// Events yields typed events from r as each line arrives.
// Errors are either *DecodeError (skip-able) or a read error (final).
func Events(r io.Reader) iter.Seq2[Event, error] {
	return func(yield func(Event, error) bool) {
		br := bufio.NewReader(r)
		for {
			line, err := br.ReadBytes('\n')
			if line = bytes.TrimSpace(line); len(line) > 0 {
				evs, derr := parse(line)
				if derr != nil {
					if !yield(nil, &DecodeError{Line: line, Err: derr}) {
						return
					}
				}
				for _, ev := range evs {
					if !yield(ev, nil) {
						return
					}
				}
			}
			if err == io.EOF {
				return
			}
			if err != nil {
				yield(nil, err)
				return
			}
		}
	}
}

// ---- wire format ----

type wirePart struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type wireEvent struct {
	Type    string `json:"type"`
	Message struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	ToolCallID string `json:"toolCallId"`
	ToolName   string `json:"toolName"`
	IsError    bool   `json:"isError"`
	Result     struct {
		Content json.RawMessage `json:"content"`
	} `json:"result"`
}

func parse(line []byte) ([]Event, error) {
	var w wireEvent
	if err := json.Unmarshal(line, &w); err != nil {
		return nil, err
	}

	switch w.Type {
	case "message_end":
		if w.Message.Role != "assistant" {
			return nil, nil
		}
		var out []Event
		for _, p := range decodeParts(w.Message.Content) {
			switch p.Type {
			case "text":
				if s := strings.TrimSpace(p.Text); s != "" {
					out = append(out, Text{Text: s})
				}
			case "thinking":
				s := p.Thinking
				if s == "" {
					s = p.Text
				}
				if s = strings.TrimSpace(s); s != "" {
					out = append(out, Thinking{Text: s})
				}
			case "toolCall", "tool_use", "toolUse":
				out = append(out, ToolCall{ID: p.ID, Name: p.Name, Args: p.Arguments})
			}
		}
		return out, nil

	case "tool_execution_end":
		return []Event{ToolResult{
			ID:      w.ToolCallID,
			Name:    w.ToolName,
			IsError: w.IsError,
			Output:  joinText(w.Result.Content),
		}}, nil

	case "agent_end":
		return []Event{Done{}}, nil
	}
	return nil, nil
}

func decodeParts(raw json.RawMessage) []wirePart {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil || s == "" {
			return nil
		}
		return []wirePart{{Type: "text", Text: s}}
	}
	var parts []wirePart
	json.Unmarshal(raw, &parts)
	return parts
}

func joinText(raw json.RawMessage) string {
	var b strings.Builder
	for _, p := range decodeParts(raw) {
		if p.Type == "text" && p.Text != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(p.Text)
		}
	}
	return b.String()
}
