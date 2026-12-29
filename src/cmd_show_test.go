// The tests for `task show`: the ticket printed whole from every state it can
// be in, its submissions in the order they were appended and attributed to the
// runs that wrote them, -json giving the same content as one object, and the
// whole command touching nothing - not a byte of any ticket, not an mtime.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CalebFrench/task"
)

// showFixtures is a mailbox that speaks .md, which is what the resolver needs
// and what newMailbox leaves empty.
func showFixtures(t *testing.T) (*OrcAiConfig, string, string, string) {
	t.Helper()
	cfg, active, blocked, complete := newMailbox(t)
	cfg.Mailbox.TaskExt = []string{task.MarkdownSuffix}
	return cfg, active, blocked, complete
}

// writeDraft leaves an encoded <id>.md.draft in dir and answers its path.
func writeDraft(t *testing.T, dir string, header task.Header, body string) string {
	t.Helper()
	data, err := task.Encode(header, []byte(body))
	if err != nil {
		t.Fatalf("encode %s: %v", header.ID, err)
	}
	path := filepath.Join(dir, header.ID+task.MarkdownSuffix+task.DraftSuffix)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// writeWip leaves an encoded <id>.<run>.md.wip in dir - the name a claimed
// run wears - and answers its path.
func writeWip(t *testing.T, dir, id, run string, header task.Header, body string) string {
	t.Helper()
	data, err := task.Encode(header, []byte(body))
	if err != nil {
		t.Fatalf("encode %s: %v", id, err)
	}
	path := filepath.Join(dir, id+"."+run+task.MarkdownSuffix+task.WIPSuffix)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// showMust run showTask and fail the test on anything but a clean print.
func showMust(t *testing.T, cfg *OrcAiConfig, ref string, asJSON bool) string {
	t.Helper()
	var out bytes.Buffer
	code, err := showTask(cfg, ref, asJSON, &out)
	if err != nil || code != 0 {
		t.Fatalf("task show %s ended %d with %v, want 0\noutput:\n%s", ref, code, err, out.String())
	}
	return out.String()
}

func TestTaskShowDraft(t *testing.T) {
	cfg, _, blocked, _ := showFixtures(t)
	id := "write-cli-1a2b3c4d"
	writeDraft(t, blocked, task.Header{ID: id, Agent: "planner", Priority: 3},
		"# Draft of note\n\nSay something useful here.\n")

	got := showMust(t, cfg, id, false)

	for _, want := range []string{
		"id:         " + id,
		"state:      draft",
		"agent:      planner",
		"priority:   3",
		"# Draft of note",
		"Say something useful here.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("show of a draft does not contain %q:\n%s", want, got)
		}
	}
	if !strings.Contains(got, filepath.Join(blocked, id+".md.draft")) {
		t.Errorf("show of a draft does not name the file it read:\n%s", got)
	}
	// A file with no run behind it is named with no run line.
	if strings.Contains(got, "run:") {
		t.Errorf("show of an unclaimed draft prints a run line:\n%s", got)
	}
}

// A plain ticket's state is its directory: blocked is blocked, active is
// queued, complete is complete, and each directory is where the full id is
// found.
func TestTaskShowPlainStates(t *testing.T) {
	cfg, active, blocked, complete := showFixtures(t)

	for _, c := range []struct {
		dir, id, state string
	}{
		{blocked, "hold-open-1111aaaa", "blocked"},
		{active, "line-up-2222bbbb", "queued"},
		{complete, "landed-3333cccc", "complete"},
	} {
		writeTask(t, c.dir, task.Header{ID: c.id, Agent: "coder"}, "# body\n")

		got := showMust(t, cfg, c.id, false)
		if !strings.Contains(got, "state:      "+c.state) {
			t.Errorf("show of %s in %s says %q, want state %q", c.id, c.dir, got, c.state)
		}
	}
}

// A claimed run's ticket is readable under the name nobody would type: the
// show prints it as in-flight and names the run the file carries.
func TestTaskShowInFlightWip(t *testing.T) {
	cfg, active, _, _ := showFixtures(t)
	id, run := "mid-run-4d5e6f70", "85a9b4226bd8"
	writeWip(t, active, id, run, task.Header{ID: id, Agent: "coder"}, "# running work\n")

	got := showMust(t, cfg, id, false)
	for _, want := range []string{
		"state:      in-flight",
		"run:        " + run,
		"# running work",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("show of an in-flight .wip does not contain %q:\n%s", want, got)
		}
	}
	// The reference resolves to the .wip name the ticket actually wears.
	if !strings.Contains(got, filepath.Join(active, id+"."+run+".md.wip")) {
		t.Errorf("show of a .wip does not name the claimed file:\n%s", got)
	}

	// The same ticket as one object: the state and the run are fields, not
	// layout.
	var parsed struct {
		State string `json:"state"`
		Run   string `json:"run"`
		File  string `json:"file"`
	}
	if err := json.Unmarshal([]byte(showMust(t, cfg, id, true)), &parsed); err != nil {
		t.Fatalf("the JSON of a .wip does not parse: %v", err)
	}
	if parsed.State != "in-flight" || parsed.Run != run ||
		parsed.File != filepath.Join(active, id+"."+run+".md.wip") {
		t.Errorf("the JSON of a .wip = %+v, want in-flight / %s / the claimed path",
			parsed, run)
	}
}

// Two runs have submitted, and the second says its work is not finished: both
// print, in the order they were appended, each attributed to its stage and
// run, the incomplete one marked, and the ticket's own text stays ahead of
// every report instead of being swallowed by one.
func TestTaskShowSubmissionsInOrderAndAttributed(t *testing.T) {
	cfg, active, _, _ := showFixtures(t)
	id := "plan-then-code-5a6b7c8d"
	path := writeTask(t, active, task.Header{ID: id, Agent: "planner"}, "# The job\n\nPlan first.\n")

	const (
		planRun  = "1111aaaa2222"
		codeRun  = "3333bbbb4444"
		planText = "Planned: two steps."
		codeText = "Coded: one step of two."
	)
	if err := appendResults(path, "planner", planRun, planText, false); err != nil {
		t.Fatalf("first append: %v", err)
	}
	if err := appendResults(path, "coder", codeRun, codeText, true); err != nil {
		t.Fatalf("second append: %v", err)
	}

	got := showMust(t, cfg, id, false)

	for _, want := range []string{
		"submissions: 2",
		"submission 1 of 2: stage planner, run " + planRun,
		"submission 2 of 2: stage coder, run " + codeRun,
		planText,
		codeText,
		"(goal not completed)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("show of a submitted ticket does not contain %q:\n%s", want, got)
		}
	}

	// The order is the append order, and the first submission carries no mark
	// the second earned.
	iPlan := strings.Index(got, planText)
	iCode := strings.Index(got, codeText)
	if iPlan < 0 || iCode < 0 || iPlan > iCode {
		t.Errorf("submissions printed out of append order (plan at %d, code at %d):\n%s", iPlan, iCode, got)
	}
	first := got[strings.Index(got, "submission 1 of 2"):strings.Index(got, "submission 2 of 2")]
	if strings.Contains(first, "goal not completed") {
		t.Errorf("the finished submission carries the incomplete mark:\n%s", first)
	}

	// The ticket's own prose comes before the first report.
	iBody := strings.Index(got, "Plan first.")
	if iBody < 0 || iBody > iPlan {
		t.Errorf("the ticket body does not print ahead of the submissions:\n%s", got)
	}
}

// The ticket's history times the reports: a submission whose run the history
// carries prints that run's end, and one it does not carry prints no time
// rather than a guess.
func TestTaskShowSubmissionTime(t *testing.T) {
	cfg, active, _, _ := showFixtures(t)
	id := "timed-run-9e8d7c6b"
	ran := "aabbccddeeff"
	ended := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	path := writeTask(t, active, task.Header{
		ID: id, Agent: "coder",
		History: []task.HistoryEntry{{Run: ran, Agent: "coder", Start: ended.Add(-time.Hour), End: ended}},
	}, "# body\n")
	if err := appendResults(path, "coder", ran, "done\n", false); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := appendResults(path, "orc.ai (timeout)", "deadbeefcafe", "the run went quiet\n", false); err != nil {
		t.Fatalf("append: %v", err)
	}

	got := showMust(t, cfg, id, false)
	if !strings.Contains(got, "submission 1 of 2: stage coder, run "+ran+", ended 2026-03-04T05:06:07Z") {
		t.Errorf("the submission the history times does not print its run's end:\n%s", got)
	}
	second := got[strings.Index(got, "submission 2 of 2"):]
	if !strings.HasPrefix(second, "submission 2 of 2: stage orc.ai (timeout), run deadbeefcafe\n") {
		t.Errorf("a submission whose run the history lacks printed a time or lost its attribution:\n%s", second)
	}
}

// A ticket nobody has run says there are no submissions; the absence of a
// report is something the command has to be able to say.
func TestTaskShowNoSubmissionsSaysSo(t *testing.T) {
	cfg, _, blocked, _ := showFixtures(t)
	writeDraft(t, blocked, task.Header{ID: "never-run-0f0f0f0f", Agent: "human"}, "# nothing yet\n")

	got := showMust(t, cfg, "never-run-0f0f0f0f", false)
	if !strings.Contains(got, "submissions: none - no run has appended results to this ticket") {
		t.Errorf("a ticket with no submissions did not say so:\n%s", got)
	}
}

// Each depends-on reference prints with its standing: a ticket in complete/
// is met, one still in the running is not and its id is named, and a
// reference that matches no ticket is said rather than skipped.
func TestTaskShowDependencies(t *testing.T) {
	cfg, active, blocked, complete := showFixtures(t)
	writeTask(t, complete, task.Header{ID: "design-done-1111aaaa", Agent: "planner"}, "done\n")
	writeTask(t, active, task.Header{ID: "build-now-2222bbbb", Agent: "coder"}, "running\n")
	writeTask(t, blocked, task.Header{
		ID: "waits-on-two-3333cccc", Agent: "coder",
		DependsOn: []string{"design-done-1111aaaa", "build-now-2222bbbb", "ghost-*"},
	}, "# waiting\n")

	got := showMust(t, cfg, "waits-on-two-3333cccc", false)

	verdicts := dependencyVerdicts(got)
	for ref, want := range map[string]string{
		"design-done-1111aaaa": "met",
		"build-now-2222bbbb":   "not met: build-now-2222bbbb",
		"ghost-*":              "matches no ticket, so it waits for nobody",
	} {
		if verdicts[ref] != want {
			t.Errorf("the verdict of %s = %q, want %q\n%s", ref, verdicts[ref], want, got)
		}
	}
}

// dependencyVerdicts reads the verdict column off the depends-on block: one
// indented line per reference, so a test can ask what a reference was said to
// be without guessing how many spaces the alignment used.
func dependencyVerdicts(show string) map[string]string {
	verdicts := map[string]string{}
	for _, line := range strings.Split(show, "\n") {
		trim := strings.TrimSpace(line)
		if !strings.HasPrefix(line, "  ") || trim == "" {
			continue
		}
		ref := strings.Fields(trim)[0]
		verdicts[ref] = strings.TrimSpace(strings.TrimPrefix(trim, ref))
	}
	return verdicts
}

// A depends-on reference carrying another project's name on the front of it
// matches no ticket in this mailbox, and "matches nothing" is the watcher's
// answer for "waits on nobody" - which is exactly why the gate refuses such a
// ticket instead of starting it. show says that about the line rather than the
// sentence a pattern written before its dependency was drafted earns.
func TestTaskShowDependencyNamingAProject(t *testing.T) {
	cfg, _, blocked, _ := showFixtures(t)
	writeTask(t, blocked, task.Header{
		ID:        "prefixed-dep-1a2b3c4d",
		Agent:     "coder",
		DependsOn: []string{"other:wrote-first-5555aaaa", "ghost-*"},
	}, "# waiting on a project\n")

	verdicts := dependencyVerdicts(showMust(t, cfg, "prefixed-dep-1a2b3c4d", false))

	prefixed := verdicts["other:wrote-first-5555aaaa"]
	if !strings.Contains(prefixed, "names a project") || !strings.Contains(prefixed, "no other project") {
		t.Errorf("a reference naming a project was not refused in prose: %q", prefixed)
	}
	if strings.Contains(prefixed, "waits for nobody") && !strings.Contains(prefixed, "rather than run it") {
		t.Errorf("a reference the gate refuses was explained as waiting on nobody: %q", prefixed)
	}
	// The other reference keeps the verdict it earned: the project-prefixed one
	// is a different fault, not a different reading of the mailbox.
	if want := "matches no ticket, so it waits for nobody"; verdicts["ghost-*"] != want {
		t.Errorf("the verdict of ghost-* = %q, want %q", verdicts["ghost-*"], want)
	}

	// The JSON shape does not change for this: the ref carries the colon and ids
	// is empty, which is what it says about any unresolved reference.
	var parsed struct {
		DependsOn []struct {
			Ref string            `json:"ref"`
			IDs []json.RawMessage `json:"ids"`
		} `json:"depends_on"`
	}
	if err := json.Unmarshal([]byte(showMust(t, cfg, "prefixed-dep-1a2b3c4d", true)), &parsed); err != nil {
		t.Fatalf("the -json output does not parse: %v", err)
	}
	if len(parsed.DependsOn) != 2 || parsed.DependsOn[0].Ref != "other:wrote-first-5555aaaa" ||
		parsed.DependsOn[0].IDs == nil || len(parsed.DependsOn[0].IDs) != 0 {
		t.Errorf("the JSON of a project-prefixed reference = %+v, want the ref and an empty ids array", parsed.DependsOn)
	}
}

// A pattern that matches more than one ticket is refused, and the refusal
// lists the full id of each so the next attempt can copy one.
func TestTaskShowAmbiguousPattern(t *testing.T) {
	cfg, _, blocked, _ := showFixtures(t)
	first, second := "pick-a-1111aaaa", "pick-b-2222bbbb"
	writeDraft(t, blocked, task.Header{ID: first, Agent: "coder"}, "one\n")
	writeDraft(t, blocked, task.Header{ID: second, Agent: "coder"}, "two\n")

	var out bytes.Buffer
	code, err := showTask(cfg, "pick-*", false, &out)
	if code == 0 || err == nil {
		t.Fatalf("an ambiguous pattern was shown (code %d, err %v, output %q), want a refusal", code, err, out.String())
	}
	msg := err.Error()
	for _, want := range []string{"pick-a-1111aaaa", "pick-b-2222bbbb"} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal of pick-* does not list %s:\n%s", want, msg)
		}
	}
	if out.Len() != 0 {
		t.Errorf("a refused show printed %q on stdout, want nothing", out.String())
	}
}

// A reference that matches nothing names the directories it searched.
func TestTaskShowNoMatchNamesDirectories(t *testing.T) {
	cfg, active, blocked, complete := showFixtures(t)

	var out bytes.Buffer
	code, err := showTask(cfg, "nowhere-99999999", false, &out)
	if code == 0 || err == nil {
		t.Fatalf("a reference matching nothing printed (code %d, err %v), want a refusal", code, err)
	}
	for _, dir := range []string{blocked, active, complete} {
		if !strings.Contains(err.Error(), dir) {
			t.Errorf("the refusal does not name the searched directory %s:\n%s", dir, err)
		}
	}
}

// A file whose frontmatter cannot be parsed is a refusal that names the file,
// not a half-printed ticket.
func TestTaskShowUnreadableTicket(t *testing.T) {
	cfg, _, blocked, _ := showFixtures(t)
	path := filepath.Join(blocked, "broken-front-12345678.md")
	if err := os.WriteFile(path, []byte("---\nagent: coder\nno closing fence\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	var out bytes.Buffer
	code, err := showTask(cfg, "broken-front-12345678", false, &out)
	if code == 0 || err == nil {
		t.Fatalf("an unparseable ticket printed (code %d, err %v), want a refusal", code, err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("the refusal does not name the file it could not read:\n%s", err)
	}
}

// cutWriter is an output that stops answering part-way through - the pipe that
// closed, the disk that filled - after letting keep bytes through.
type cutWriter struct {
	keep  int
	wrote int
}

func (c *cutWriter) Write(p []byte) (int, error) {
	if c.wrote >= c.keep {
		return 0, io.ErrClosedPipe
	}
	n := min(len(p), c.keep-c.wrote)
	c.wrote += n
	if n < len(p) {
		return n, io.ErrShortWrite
	}
	return n, nil
}

// A print that could not be finished is not a print. Both output modes have to
// come back non-zero with the reason, because the code is all a caller over a
// network has, and 0 beside half a document tells it the ticket arrived.
func TestTaskShowAFailedPrintIsNotAPrint(t *testing.T) {
	cfg, active, _, _ := showFixtures(t)
	id, run := "half-shown-12340000", "abcdef012345"
	path := writeTask(t, active, task.Header{
		ID: id, Agent: "coder",
		History: []task.HistoryEntry{{
			Run: run, Agent: "coder",
			Start: time.Unix(0, 0).UTC(), End: time.Unix(60, 0).UTC(),
		}},
	}, "# a body long enough to be worth writing out\n\nand a paragraph after it\n")
	if err := appendResults(path, "coder", run, "the report, also long enough to matter\n", false); err != nil {
		t.Fatalf("append: %v", err)
	}

	for _, asJSON := range []bool{false, true} {
		mode := "prose"
		if asJSON {
			mode = "JSON"
		}
		out := &cutWriter{keep: 8}
		code, err := showTask(cfg, id, asJSON, out)
		if code == 0 || err == nil {
			t.Errorf("a %s print that stopped after %d bytes ended %d with %v, want a non-zero code and a reason",
				mode, out.wrote, code, err)
			continue
		}
		if !strings.Contains(err.Error(), id) {
			t.Errorf("the refusal of a failed %s print does not name the ticket: %v", mode, err)
		}
		if !errors.Is(err, io.ErrShortWrite) && !errors.Is(err, io.ErrClosedPipe) {
			t.Errorf("the refusal of a failed %s print is %v, want the write failure behind it", mode, err)
		}
	}
}

// The JSON shape, round trip: a body holding markdown, CRLF line endings and
// a `---` line of its own survives as one string; the `---` lines that are
// not submissions do not split it; the one report that is a submission comes
// back with its stage, run, time and verbatim text.
func TestTaskShowJSONRoundTrip(t *testing.T) {
	cfg, active, _, _ := showFixtures(t)
	id, run := "crlf-ticket-76543210", "feedfacecafe"
	ended := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)

	body := "# Title\r\n\r\nA *markdown* body with <angles> & \"quotes\".\r\n\r\n---\r\n\r\n" +
		"A horizontal rule, not a submission.\r\n\r\n```\r\n---\r\n```\r\n"
	path := writeTask(t, active, task.Header{
		ID: id, Agent: "coder", Priority: 2,
		History: []task.HistoryEntry{{Run: run, Agent: "coder", Start: ended.Add(-time.Minute), End: ended}},
	}, body)
	if err := appendResults(path, "coder", run, "Report line one.\n\nReport line with a --- inside.\n", true); err != nil {
		t.Fatalf("append: %v", err)
	}

	got := showMust(t, cfg, id, true)

	var parsed struct {
		ID       string `json:"id"`
		State    string `json:"state"`
		File     string `json:"file"`
		Agent    string `json:"agent"`
		Priority int    `json:"priority"`
		Depends  []struct {
			Ref string `json:"ref"`
			IDs []struct {
				ID  string `json:"id"`
				Met bool   `json:"met"`
			} `json:"ids"`
		} `json:"depends_on"`
		Body string `json:"body"`
		Subs []struct {
			Stage            string  `json:"stage"`
			Run              string  `json:"run"`
			Time             *string `json:"time"`
			GoalNotCompleted bool    `json:"goal_not_completed"`
			Text             string  `json:"text"`
		} `json:"submissions"`
	}
	dec := json.NewDecoder(strings.NewReader(got))
	if err := dec.Decode(&parsed); err != nil {
		t.Fatalf("the -json output is not one JSON object: %v\n%s", err, got)
	}
	if dec.More() {
		t.Errorf("the -json output holds more than one value:\n%s", got)
	}

	if parsed.ID != id || parsed.State != "queued" || parsed.Agent != "coder" || parsed.Priority != 2 {
		t.Errorf("the JSON header = %+v, want %s / queued / coder / 2",
			parsed, id)
	}
	if parsed.File != filepath.Join(active, id+".md") {
		t.Errorf("the JSON file = %q", parsed.File)
	}
	if parsed.Depends == nil || len(parsed.Depends) != 0 {
		t.Errorf("a ticket with no dependencies printed depends_on %#v, want an empty array", parsed.Depends)
	}
	if !strings.Contains(got, `"depends_on": []`) || !strings.Contains(got, `"submissions": [`) {
		t.Errorf("the empty depends_on or the submissions array is missing:\n%s", got)
	}

	if parsed.Body != body {
		t.Errorf("the CRLF body did not round trip, got %q want %q", parsed.Body, body)
	}

	// Exactly the one real submission: the body's own `---` lines, CRLF or
	// fenced, are ticket text and not reports.
	if len(parsed.Subs) != 1 {
		t.Fatalf("the JSON carries %d submissions, want exactly 1:\n%s", len(parsed.Subs), got)
	}
	s := parsed.Subs[0]
	if s.Stage != "coder" || s.Run != run || !s.GoalNotCompleted {
		t.Errorf("the submission attribution = %+v, want coder / %s / incomplete", s, run)
	}
	if s.Text != "Report line one.\n\nReport line with a --- inside." {
		t.Errorf("the submission text did not round trip: %q", s.Text)
	}
	if s.Time == nil || *s.Time != "2026-06-07T08:09:10Z" {
		t.Errorf("the submission time = %v, want the history run's end", s.Time)
	}
	// The report's own `---` line did not split it, and the HTML characters
	// of the body came out as themselves rather than backslash-u escapes.
	if strings.Contains(got, `\u003c`) || strings.Contains(got, `\u003e`) || strings.Contains(got, `\u0026`) {
		t.Errorf("the JSON escaped markdown text as HTML:\n%s", got)
	}
}

// The JSON of a ticket with no submissions carries an empty submissions array
// and the body whole, `---` lines included: machine callers get "none" as a
// value, not as a missing key.
func TestTaskShowJSONNoSubmissions(t *testing.T) {
	cfg, _, blocked, _ := showFixtures(t)
	writeDraft(t, blocked, task.Header{ID: "bare-draft-abcdef01", Agent: "human"},
		"# Bare\n\n---\n\nNothing ran.\n")

	got := showMust(t, cfg, "bare-draft-abcdef01", true)

	var parsed struct {
		State       string            `json:"state"`
		Depends     []json.RawMessage `json:"depends_on"`
		Body        string            `json:"body"`
		Submissions []json.RawMessage `json:"submissions"`
	}
	if err := json.Unmarshal([]byte(got), &parsed); err != nil {
		t.Fatalf("the -json output does not parse: %v\n%s", err, got)
	}
	if parsed.State != "draft" {
		t.Errorf("state = %q, want draft", parsed.State)
	}
	if parsed.Submissions == nil || len(parsed.Submissions) != 0 {
		t.Errorf("submissions = %v, want an empty array", parsed.Submissions)
	}
	if parsed.Depends == nil {
		t.Errorf("depends_on is missing, which a machine caller reads as a shape change")
	}
	if parsed.Body != "# Bare\n\n---\n\nNothing ran.\n" {
		t.Errorf("a body with a --- line did not round trip whole: %q", parsed.Body)
	}
}

// The command reads; the mailbox stays byte-identical and mtime-identical,
// across every state and both output modes.
func TestTaskShowWritesNothing(t *testing.T) {
	cfg, active, blocked, complete := showFixtures(t)
	draftID, plainID, wipID, wipRun := "keep-draft-11110000", "keep-plain-22220000", "keep-wip-33330000", "444455556666"

	writeDraft(t, blocked, task.Header{ID: draftID, Agent: "human"}, "draft body\n")
	plain := writeTask(t, active, task.Header{ID: plainID, Agent: "coder"}, "plain body\n")
	if err := appendResults(plain, "coder", "777788889999", "a report\n", false); err != nil {
		t.Fatalf("append: %v", err)
	}
	writeWip(t, active, wipID, wipRun, task.Header{ID: wipID, Agent: "coder"}, "wip body\n")
	writeTask(t, complete, task.Header{ID: "keep-done-55550000", Agent: "coder"}, "done body\n")

	before := mailboxFingerprint(t, blocked, active, complete)

	for _, ref := range []string{draftID, plainID, wipID, "keep-done-55550000"} {
		for _, asJSON := range []bool{false, true} {
			showMust(t, cfg, ref, asJSON)
		}
	}

	if after := mailboxFingerprint(t, blocked, active, complete); after != before {
		t.Errorf("task show changed the mailbox; before:\n%s\nafter:\n%s", before, after)
	}
}

// mailboxFingerprint is every file under the given directories with its size,
// mtime and contents - bytes first, since an mtime alone can survive a
// same-second rewrite while the contents cannot.
func mailboxFingerprint(t *testing.T, dirs ...string) string {
	t.Helper()
	var b strings.Builder
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir %s: %v", dir, err)
		}
		for _, e := range entries {
			path := filepath.Join(dir, e.Name())
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			fi, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat %s: %v", path, err)
			}
			fmt.Fprintf(&b, "%s | %d | %s | %q\n", path, fi.ModTime().UnixNano(), fi.Mode(), string(data))
		}
	}
	return b.String()
}

// The dispatch end, run in a child because the command takes its exit code out
// with os.Exit: a printed ticket ends 0 on stdout, a reference that matches
// nothing ends non-zero with the reason on stderr, and the usage lists show.
func TestTaskShowCommandLineInChild(t *testing.T) {
	root := t.TempDir()
	writeProjectFile(t, root)
	blocked := blockedOf(root)
	id := "child-show-99887766"
	path := filepath.Join(blocked, id+".md")
	data, err := task.Encode(task.Header{ID: id, Agent: "coder"}, []byte("# shown\n"))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := appendResults(path, "planner", "aabbccddeeff", "the one report\n", false); err != nil {
		t.Fatalf("append: %v", err)
	}

	got := runLineInChild(t, root, nil, "task", "show", id)
	if !got.returned {
		t.Fatal("orc.ai task show did not come back")
	}
	if got.code != 0 {
		t.Fatalf("orc.ai task show %s ended %d with stderr %q, want 0", id, got.code, got.stderr)
	}
	for _, want := range []string{"state:      blocked", "# shown", "submission 1 of 1: stage planner, run aabbccddeeff"} {
		if !strings.Contains(got.stdout, want) {
			t.Errorf("orc.ai task show stdout does not contain %q:\n%s", want, got.stdout)
		}
	}

	got = runLineInChild(t, root, nil, "task", "show", "nowhere-*")
	if !got.returned {
		t.Fatal("orc.ai task show with a dead reference did not come back")
	}
	if got.code == 0 {
		t.Errorf("a reference matching nothing ended 0 with stdout %q, want non-zero", got.stdout)
	}
	if !strings.Contains(got.stderr, "nowhere-*") || !strings.Contains(got.stderr, blocked) {
		t.Errorf("the refusal names neither the reference nor the searched directory:\n%s", got.stderr)
	}

	got = runLineInChild(t, root, nil, "task", "show")
	if !got.returned || got.code != 2 {
		t.Errorf("orc.ai task show with no reference ended %d, want 2 (stderr %q)", got.code, got.stderr)
	}
}
