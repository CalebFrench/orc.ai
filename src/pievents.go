// This file parses a pi `--mode rpc` event stream into typed events.
//
// The stream is strict JSONL: one JSON object per record, terminated by
// LF. Records are split on LF only - byte-wise, never on the Unicode line
// or paragraph separators that are legal inside a JSON string - and a
// partial line is held until its terminator arrives.
//
// The session events are the same shapes `--mode json` streams (rpc has no
// session header), so they parse unchanged. The records that differ - the
// response to the prompt command, and the agent_settled that ends the run
// - are translated here, and only here, into the event set below; nothing
// downstream of this file knows rpc exists.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"strings"
)

// Event is one of: Raw, Text, Thinking, ToolCall, ToolResult, Done, Settled,
// PromptRejected.
type Event interface{ isEvent() }

// Raw is a record in the stream, by type and nothing else. It is emitted for
// every record before whatever that record decodes to, so a log can show what
// pi was actually doing - including the records nothing else renders, like a
// turn starting or a session settling - without printing the payloads.
type Raw struct{ Type string }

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

// Settled says pi has no remaining automatic work: the run is over, and
// nothing more will come out of it. It is the rpc answer to "may I stop
// waiting" - json mode ended the same fact with a process exit.
type Settled struct{}

// PromptRejected is pi's response that the prompt command was refused: no
// run started for it. Error is pi's reason, when it gave one.
type PromptRejected struct{ Error string }

func (e PromptRejected) String() string {
	if e.Error == "" {
		return "prompt rejected, no reason given"
	}
	return "prompt rejected: " + e.Error
}

func (Raw) isEvent()            {}
func (Text) isEvent()           {}
func (Thinking) isEvent()       {}
func (ToolCall) isEvent()       {}
func (ToolResult) isEvent()     {}
func (Done) isEvent()           {}
func (Settled) isEvent()        {}
func (PromptRejected) isEvent() {}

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
	Type string `json:"type"`
	// The response record's fields: pi's answer to a command on stdin.
	ID      string `json:"id"`
	Command string `json:"command"`
	Success bool   `json:"success"`
	Error   string `json:"error"`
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

	// Every record says what it is first, then what it has to say: the raw type
	// is what makes a filtered-out record visible at all.
	rest, err := decode(w)
	if err != nil {
		return nil, err
	}
	return append([]Event{Raw{Type: w.Type}}, rest...), nil
}

// decode is what a record has to say, once its type is known.
func decode(w wireEvent) ([]Event, error) {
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

	case "agent_settled":
		// The end of the run, rpc's way: pi will not continue automatically.
		// json mode said the same thing by exiting.
		return []Event{Settled{}}, nil

	case "response":
		// The one record rpc adds and --mode json never has: pi's answer to
		// the command the supervisor sent. A success says nothing about the
		// run - it has only just started - and renders nothing, the way the
		// json mode's session header did. A failure means the prompt was
		// refused and no run will ever start, and that is the one case the
		// run log must show.
		if w.Success {
			return nil, nil
		}
		return []Event{PromptRejected{Error: w.Error}}, nil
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
