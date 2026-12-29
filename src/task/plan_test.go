// Every draft ends with the Plan section, whether its words came from the template
// or from a caller who had their own. The section is a constant rather than the tail
// of templates/new.md.tmpl so the two writers cannot drift, and these tests are what
// says the template still renders what it rendered when the section lived in it: the
// body is the template's own bytes, name substituted, and then the section under one
// blank line.
package task

import (
	"strings"
	"testing"
)

func TestNewTicketBodyIsTheTemplatePlusThePlanSection(t *testing.T) {
	const name = "templates/new.md.tmpl"

	text, err := templatesFS.ReadFile(name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}

	body, err := NewTicketBody(TicketData{
		ID: "t-9", Name: "login crash", Agent: "human", Priority: 5,
	})
	if err != nil {
		t.Fatalf("NewTicketBody: %v", err)
	}

	want := strings.ReplaceAll(string(text), "{{.Name}}", "login crash")
	if !strings.HasSuffix(want, "\n") {
		t.Fatalf("%s does not end with a newline; the plan separator below assumes it", name)
	}
	want += "\n" + PlanSection

	if string(body) != want {
		t.Errorf("the rendered draft body is not the template with the Plan section under it:\ngot:\n%s\nwant:\n%s", body, want)
	}
}

func TestHasPlan(t *testing.T) {
	for _, tc := range []struct {
		body string
		want bool
	}{
		{"## Plan\n", true},
		{"# title\n\n## Plan\n\nwork\n", true},
		{"## Plan\r\n", true},
		{"## Plan \n", true},
		{"## Planning\n", false},
		{"### Plan\n", false},
		{"# Plan\n", false},
		{"see the ## Plan section\n", false},
		{"", false},
	} {
		if got := HasPlan([]byte(tc.body)); got != tc.want {
			t.Errorf("HasPlan(%q) = %v, want %v", tc.body, got, tc.want)
		}
	}
}

// TestWithPlan is the shape a caller-written body is given: the section below, one
// blank line between, and nothing at all taken off what was handed over - the text
// keeps its CRLF, its trailing spaces and its last byte.
func TestWithPlan(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"no trailing newline", "# title\ntext", "# title\ntext\n\n" + PlanSection},
		{"one trailing newline", "# title\n", "# title\n\n" + PlanSection},
		{"crlf", "a\r\nb\r\n", "a\r\nb\r\n\n" + PlanSection},
		{"trailing blank lines kept", "a\n\n\n", "a\n\n\n" + PlanSection},
		{"trailing spaces kept", "a  ", "a  \n\n" + PlanSection},
		{"empty", "", PlanSection},
		{"already planned, left alone", "## Plan\n\nmine\n", "## Plan\n\nmine\n"},
	} {
		got := string(WithPlan([]byte(tc.body)))
		if got != tc.want {
			t.Errorf("%s: WithPlan(%q) = %q, want %q", tc.name, tc.body, got, tc.want)
		}
		if tc.name == "already planned, left alone" && !strings.HasPrefix(got, tc.body) {
			t.Errorf("%s: the caller's own section was rewritten: %q", tc.name, got)
		}
	}

	// The bytes handed over are the front of the answer in every case that added
	// something, which is another way of saying nothing was trimmed.
	body := []byte("# title\r\n\r\ntext with a trailing space \r\n")
	got := WithPlan(body)
	if string(got[:len(body)]) != string(body) {
		t.Errorf("WithPlan changed the body's bytes: %q starts with %q", got, body)
	}
}
