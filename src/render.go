package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode"
)

// render turns a pi `--mode rpc` event stream into readable log lines: text
// and thinking verbatim, tool calls and results as one-line summaries, and a
// refused prompt as one line where the run is recorded. Decode errors are
// reported on stderr and skipped.
//
// onRunOver is called when the stream says nothing more will come out of
// this run: agent_settled, or a response that refused the prompt so no run
// ever starts. Ending the process from there is the caller's business;
// render keeps reading until the stream closes either way.
// render writes one run's events to w as they arrive. onRunOver is told when the run
// is over and how: settled, when pi has no automatic work left and a turn has ended -
// which is the moment to ask whether it submitted, and to nudge it if it did not - or
// refused, when the prompt was rejected and no run started at all.
func render(r io.Reader, w io.Writer, showThinking, showEvents bool, onRunOver func(settled bool)) error {
	for ev, err := range Events(r) {
		if err != nil {
			var de *DecodeError
			if errors.As(err, &de) {
				fmt.Fprintln(os.Stderr, de)
				continue
			}
			return err
		}

		switch e := ev.(type) {
		case Raw:
			// The record's type, and nothing else. Off by default: it makes a
			// log useful for working out what pi was doing and unreadable for
			// reading a run, so it is a switch rather than the shape.
			if showEvents {
				fmt.Fprintf(w, "[%s]\n", e.Type)
			}
		case Text:
			fmt.Fprintln(w, e.Text)
		case Thinking:
			if showThinking {
				fmt.Fprintf(w, "<thinking>\n%s\n</thinking>\n", e.Text)
			}
		case ToolCall:
			fmt.Fprintf(w, "[%s: %s]\n", e.Name, e.Args)
		case ToolResult:
			mark := "✓"
			if e.IsError {
				mark = "✗"
			}
			fmt.Fprintf(w, "[%s %s: %s]\n", e.Name, mark, oneLine(e.Output))
		case PromptRejected:
			// The response, and the failure it carries, in both places a
			// run is looked at: the log and the supervisor's stderr, the
			// way a decode error goes to stderr. A refused prompt must
			// not read as a silent success.
			fmt.Fprintln(os.Stderr, e)
			fmt.Fprintf(w, "%s\n", oneLine(e.String()))
			if onRunOver != nil {
				onRunOver(false) // no run started, so nothing more is coming
			}
		case Settled:
			if onRunOver != nil {
				onRunOver(true)
			}
		}
	}
	return nil
}

// oneLine escapes backslashes and every control character (\n, \t, \x00,
// \u007f, ...) so a value stays on a single line of the log. Backslashes are
// escaped first, so the output is unambiguous.
func oneLine(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case unicode.IsControl(r):
			q := strconv.Quote(string(r))  // e.g. `"\n"`
			b.WriteString(q[1 : len(q)-1]) // drop the surrounding quotes
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
