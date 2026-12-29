package task

import (
	"bytes"
	"embed"
	"fmt"
	"strings"
	"text/template"
	"time"
)

// PlanHeading is the heading of the section every draft ends with, and
// PlanSection is that section in full: the place a run appends its results.
//
// It is a constant rather than a line of the new-ticket template because two
// writers need it. The template ends with it, and so does every draft built from
// a body somebody handed to `task new -body` or a pipe: a draft without a Plan
// section is a draft the harness has nowhere to write its results to, which is why
// the section is not the caller's to leave out.
const (
	PlanHeading = "## Plan"
	PlanSection = PlanHeading + "\n\n_Agents append their results here as they work._\n"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// TicketData is what a new-task body template can reach: the full ID including
// its random suffix, the name as typed, and the routing the header was created
// with.
type TicketData struct {
	ID       string
	Name     string
	Agent    string
	Priority int
	Now      time.Time
}

// HasPlan reports whether body carries the Plan heading on a line of its own.
// Surrounding spaces and a CR before the newline are allowed for - the same
// heading typed on Windows is the same heading - and nothing else is: "## Planning"
// is somebody's own section, and a draft that says so still gains the one a run
// appends to.
func HasPlan(body []byte) bool {
	for _, line := range strings.Split(string(body), "\n") {
		if strings.TrimSpace(line) == PlanHeading {
			return true
		}
	}
	return false
}

// WithPlan returns body with PlanSection below it, with at least one blank line
// between the two.
//
// Nothing of body is trimmed, reflowed or rewritten: the only bytes added are the
// separator and the section, so a caller's text survives byte for byte and a draft
// written by a command is shaped like one written by hand. A body that already ends
// in a blank line is not given a second one - a heading with two blank lines over it
// is the same heading, and the text is the caller's, blank lines included. A body
// that already carries the heading comes back as it arrived, because two Plan
// sections would be two places a run could append to and one of them is wrong, and an
// empty body gets the section on its own.
func WithPlan(body []byte) []byte {
	if HasPlan(body) {
		return body
	}
	if len(body) == 0 {
		return []byte(PlanSection)
	}

	out := make([]byte, 0, len(body)+len(PlanSection)+2)
	out = append(out, body...)
	if !bytes.HasSuffix(out, []byte("\n\n")) {
		if out[len(out)-1] != '\n' { // the caller's last line has to end
			out = append(out, '\n')
		}
		out = append(out, '\n') // and the heading stands under a blank one
	}
	return append(out, PlanSection...)
}

// NewTicketBody renders the body a freshly created task file gets. Unknown
// fields in the template are an error rather than "<no value>".
//
// The template holds everything but the Plan section, which WithPlan appends: the
// section has to end a caller-written draft as well as this one, and one constant
// is the only way the two cannot drift apart.
func NewTicketBody(d TicketData) ([]byte, error) {
	const name = "templates/new.md.tmpl"

	text, err := templatesFS.ReadFile(name)
	if err != nil {
		return nil, fmt.Errorf("task: %w", err)
	}

	t, err := template.New(name).Option("missingkey=error").Parse(string(text))
	if err != nil {
		return nil, fmt.Errorf("task: %s: %w", name, err)
	}

	var out bytes.Buffer
	if err := t.Execute(&out, d); err != nil {
		return nil, fmt.Errorf("task: %s: %w", name, err)
	}
	return WithPlan(out.Bytes()), nil
}
