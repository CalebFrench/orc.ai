package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"unicode"

	"github.com/CalebFrench/pievents"
)

// render turns a pi `--mode json` event stream into readable log lines: text
// and thinking verbatim, tool calls and results as one-line summaries. Decode
// errors are reported on stderr and skipped.
func render(r io.Reader, w io.Writer, showThinking bool) error {
	for ev, err := range pievents.Events(r) {
		if err != nil {
			var de *pievents.DecodeError
			if errors.As(err, &de) {
				fmt.Fprintln(os.Stderr, de)
				continue
			}
			return err
		}

		switch e := ev.(type) {
		case pievents.Text:
			fmt.Fprintln(w, e.Text)
		case pievents.Thinking:
			if showThinking {
				fmt.Fprintf(w, "<thinking>\n%s\n</thinking>\n", e.Text)
			}
		case pievents.ToolCall:
			fmt.Fprintf(w, "[%s: %s]\n", e.Name, e.Args)
		case pievents.ToolResult:
			mark := "✓"
			if e.IsError {
				mark = "✗"
			}
			fmt.Fprintf(w, "[%s %s: %s]\n", e.Name, mark, oneLine(e.Output))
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
