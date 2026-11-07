package task

import (
	"strings"
	"testing"
	"time"
)

func TestEncodeRoundTrip(t *testing.T) {
	start := time.Date(2026, 11, 6, 0, 14, 3, 0, time.UTC)
	end := time.Date(2026, 11, 6, 0, 16, 52, 0, time.UTC)

	in := Header{
		ID: "login-crash-a3f19c2b", Agent: "reviewer", Priority: 3,
		History: []HistoryEntry{
			{Agent: "planner", Start: start, End: end, Exit: 0},
			{Agent: "implementer", Start: end, End: end.Add(9 * time.Minute), Exit: 1},
		},
	}
	body := []byte("# login crash\n\ndone when: no more panics\n")

	data, err := Encode(in, body)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	got, gotBody := decodeForTest(t, data)
	if string(gotBody) != string(body) {
		t.Errorf("body = %q, want %q", gotBody, body)
	}
	if len(got.History) != len(in.History) {
		t.Fatalf("history = %+v, want %+v", got.History, in.History)
	}
	for i := range in.History {
		if got.History[i] != in.History[i] {
			t.Errorf("history[%d] = %+v, want %+v", i, got.History[i], in.History[i])
		}
	}
	if got.ID != in.ID || got.Agent != in.Agent || got.Priority != in.Priority {
		t.Errorf("header = %+v, want %+v", got, in)
	}
}

// decodeForTest reads a task file the way a reader would: ParseFrontmatter
// fills the header (task.Parse itself is not implemented yet).
func decodeForTest(t *testing.T, data []byte) (Header, []byte) {
	t.Helper()
	h := Header{}
	body, err := ParseFrontmatter(data, &h)
	if err != nil {
		t.Fatalf("ParseFrontmatter: %v\n%s", err, data)
	}
	return h, body
}

func TestEncodeLayout(t *testing.T) {
	h := Header{ID: "t-1", Agent: "human", Priority: 5,
		History: []HistoryEntry{{Agent: "planner",
			Start: time.Unix(0, 0).UTC(), End: time.Unix(60, 0).UTC(), Exit: 0}}}

	data, err := Encode(h, []byte("body\n"))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	s := string(data)

	if !strings.HasPrefix(s, "---\n") {
		t.Errorf("must open with a --- line:\n%s", s)
	}
	if !strings.Contains(s, "\n  - {agent: planner,") {
		t.Errorf("history items should be flow style at 2-space indent:\n%s", s)
	}
	if !strings.HasSuffix(s, "\n---\nbody\n") {
		t.Errorf("body must follow the closing --- verbatim:\n%s", s)
	}
}

func TestEncodeOmitsEmptyHistory(t *testing.T) {
	data, err := Encode(Header{ID: "t-2", Agent: "human", Priority: 5}, []byte("b\n"))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if strings.Contains(string(data), "history") {
		t.Errorf("no history means no history key:\n%s", data)
	}
}

func TestNewTicketBody(t *testing.T) {
	body, err := NewTicketBody(TicketData{
		ID: "t-3", Name: "login crash", Agent: "human", Priority: 5,
		Now: time.Date(2026, 11, 6, 1, 13, 22, 0, time.UTC),
	})
	if err != nil {
		t.Fatalf("NewTicketBody: %v", err)
	}
	s := string(body)

	if !strings.HasPrefix(s, "# login crash\n") {
		t.Errorf("body should open with the name as a heading:\n%s", s)
	}
	for _, section := range []string{"## Description", "## Acceptance criteria", "## Plan"} {
		if !strings.Contains(s, section) {
			t.Errorf("ticket is missing %q:\n%s", section, s)
		}
	}
	if strings.Contains(s, "Opened") {
		t.Errorf("the ## Plan section is an append target; no footer:\n%s", s)
	}
	if strings.Contains(s, "t-3") {
		t.Errorf("the id belongs in frontmatter only:\n%s", s)
	}
	if strings.Contains(s, "<no value>") {
		t.Errorf("template referenced a missing field:\n%s", s)
	}
}
