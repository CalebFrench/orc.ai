package task

import (
	"bytes"
	"embed"
	"fmt"
	"text/template"
	"time"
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

// NewTicketBody renders the body a freshly created task file gets. Unknown
// fields in the template are an error rather than "<no value>".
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
	return out.Bytes(), nil
}
