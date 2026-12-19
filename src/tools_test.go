package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/CalebFrench/task"
)

const submitID = "login-crash-aaaaaaaa"

// submitFixture builds a config whose one task is claimed and running, by the same
// moves the mailbox makes: parked in blocked, moved in, then frozen and published
// as <task id>.<run id>.md.wip. That is the only state a submission is accepted
// for, so the run id it returns is the one in that filename.
func submitFixture(t *testing.T) (*OrcAiConfig, string, string, *submissions) {
	t.Helper()
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if err := os.MkdirAll(cfg.Mailbox.Blocked, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	parked := filepath.Join(cfg.Mailbox.Blocked, submitID+".md")
	body := "---\nid: " + submitID + "\nagent: planner\npriority: 5\n---\n" +
		"## Plan\n\n- restart auth\n"
	if err := os.WriteFile(parked, []byte(body), 0o644); err != nil {
		t.Fatalf("write task: %v", err)
	}

	if parked, err = moveTask(parked, cfg.Mailbox.Active, cfg.Mailbox.TaskExt); err != nil {
		t.Fatalf("moveTask: %v", err)
	}

	run, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}

	frozen, err := freeze(parked, cfg.Mailbox.Active, run, cfg.Mailbox.TaskExt)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}

	path, err := unfreeze(frozen, submitID+"."+run+".md"+task.WIPSuffix)
	if err != nil {
		t.Fatalf("unfreeze: %v", err)
	}
	return cfg, path, run, newSubmissions()
}

// submitted is what one accepted submission leaves at the end of the file: a rule,
// the heading naming the agent and the run, then the results.
func submitted(run, results string) string {
	return "\n---\n\n# planner - " + run + "\n\n" + results + "\n"
}

// submittedUnfinished is the same with the run's claim on its face: the heading of its
// own entry says the goal was not completed, so a person reading the file sees it
// without reading prose.
func submittedUnfinished(run, results string) string {
	return "\n---\n\n# planner - " + run + " (goal not completed)\n\n" + results + "\n"
}

// submitting is a submission as a run that answers both arguments sends it: results,
// and the claim about them. A call that leaves the claim out is built by hand, because
// that is the one case the tool has to refuse.
func submitting(results string, goalCompleted bool) submitResultsIn {
	return submitResultsIn{Results: results, GoalCompleted: &goalCompleted}
}

// oneProject is what a submission has to be told which project it belongs to when there is
// only one project to belong to: the config it is given, for every run. A server that watches
// a list answers this from the record a claim leaves; a test with one mailbox has nothing to
// choose, and says so rather than passing nil and hoping.
func oneProject(cfg *OrcAiConfig) runConfig {
	return func(string) (*OrcAiConfig, error) { return cfg, nil }
}

func call(t *testing.T, cfg *OrcAiConfig, run string, submissions *submissions, in submitResultsIn) submitResultsOut {
	t.Helper()
	_, out, err := submitResultsHandler(oneProject(cfg), run, submissions)(context.Background(), nil, in)
	if err != nil {
		t.Fatalf("handler returned a Go error: %v", err)
	}
	return out
}

func TestSubmitResultsAppends(t *testing.T) {
	cfg, path, run, submissions := submitFixture(t)

	if !task.ValidRunID(run) {
		t.Fatalf("run = %q, not a run id", run)
	}
	if want := submitID + "." + run + ".md" + task.WIPSuffix; filepath.Base(path) != want {
		t.Fatalf("running file = %q, want %q", filepath.Base(path), want)
	}

	out := call(t, cfg, run, submissions, submitting("Restarted auth. Root cause: an expired token.", true))
	if !out.Success || out.Error != "" {
		t.Fatalf("submit failed: %+v", out)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	text := string(data)

	if !strings.Contains(text, "## Plan\n\n- restart auth\n") {
		t.Errorf("the original task text should still be there:\n%s", text)
	}
	if want := submitted(run, "Restarted auth. Root cause: an expired token."); !strings.HasSuffix(text, want) {
		t.Errorf("results should be appended under a rule and a heading, got tail %q", text[len(text)-90:])
	}

	// A run gets one submission, so a second call changes nothing. Note "\n---\n"
	// also matches the closing frontmatter fence, so the checks below are about the
	// submissions themselves.
	out = call(t, cfg, run, submissions, submitting("Actually, one more thing.", true))
	if out.Success || !strings.Contains(out.Error, "a run gets one") {
		t.Errorf("second submit should be refused: %+v", out)
	}

	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(data) != text {
		t.Errorf("the refused submission changed the file:\n%s", data)
	}
	if strings.Contains(string(data), "one more thing") {
		t.Errorf("the refused submission wrote into the task:\n%s", data)
	}

	// The header still parses, so the task is still routable.
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("parse after submit: %v\n%s", err, data)
	}
	if header.ID != submitID || header.Agent != "planner" {
		t.Errorf("header changed: %+v", header)
	}
}

// The run header decides the task, and a call that doesn't match a live run is
// refused rather than guessed at.
func TestSubmitResultsRunIdentification(t *testing.T) {
	t.Run("no run id at all", func(t *testing.T) {
		cfg, path, _, submissions := submitFixture(t)

		out := call(t, cfg, "", submissions, submitting("done", true))
		if out.Success || !strings.Contains(out.Error, "no run id") {
			t.Errorf("out = %+v", out)
		}
		assertUnchanged(t, path)
	})

	t.Run("a run that isn't in flight", func(t *testing.T) {
		cfg, path, run, submissions := submitFixture(t)

		// The container exited and the file went back to blocked, the way the
		// runner does it.
		if _, err := moveTask(path, cfg.Mailbox.Blocked, cfg.Mailbox.TaskExt); err != nil {
			t.Fatalf("moveTask: %v", err)
		}

		out := call(t, cfg, run, submissions, submitting("done", true))
		if out.Success || !strings.Contains(out.Error, "nothing is running") {
			t.Errorf("out = %+v", out)
		}
	})

	// A run that has finished cannot submit again, and the next attempt at the same
	// task gets a run id of its own rather than a higher number.
	t.Run("the run before this one", func(t *testing.T) {
		cfg, path, first, submissions := submitFixture(t)

		parked, err := moveTask(path, cfg.Mailbox.Blocked, cfg.Mailbox.TaskExt)
		if err != nil {
			t.Fatalf("moveTask: %v", err)
		}
		if want := submitID + ".md"; filepath.Base(parked) != want {
			t.Fatalf("the run id should not outlive the run: %s", parked)
		}

		second, err := task.NewRunID()
		if err != nil {
			t.Fatalf("NewRunID: %v", err)
		}
		frozen, err := freeze(parked, cfg.Mailbox.Active, second, cfg.Mailbox.TaskExt)
		if err != nil {
			t.Fatalf("freeze: %v", err)
		}
		claim, err := unfreeze(frozen, submitID+"."+second+".md"+task.WIPSuffix)
		if err != nil {
			t.Fatalf("unfreeze: %v", err)
		}

		out := call(t, cfg, first, submissions, submitting("done", true))
		if out.Success || !strings.Contains(out.Error, "nothing is running") {
			t.Errorf("the finished run should be refused: %+v", out)
		}
		assertUnchanged(t, claim)

		out = call(t, cfg, second, submissions, submitting("done", true))
		if !out.Success {
			t.Errorf("the live run should still be able to submit: %+v", out)
		}
	})

	t.Run("a run id that was never handed out", func(t *testing.T) {
		cfg, path, _, submissions := submitFixture(t)

		out := call(t, cfg, "planner:1", submissions, submitting("done", true))
		if out.Success || !strings.Contains(out.Error, "nothing is running") {
			t.Errorf("out = %+v", out)
		}
		assertUnchanged(t, path)
	})

	// A task in flight that names no agent has been rewritten under us, and results
	// filed under a blank name are worse than no results.
	t.Run("a task that lost its agent", func(t *testing.T) {
		cfg, path, run, submissions := submitFixture(t)

		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		cleared := strings.Replace(string(data), "agent: planner", "agent:", 1)
		if err := os.WriteFile(path, []byte(cleared), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}

		out := call(t, cfg, run, submissions, submitting("done", true))
		if out.Success || !strings.Contains(out.Error, "names no agent") {
			t.Errorf("out = %+v", out)
		}
		assertUnchanged(t, path)
	})
}

func TestSubmitResultsRefusals(t *testing.T) {
	t.Run("empty results", func(t *testing.T) {
		cfg, path, run, submissions := submitFixture(t)

		out := call(t, cfg, run, submissions, submitting("   \n", true))
		if out.Success || !strings.Contains(out.Error, "empty") {
			t.Errorf("out = %+v", out)
		}
		assertUnchanged(t, path)
	})

	// A submission with no claim is built by hand here: over the wire the schema refuses
	// one before the handler runs (TestSubmitOverHTTPRequiresGoalCompleted), and what
	// reaches the handler is a null, which a pointer accepts and this refuses. Both name
	// the argument, and both write nothing.
	t.Run("no goal_completed", func(t *testing.T) {
		cfg, path, run, submissions := submitFixture(t)

		out := call(t, cfg, run, submissions, submitResultsIn{Results: "done"})
		if out.Success || !strings.Contains(out.Error, "goal_completed") {
			t.Errorf("a submission with no goal_completed should be refused by name: %+v", out)
		}
		assertUnchanged(t, path)

		if submissions.has(run) {
			t.Error("a refused submission should not have spent the run's one")
		}
	})
}

// The tracker is the state in between the submission, which arrives during the run, and
// the history entry, which is written when the run ends. It answers what the run claimed
// and, for a run that never submitted, nothing at all.
func TestSubmissionsKeepsTheClaimForTheLengthOfTheRun(t *testing.T) {
	s := newSubmissions()

	if completed, submitted := s.goalCompleted("absent"); submitted || completed {
		t.Errorf("goalCompleted = (%t, %t) for a run that never submitted", completed, submitted)
	}
	if s.has("absent") {
		t.Error("a run that never submitted is not one that did")
	}

	if !s.take("a-run", false) {
		t.Fatal("the first submission is never refused")
	}
	if s.take("a-run", true) {
		t.Error("a run gets one submission, whatever it claims the second time")
	}
	if completed, submitted := s.goalCompleted("a-run"); !submitted || completed {
		t.Errorf("goalCompleted = (%t, %t), want the false the run sent", completed, submitted)
	}

	// A write that failed hands the submission back, and the claim with it: the run is
	// about to send both again.
	s.release("a-run")
	if s.has("a-run") {
		t.Error("release should hand the submission back")
	}
	if _, submitted := s.goalCompleted("a-run"); submitted {
		t.Error("release should hand the claim back with it")
	}
	if !s.take("a-run", true) {
		t.Error("a run whose write failed gets its one submission back")
	}
	if completed, submitted := s.goalCompleted("a-run"); !submitted || !completed {
		t.Errorf("goalCompleted = (%t, %t), want the true it sent on the retry", completed, submitted)
	}
}

// A run that hands in work it calls incomplete says so in the submission, and the claim
// is written where a person reading the ticket sees it: in the heading of that entry.
// It is also kept for the length of the run, which is where the history entry written
// when the run ends asks it.
func TestSubmitResultsMarksAnUnfinishedSubmission(t *testing.T) {
	cfg, path, run, submissions := submitFixture(t)

	results := "The parser is done. The tests are not: out of time."
	out := call(t, cfg, run, submissions, submitting(results, false))
	if !out.Success || out.Error != "" {
		t.Fatalf("submit failed: %+v", out)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if want := submittedUnfinished(run, results); !strings.HasSuffix(string(data), want) {
		t.Errorf("the heading should carry the claim, got the tail %q", tail(string(data), 120))
	}

	goalCompleted, submitted := submissions.goalCompleted(run)
	if !submitted {
		t.Fatal("the tracker does not know the run submitted")
	}
	if goalCompleted {
		t.Error("the tracker lost the claim: goal_completed = true, want false")
	}
}

// A finished run's submission marks nothing, in either place: true is what an absent
// field has always meant on a ticket, which is what keeps every ticket written before
// this argument from reading as anything but finished.
func TestSubmitResultsFinishedSubmissionMarksNothing(t *testing.T) {
	cfg, path, run, submissions := submitFixture(t)

	results := "Restarted auth, with a regression test."
	out := call(t, cfg, run, submissions, submitting(results, true))
	if !out.Success || out.Error != "" {
		t.Fatalf("submit failed: %+v", out)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if want := submitted(run, results); !strings.HasSuffix(string(data), want) {
		t.Errorf("a finished submission should write the plain heading, got the tail %q",
			tail(string(data), 120))
	}
	if strings.Contains(string(data), "goal") {
		t.Errorf("a finished submission should write nothing new:\n%s", data)
	}

	goalCompleted, submitted := submissions.goalCompleted(run)
	if !submitted || !goalCompleted {
		t.Errorf("goalCompleted = (%t, %t), want the run to have said it finished", goalCompleted, submitted)
	}
}

// The heading is written when the submission arrives and the history entry when the run
// ends, so a server that comes back between the two loses only the copy the entry would
// have carried. The claim stays in the body, where a person reads it.
func TestARestartKeepsTheHeadingAndLosesTheFrontmatter(t *testing.T) {
	cfg, path, run, submissions := submitFixture(t)

	results := "Filed, and then the server went away."
	if out := call(t, cfg, run, submissions, submitting(results, false)); !out.Success {
		t.Fatalf("submit failed: %+v", out)
	}

	// The map lasts exactly as long as the runs it tracks, so a restarted server holds
	// nothing for a run whose submission it already filed.
	restarted := newSubmissions()
	if restarted.has(run) {
		t.Fatal("a restarted server should not remember a run it is not running")
	}
	if completed, submitted := restarted.goalCompleted(run); submitted {
		t.Errorf("goalCompleted = (%t, %t): a restarted server has no claim to record", completed, submitted)
	}

	// The run now ends, and writes its entry the way runAgent does - by asking the
	// tracker, which here answers that it never saw this run. (runAgent freezes the file
	// first; the name it writes the entry to is not what this is about.)
	entry := task.HistoryEntry{Run: run, Agent: "planner", Exit: 0}
	if completed, submitted := restarted.goalCompleted(run); submitted && !completed {
		entry.GoalCompleted = &completed
	}
	if err := recordHistory(path, entry); err != nil {
		t.Fatalf("recordHistory: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(data), "# planner - "+run+" (goal not completed)") {
		t.Errorf("the body should still carry the claim in the heading:\n%s", data)
	}
	if strings.Contains(string(data), "goal_completed") {
		t.Errorf("an entry with no claim to record should carry no field:\n%s", data)
	}

	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(header.History) != 1 || header.History[0].GoalCompleted != nil {
		t.Errorf("history = %+v, want one entry saying nothing about the goal", header.History)
	}
}

// tail is the last n bytes of s, for an error message that shows what a test found
// without reprinting a whole ticket.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// mcpOpen opens one MCP session against a running server the way an agent container
// does, with the run id on the header of every request. It answers with what to post
// and the session id to post it under, so a test can send any request the session
// takes rather than only a submission.
func mcpOpen(t *testing.T, url, run string) (post func(body, sessionID string) (string, http.Header), sessionID string) {
	t.Helper()

	post = func(body, sessionID string) (string, http.Header) {
		req, err := http.NewRequest("POST", url, strings.NewReader(body))
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if run != "" {
			req.Header.Set(runHeader, run)
		}
		if sessionID != "" {
			req.Header.Set("mcp-session-id", sessionID)
		}

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		defer resp.Body.Close()

		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		return string(data), resp.Header
	}

	init := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18",` +
		`"capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`
	body, headers := post(init, "")

	sessionID = headers.Get("mcp-session-id")
	if sessionID == "" {
		t.Fatalf("initialize got no session: %s", body)
	}
	post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, sessionID)
	return post, sessionID
}

// mcpSession is one session carrying one tools/call of SubmitResults. The arguments go
// as the raw JSON of the arguments object, so a test can send a call with one of them
// left out. Returns the answer as text.
func mcpSession(t *testing.T, url, run, args string) string {
	t.Helper()

	post, sessionID := mcpOpen(t, url, run)
	call := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"SubmitResults",`+
		`"arguments":%s}}`, args)
	out, _ := post(call, sessionID)
	return out
}

// mcpToolList is one session asking what tools there are, which is how a model learns
// the arguments: the answer is the input schema.
func mcpToolList(t *testing.T, url, run string) string {
	t.Helper()

	post, sessionID := mcpOpen(t, url, run)
	out, _ := post(`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`, sessionID)
	return out
}

// mcpSubmit is one session carrying a submission that answers both arguments, which is
// what a run that read its prompt sends.
func mcpSubmit(t *testing.T, url, run, results string, goalCompleted bool) string {
	t.Helper()
	return mcpSession(t, url, run, fmt.Sprintf(`{"results":%q,"goal_completed":%t}`, results, goalCompleted))
}

// The header is what ties a call to a task, so this goes through the real HTTP
// handler with a real session rather than calling the handler function directly.
func TestSubmitOverHTTPCarriesTheRun(t *testing.T) {
	cfg, path, run, submissions := submitFixture(t)

	https := httptest.NewServer(newMCPServer(holderOf(cfg), submissions).Handler)
	defer https.Close()
	url := https.URL + "/mcp"

	out := mcpSubmit(t, url, run, "root cause: an expired token", true)
	if !strings.Contains(out, `"success":true`) {
		t.Fatalf("submit over HTTP failed: %s", out)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if want := submitted(run, "root cause: an expired token"); !strings.HasSuffix(string(data), want) {
		t.Errorf("results should be on the task file:\n%s", data)
	}

	// A call that arrives without the header - not from an agent container - is
	// refused, and writes nothing.
	out = mcpSubmit(t, url, "", "should not land", true)
	if !strings.Contains(out, "no run id") {
		t.Errorf("a call with no run header should be refused: %s", out)
	}

	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(data), "should not land") {
		t.Errorf("the refused call wrote into the task:\n%s", data)
	}
}

// submitServer serves one fixture over the MCP endpoint the way the listener an agent
// container talks to does, and answers with the endpoint to post to.
func submitServer(t *testing.T, cfg *OrcAiConfig, submissions *submissions) string {
	t.Helper()

	https := httptest.NewServer(newMCPServer(holderOf(cfg), submissions).Handler)
	t.Cleanup(https.Close)
	return https.URL + "/mcp"
}

// The argument is required, and the runs that break on it are the ones already in
// flight when it ships: a container started before the change has the old prompt in its
// context and talks to this server. Its submission is refused by the schema with an
// error naming goal_completed, which the model sees as a tool result and can answer in
// its next turn - and nothing is lost doing it, because a refused submission appends
// nothing and spends nothing.
func TestSubmitOverHTTPRequiresGoalCompleted(t *testing.T) {
	cfg, path, run, submissions := submitFixture(t)
	url := submitServer(t, cfg, submissions)

	// results alone, which is all a prompt that never heard of the field says to send.
	// The schema refuses it, and what comes back is a tool result the model can answer,
	// not a broken session.
	out := mcpSession(t, url, run, `{"results":"the shape from before the field"}`)
	if !strings.Contains(out, "goal_completed") {
		t.Errorf("the refusal should name the argument: %s", out)
	}
	if !strings.Contains(out, `"isError":true`) {
		t.Errorf("the refusal should come back as a tool result: %s", out)
	}
	if strings.Contains(out, `"success":true`) {
		t.Errorf("the refused call reported success: %s", out)
	}

	// An explicit null is a pointer's own way of saying nothing, and the schema lets it
	// through: the handler is what refuses it, with the same error.
	out = mcpSession(t, url, run, `{"results":"null is not an answer","goal_completed":null}`)
	if !strings.Contains(out, "goal_completed") || strings.Contains(out, `"success":true`) {
		t.Errorf("a null goal_completed should be refused by name: %s", out)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(data), "the shape from before the field") ||
		strings.Contains(string(data), "null is not an answer") {
		t.Errorf("refused submissions wrote into the task:\n%s", data)
	}
	if submissions.has(run) {
		t.Error("a refused submission spent the run's one")
	}

	// One turn wasted, nothing more: the run answers with the field and it lands.
	if out = mcpSubmit(t, url, run, "the same results, with the claim", true); !strings.Contains(out, `"success":true`) {
		t.Fatalf("a refused run should still get its submission: %s", out)
	}
}

// What a run may send is the input schema, so that is where the requirement lives: both
// arguments are asked for by name, and the description says what false is for.
func TestSubmitResultsSchemaRequiresBothArguments(t *testing.T) {
	cfg, _, _, submissions := submitFixture(t)
	url := submitServer(t, cfg, submissions)

	body := mcpToolList(t, url, "run-1")

	// The answer arrives as one server-sent event; the JSON is the line after the name.
	_, payload, found := strings.Cut(body, "data: ")
	if !found {
		t.Fatalf("no data line in the answer:\n%s", body)
	}
	var listed struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Type       string   `json:"type"`
					Required   []string `json:"required"`
					Properties map[string]struct {
						Description string `json:"description"`
					} `json:"properties"`
				} `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(payload)), &listed); err != nil {
		t.Fatalf("the tool list is not the JSON expected: %v\n%s", err, body)
	}
	if len(listed.Result.Tools) != 1 {
		t.Fatalf("tools = %+v, want the one tool", listed.Result.Tools)
	}

	tool := listed.Result.Tools[0]
	if tool.Name != "SubmitResults" {
		t.Fatalf("tool = %q, want SubmitResults", tool.Name)
	}
	if tool.InputSchema.Type != "object" {
		t.Errorf("input schema type = %q, want object", tool.InputSchema.Type)
	}
	for _, name := range []string{"results", "goal_completed"} {
		if !slices.Contains(tool.InputSchema.Required, name) {
			t.Errorf("required = %v, want %s in it", tool.InputSchema.Required, name)
		}
		desc, ok := tool.InputSchema.Properties[name]
		if !ok {
			t.Fatalf("the schema has no %s", name)
		}
		if desc.Description == "" {
			t.Errorf("%s is described by nothing, and a model chooses on that", name)
		}
	}
	// The wording a run reads has to say what false means, not merely that a bool is
	// wanted.
	if d := tool.InputSchema.Properties["goal_completed"].Description; !strings.Contains(d, "incomplete") {
		t.Errorf("goal_completed is described as %q, which does not say what false is", d)
	}
}

// A run that says its work is incomplete reaches the ticket marked over the wire, not
// only through the handler.
func TestSubmitOverHTTPMarksAnUnfinishedSubmission(t *testing.T) {
	cfg, path, run, submissions := submitFixture(t)
	url := submitServer(t, cfg, submissions)

	out := mcpSubmit(t, url, run, "half of it, and said so", false)
	if !strings.Contains(out, `"success":true`) {
		t.Fatalf("submit over HTTP failed: %s", out)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if want := submittedUnfinished(run, "half of it, and said so"); !strings.HasSuffix(string(data), want) {
		t.Errorf("the heading should carry the claim:\n%s", data)
	}
}

func assertUnchanged(t *testing.T, path string) {
	t.Helper()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if strings.Contains(string(data), "\n# planner - ") {
		t.Errorf("a refused submission should write nothing:\n%s", data)
	}
}
