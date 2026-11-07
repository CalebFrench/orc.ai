package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

	if parked, err = moveTask(parked, cfg.Mailbox.Active); err != nil {
		t.Fatalf("moveTask: %v", err)
	}

	run, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}

	frozen, err := freeze(parked, cfg.Mailbox.Active, run)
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

func call(t *testing.T, cfg *OrcAiConfig, run string, submissions *submissions, in submitResultsIn) submitResultsOut {
	t.Helper()
	_, out, err := submitResultsHandler(cfg, run, submissions)(context.Background(), nil, in)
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

	out := call(t, cfg, run, submissions, submitResultsIn{
		Agent:   "planner",
		TaskId:  submitID,
		Results: "Restarted auth. Root cause: an expired token.",
	})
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
	out = call(t, cfg, run, submissions, submitResultsIn{Agent: "planner", TaskId: submitID, Results: "Actually, one more thing."})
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

		out := call(t, cfg, "", submissions, submitResultsIn{Agent: "planner", TaskId: submitID, Results: "done"})
		if out.Success || !strings.Contains(out.Error, "no run id") {
			t.Errorf("out = %+v", out)
		}
		assertUnchanged(t, path)
	})

	t.Run("a run that isn't in flight", func(t *testing.T) {
		cfg, path, run, submissions := submitFixture(t)

		// The container exited and the file went back to blocked, the way the
		// runner does it.
		if _, err := moveTask(path, cfg.Mailbox.Blocked); err != nil {
			t.Fatalf("moveTask: %v", err)
		}

		out := call(t, cfg, run, submissions, submitResultsIn{Agent: "planner", TaskId: submitID, Results: "done"})
		if out.Success || !strings.Contains(out.Error, "nothing is running") {
			t.Errorf("out = %+v", out)
		}
	})

	// A run that has finished cannot submit again, and the next attempt at the same
	// task gets a run id of its own rather than a higher number.
	t.Run("the run before this one", func(t *testing.T) {
		cfg, path, first, submissions := submitFixture(t)

		parked, err := moveTask(path, cfg.Mailbox.Blocked)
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
		frozen, err := freeze(parked, cfg.Mailbox.Active, second)
		if err != nil {
			t.Fatalf("freeze: %v", err)
		}
		claim, err := unfreeze(frozen, submitID+"."+second+".md"+task.WIPSuffix)
		if err != nil {
			t.Fatalf("unfreeze: %v", err)
		}

		out := call(t, cfg, first, submissions, submitResultsIn{Agent: "planner", TaskId: submitID, Results: "done"})
		if out.Success || !strings.Contains(out.Error, "nothing is running") {
			t.Errorf("the finished run should be refused: %+v", out)
		}
		assertUnchanged(t, claim)

		out = call(t, cfg, second, submissions, submitResultsIn{Agent: "planner", TaskId: submitID, Results: "done"})
		if !out.Success {
			t.Errorf("the live run should still be able to submit: %+v", out)
		}
	})

	t.Run("a run id that was never handed out", func(t *testing.T) {
		cfg, path, _, submissions := submitFixture(t)

		out := call(t, cfg, "planner:1", submissions, submitResultsIn{Agent: "planner", TaskId: submitID, Results: "done"})
		if out.Success || !strings.Contains(out.Error, "nothing is running") {
			t.Errorf("out = %+v", out)
		}
		assertUnchanged(t, path)
	})

	t.Run("taskId that disagrees with the run", func(t *testing.T) {
		cfg, path, run, submissions := submitFixture(t)

		out := call(t, cfg, run, submissions, submitResultsIn{Agent: "planner", TaskId: "other-task-11111111", Results: "done"})
		if out.Success || !strings.Contains(out.Error, "this run is "+submitID) {
			t.Errorf("out = %+v", out)
		}
		assertUnchanged(t, path)
	})
}

func TestSubmitResultsRefusals(t *testing.T) {
	t.Run("empty results", func(t *testing.T) {
		cfg, path, run, submissions := submitFixture(t)

		out := call(t, cfg, run, submissions, submitResultsIn{Agent: "planner", TaskId: submitID, Results: "   \n"})
		if out.Success || !strings.Contains(out.Error, "empty") {
			t.Errorf("out = %+v", out)
		}
		assertUnchanged(t, path)
	})
}

// mcpSession drives one MCP session against a running server the way an agent
// container does, with the run id on the header of every request. Returns the
// result of the tools/call as text.
func mcpSession(t *testing.T, url, run, taskID, results string) string {
	t.Helper()

	post := func(body, sessionID string) (string, http.Header) {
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

	sessionID := headers.Get("mcp-session-id")
	if sessionID == "" {
		t.Fatalf("initialize got no session: %s", body)
	}
	post(`{"jsonrpc":"2.0","method":"notifications/initialized"}`, sessionID)

	call := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"SubmitResults",`+
		`"arguments":{"agent":"planner","taskId":%q,"results":%q}}}`, taskID, results)
	out, _ := post(call, sessionID)
	return out
}

// The id resolves the way the watcher resolves work, so a name, an id or a
// filename all find the same file. Each needs its own run, since one run submits
// once.
func TestSubmitResultsResolvesTheTask(t *testing.T) {
	for _, ref := range []string{submitID, "login-crash", submitID + ".md"} {
		t.Run(ref, func(t *testing.T) {
			cfg, path, run, submissions := submitFixture(t)

			out := call(t, cfg, run, submissions, submitResultsIn{Agent: "planner", TaskId: ref, Results: "done"})
			if !out.Success {
				t.Fatalf("ref %q: %+v", ref, out)
			}

			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if want := submitted(run, "done"); !strings.HasSuffix(string(data), want) {
				t.Errorf("ref %q did not reach the task file:\n%s", ref, data)
			}
		})
	}
}

// The header is what ties a call to a task, so this goes through the real HTTP
// handler with a real session rather than calling the handler function directly.
func TestSubmitOverHTTPCarriesTheRun(t *testing.T) {
	cfg, path, run, submissions := submitFixture(t)

	https := httptest.NewServer(newMCPServer(cfg, submissions).Handler)
	defer https.Close()
	url := https.URL + "/mcp"

	out := mcpSession(t, url, run, submitID, "root cause: an expired token")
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
	out = mcpSession(t, url, "", submitID, "should not land")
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
