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
// PromptAccepted, PromptRejected.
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

// PromptRejected is pi's response that a prompt command was refused: nothing was
// delivered for it. Error is pi's reason, when it gave one.
//
// ID is the id the command was sent with, and it is the whole of what tells one
// refusal from another. The supervisor sends three prompt commands - the run's own,
// a nudge, the deadline's ask - and the refusal of the run's own means no run ever
// started, while the refusal of one of the others is a message a busy run did not
// take, inside a run that is going and has every reason to carry on.
type PromptRejected struct {
	ID    string
	Error string
}

func (e PromptRejected) String() string {
	if e.Error == "" {
		return "prompt rejected, no reason given"
	}
	return "prompt rejected: " + e.Error
}

// PromptAccepted is pi's response that a prompt command was taken: started, queued,
// or handled by an extension. Disposition is pi's word for which - "started" for a
// run that began, "queued" for a message waiting inside a run already going, and
// "handled" for one an extension command or input handler consumed.
//
// It is an event because "a line went down the pipe" is not "the run was told". pi
// reads stdin as lines arrive rather than at turn boundaries, and answers a prompt
// that cannot be delivered with a refusal, so the only way to know an extra command
// reached the run is to read what pi said about it.
type PromptAccepted struct {
	ID          string
	Disposition string
}

func (Raw) isEvent()            {}
func (Text) isEvent()           {}
func (Thinking) isEvent()       {}
func (ToolCall) isEvent()       {}
func (ToolResult) isEvent()     {}
func (Done) isEvent()           {}
func (Settled) isEvent()        {}
func (PromptAccepted) isEvent() {}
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
	// The response record's fields: pi's answer to a command on stdin. The disposition
	// a successful prompt answer carries is what the run did with it - started, queued
	// or handled - and it is the only evidence there is that a command sent after the
	// run began was taken at all.
	ID      string `json:"id"`
	Command string `json:"command"`
	Success bool   `json:"success"`
	Error   string `json:"error"`
	Data    struct {
		Disposition string `json:"disposition"`
	} `json:"data"`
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
		// the command the supervisor sent. Both halves of the answer are the
		// supervisor's business rather than the log's, and both are keyed by
		// the id of the command they answer: a success says the message was
		// taken, and renders nothing, the way the json mode's session header
		// did; a failure says it was refused, which the run log must show,
		// and which ends the run only when the command refused was the one
		// that was to start it.
		if w.Success {
			return []Event{PromptAccepted{ID: w.ID, Disposition: w.Data.Disposition}}, nil
		}
		return []Event{PromptRejected{ID: w.ID, Error: w.Error}}, nil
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
