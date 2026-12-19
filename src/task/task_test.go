package task

import (
	"reflect"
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

func TestEncodeRoundTripDependsOn(t *testing.T) {
	in := Header{
		ID: "build-9f2c1a7b", Agent: "coder", Priority: 2,
		DependsOn: []string{"*d2e11bf5*", "complete-a-task*"},
	}
	body := []byte("body\n")

	data, err := Encode(in, body)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	// The header is what a person edits: the key is in the file, and the
	// pattern is written the way YAML reads it back rather than as an alias.
	s := string(data)
	if !strings.Contains(s, "depends-on:") {
		t.Errorf("encoded header should carry depends-on:\n%s", s)
	}

	got, gotBody := decodeForTest(t, data)
	if string(gotBody) != string(body) {
		t.Errorf("body = %q, want %q", gotBody, body)
	}
	if got.ID != in.ID || got.Agent != in.Agent || got.Priority != in.Priority {
		t.Errorf("header = %+v, want %+v", got, in)
	}
	if !reflect.DeepEqual(got.DependsOn, in.DependsOn) {
		t.Errorf("depends-on = %v, want %v", got.DependsOn, in.DependsOn)
	}
}

func TestParseDependsOn(t *testing.T) {
	in := []byte("---\n" +
		"id: waiter-1\n" +
		"agent: coder\n" +
		"priority: 1\n" +
		"depends-on:\n" +
		"  - \"*d2e11bf5*\"\n" +
		"  - complete-a-task*\n" +
		"---\nbody\n")
	h, body, err := Parse(in)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if string(body) != "body\n" {
		t.Errorf("body = %q", body)
	}
	want := []string{"*d2e11bf5*", "complete-a-task*"}
	if !reflect.DeepEqual(h.DependsOn, want) {
		t.Errorf("depends-on = %v, want %v", h.DependsOn, want)
	}
}

func TestEncodeOmitsEmptyDependsOn(t *testing.T) {
	data, err := Encode(Header{ID: "t-4", Agent: "human"}, []byte("b\n"))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if strings.Contains(string(data), "depends-on") {
		t.Errorf("no dependencies means no depends-on key:\n%s", data)
	}
}

// The decision count is what agent.maxHops is compared against, and it is the
// ticket's record rather than the server's, so the write and the read have to carry
// it unchanged.
func TestEncodeRoundTripDecisions(t *testing.T) {
	in := Header{ID: "looped-1a2b3c4d", Agent: "coder", Priority: 2, Decisions: 3}
	body := []byte("body\n")

	data, err := Encode(in, body)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if !strings.Contains(string(data), "decisions: 3") {
		t.Errorf("a count the server wrote should be in the frontmatter a person reads:\n%s", data)
	}

	got, gotBody := decodeForTest(t, data)
	if string(gotBody) != string(body) {
		t.Errorf("body = %q, want %q", gotBody, body)
	}
	if got.Decisions != 3 {
		t.Errorf("decisions = %d, want 3", got.Decisions)
	}
	if got.ID != in.ID || got.Agent != in.Agent || got.Priority != in.Priority {
		t.Errorf("header = %+v, want %+v", got, in)
	}
}

// A ticket typed by hand has no count in it. That is a ticket no model has ever been
// asked about, which reads as no decisions rather than as a file that will not parse:
// its first decision has to be countable as the first.
func TestParseTicketWithoutDecisions(t *testing.T) {
	in := []byte("---\nid: handwritten-1\nagent: coder\n---\nbody\n")

	h, body, err := Parse(in)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if string(body) != "body\n" {
		t.Errorf("body = %q", body)
	}
	if h.Decisions != 0 {
		t.Errorf("a ticket written without the count reads as %d decisions, want none", h.Decisions)
	}
}

func TestEncodeOmitsZeroDecisions(t *testing.T) {
	data, err := Encode(Header{ID: "t-6", Agent: "human"}, []byte("b\n"))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if strings.Contains(string(data), "decisions") {
		t.Errorf("a ticket decided nothing by a model needs no decisions key:\n%s", data)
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

// A cancelled run is recorded the way a timed-out one is: the field survives
// the file, so a watch that reads the history after the container is gone
// still says cancelled rather than finished.
func TestEncodeRoundTripCancelled(t *testing.T) {
	start := time.Date(2026, 11, 6, 0, 14, 3, 0, time.UTC)
	end := time.Date(2026, 11, 6, 0, 15, 5, 0, time.UTC)

	in := Header{
		ID: "cancel-me-1a2b3c4d", Agent: "coder", Priority: 5,
		History: []HistoryEntry{
			{Agent: "planner", Start: start, End: end, Exit: 0},
			{Agent: "coder", Start: end, End: end.Add(7 * time.Minute), Exit: 137, Cancelled: true},
		},
	}

	data, err := Encode(in, []byte("body\n"))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	s := string(data)
	if !strings.Contains(s, "cancelled: true") {
		t.Errorf("the cancelled entry should carry cancelled: true:\n%s", s)
	}
	if n := strings.Count(s, "cancelled"); n != 1 {
		t.Errorf("cancelled appears %d times, want 1 - the plain entry must not claim it:\n%s", n, s)
	}

	got, _ := decodeForTest(t, data)
	if len(got.History) != 2 {
		t.Fatalf("history = %+v, want 2 entries", got.History)
	}
	if !got.History[1].Cancelled {
		t.Errorf("history[1].Cancelled = false, want true")
	}
	if got.History[0].Cancelled {
		t.Errorf("history[0].Cancelled = true, want false")
	}
	if got.History[1].Exit != 137 {
		t.Errorf("history[1].Exit = %d, want 137", got.History[1].Exit)
	}
}

// A run that handed in work it called incomplete leaves that on its history entry, so
// "was this stage unfinished" is answerable from the frontmatter. False is the only
// thing written: a run that finished, and a run that never said, both leave the entry
// as it always was, which is what keeps every ticket written before the field from
// reading as anything but finished.
func TestEncodeRoundTripGoalCompleted(t *testing.T) {
	start := time.Date(2026, 11, 6, 0, 14, 3, 0, time.UTC)
	end := time.Date(2026, 11, 6, 0, 15, 5, 0, time.UTC)
	yes, no := true, false

	in := Header{
		ID: "half-a-job-1a2b3c4d", Agent: "coder", Priority: 5,
		History: []HistoryEntry{
			{Agent: "planner", Start: start, End: end, Exit: 0},
			{Agent: "coder", Start: end, End: end.Add(4 * time.Minute), Exit: 0, GoalCompleted: &no},
			{Agent: "reviewer", Start: end, End: end.Add(time.Minute), Exit: 0, GoalCompleted: &yes},
		},
	}

	data, err := Encode(in, []byte("body\n"))
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	s := string(data)
	if !strings.Contains(s, "goal_completed: false") {
		t.Errorf("the unfinished entry should carry goal_completed: false:\n%s", s)
	}
	if n := strings.Count(s, "goal_completed"); n != 1 {
		t.Errorf("goal_completed appears %d times, want 1 - neither a plain entry nor a "+
			"finished one claims it, and true writes nothing:\n%s", n, s)
	}

	got, _ := decodeForTest(t, data)
	if len(got.History) != 3 {
		t.Fatalf("history = %+v, want 3 entries", got.History)
	}
	if e := got.History[1]; e.GoalCompleted == nil || *e.GoalCompleted {
		t.Errorf("history[1].GoalCompleted = %v, want false", e.GoalCompleted)
	}
	if got.History[0].GoalCompleted != nil {
		t.Errorf("history[0].GoalCompleted = %v, want nothing on an entry that never said", *got.History[0].GoalCompleted)
	}
	// The third entry said true, which is what an absent field already means, so it
	// reads back as absent rather than as a second word for the same thing.
	if got.History[2].GoalCompleted != nil {
		t.Errorf("history[2].GoalCompleted = %v, want true read back as absent", *got.History[2].GoalCompleted)
	}
}
