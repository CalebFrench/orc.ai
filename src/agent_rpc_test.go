package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
)

const (
	rpcTestID  = "fix-thing-1a4b3c4d"
	rpcTestRun = "a1b2c3d4e5f6"
)

// fakePiScript is the fake pi: a shell script that speaks the rpc protocol's
// JSONL just enough for one run. It keeps the command it is given for
// inspection, answers the prompt command and the run it starts with session
// events, and then waits for the protocol's orderly shutdown - a close of
// stdin - before it exits, the way pi does. A second command the supervisor
// ever sent would land on a second line of the kept file and fail the test
// that reads it.
const fakePiScript = `#!/bin/sh
read -r cmd
printf '%s\n' "$cmd" > "$FAKE_PI_COMMANDS"
printf '%s\n' \
  '{"id":"'$FAKE_PI_ID'","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}' \
  '{"type":"agent_start"}' \
  '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"hello from the fake pi"}]}}' \
  '{"type":"tool_execution_end","toolCallId":"call_1","toolName":"bash","result":{"content":[{"type":"text","text":"it worked"}]},"isError":false}' \
  '{"type":"agent_end"}' \
  '{"type":"agent_settled"}'
cat >> "$FAKE_PI_COMMANDS"
exit 0
`

// fakePiRejectScript is the same fake pi with a prompt the protocol refuses:
// one response, success false, no run and no settling.
const fakePiRejectScript = `#!/bin/sh
read -r cmd
printf '%s\n' "$cmd" > "$FAKE_PI_COMMANDS"
printf '%s\n' '{"id":"'$FAKE_PI_ID'","type":"response","command":"prompt","success":false,"error":"Model not found: p/m"}'
cat >> "$FAKE_PI_COMMANDS"
exit 0
`

// rpcFixture is a mailbox and an agent ready to run one task against a fake
// pi: a loaded config pointed at a real repository, the harness mailbox, a
// claimed task file and the agent it names. It leaves nothing running - the
// run is started by the test that takes the fixture.
func rpcFixture(t *testing.T) (*OrcAiConfig, AgentSpec, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	repo := t.TempDir()
	gitRepo(t, repo)
	cfg.Docker.WorkDir = repo
	cfg.Git.WorktreeDir = filepath.Join(t.TempDir(), "worktrees")
	cfg.Agent.LogDir = filepath.Join(t.TempDir(), "logs")

	// The mailbox is the harness's; the config keeps the loaded defaults for
	// everything else.
	mb, _, _, _ := newMailbox(t)
	cfg.Mailbox = mb.Mailbox
	cfg.Mailbox.TaskExt = []string{task.MarkdownSuffix}
	cfg.Agents = map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", WorkMode: WorkModeReadWrite},
	}
	if err := cfg.validateAgents(); err != nil {
		t.Fatalf("validateAgents: %v", err)
	}
	agent, ok := cfg.resolveAgent("coder")
	if !ok {
		t.Fatal("the agent the fixture just set is not configured")
	}

	// The claimed task: writeTask writes the plain file, the rename is the
	// claim, in the name the ticket carries while a run is in flight.
	wip := writeTask(t, cfg.Mailbox.Active, task.Header{ID: rpcTestID, Agent: "coder"}, "\n## Fake work\n")
	claimed := strings.TrimSuffix(wip, task.MarkdownSuffix) + "." + rpcTestRun + task.MarkdownSuffix + task.WIPSuffix
	if err := os.Rename(wip, claimed); err != nil {
		t.Fatal(err)
	}
	return cfg, agent, claimed
}

// runAgainstFakePi drives the fixture's claimed task through one normal run,
// with the script standing in for pi in place of the container. It returns
// the spec the run was given and the path where the fake pi kept what it read
// on stdin.
func runAgainstFakePi(t *testing.T, cfg *OrcAiConfig, agent AgentSpec, wip, script string, subs *submissions, commands string) (docker.ContainerSpec, string) {
	t.Helper()
	if commands == "" {
		commands = filepath.Join(t.TempDir(), "commands.jsonl")
	}
	if subs == nil {
		subs = newSubmissions()
	}
	var gotSpec docker.ContainerSpec
	real := runContainer
	runContainer = func(ctx context.Context, spec docker.ContainerSpec, stdout, stderr io.Writer) (int64, error) {
		gotSpec = spec
		return fakePi(spec, stdout, stderr, script, commands, rpcTestRun)
	}
	defer func() { runContainer = real }()

	runAgent(context.Background(), cfg, agent, rpcTestRun, subs, wip, planFor(t, cfg, agent, rpcTestRun, wip))
	return gotSpec, commands
}

// fakePi is the stand-in for docker.RunContainer: it runs the script as the
// run's process, feeds spec.Stdin to its standard input the way the transport
// does - all of it, and the close held until spec.StdinClosed, which is the
// supervisor's "nothing more is coming" - and streams its stdout to stdout as
// it comes, so the renderer drains it continuously.
func fakePi(spec docker.ContainerSpec, stdout, stderr io.Writer, script, commands, id string) (int64, error) {
	cmd := exec.Command("sh", script)
	cmd.Env = append(os.Environ(),
		"FAKE_PI_COMMANDS="+commands,
		"FAKE_PI_ID="+id)
	in, err := cmd.StdinPipe()
	if err != nil {
		return -1, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return -1, err
	}
	cmd.Stdout = outW
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return -1, err
	}

	streamed := make(chan struct{})
	go func() {
		io.Copy(stdout, outR)
		close(streamed)
	}()
	if _, err := io.Copy(in, spec.Stdin); err != nil {
		in.Close()
		outW.Close()
		return -1, err
	}
	<-spec.StdinClosed // the run is over: the protocol's orderly shutdown
	in.Close()
	err = cmd.Wait()
	outW.Close() // the executor's end of the stdout pipe: EOF for the streamer
	<-streamed
	var code int64
	if ee, ok := err.(*exec.ExitError); ok {
		code = int64(ee.ExitCode())
	} else if err != nil {
		return -1, err
	}
	return code, nil
}

// TestRunAgentDrivesPiOverRPC is the criterion: one normal run, a fake pi -
// a script that speaks the rpc protocol's JSONL - in place of the container.
// It asserts a single prompt command with the expected shape was written,
// that the records that came back were parsed and rendered into the run log,
// and that the exit code reached the history.
func TestRunAgentDrivesPiOverRPC(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	// Nudging off: this fake never submits, and the point of this test is the one
	// command the run sends, not what happens when a turn ends without one.
	agent.Nudges = -1
	prompt, err := renderPrompt(cfg, agent, wip)
	if err != nil {
		t.Fatalf("renderPrompt: %v", err)
	}

	script := filepath.Join(t.TempDir(), "fake-pi.sh")
	if err := os.WriteFile(script, []byte(fakePiScript), 0o755); err != nil {
		t.Fatal(err)
	}

	gotSpec, commands := runAgainstFakePi(t, cfg, agent, wip, script, nil, "")

	// The container is pi in rpc mode: the same provider, model, session and
	// trust posture, the same working directory - and no -p, the flag json
	// mode used to take the prompt from.
	wantCmd := []string{"--provider", "p", "--model", "m", "--mode", "rpc", "--no-session", "--approve"}
	if !slices.Equal(gotSpec.Cmd, wantCmd) {
		t.Errorf("Cmd = %q, want %q", gotSpec.Cmd, wantCmd)
	}
	if gotSpec.WorkDir != "/work" {
		t.Errorf("WorkDir = %q, want /work", gotSpec.WorkDir)
	}
	if gotSpec.Stdin == nil {
		t.Fatalf("no stdin: the prompt command has nowhere to go")
	}
	if gotSpec.StdinClosed == nil {
		t.Errorf("StdinClosed is nil: stdin would be closed as soon as the command is written, and the run would die with it")
	}

	// Exactly one prompt command was written: one JSON object, terminated by
	// LF, nothing else. A second command - a nudge, a resume, anything -
	// would land on a second line, and this is what would catch it.
	raw, err := os.ReadFile(commands)
	if err != nil {
		t.Fatalf("the fake pi kept no record of its stdin: %v", err)
	}
	if !bytes.HasSuffix(raw, []byte("\n")) {
		t.Fatalf("the command is not terminated by LF: %q", raw)
	}
	line := bytes.TrimSuffix(raw, []byte("\n"))
	if bytes.Contains(line, []byte("\n")) {
		t.Fatalf("more than one command was written:\n%s", raw)
	}
	var got struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(line, &got); err != nil {
		t.Fatalf("the command is not one JSON object: %v", err)
	}
	if got.Type != "prompt" {
		t.Errorf("command type = %q, want prompt", got.Type)
	}
	if got.ID != rpcTestRun {
		t.Errorf("command id = %q, want the run id %q", got.ID, rpcTestRun)
	}
	if got.Message != prompt {
		t.Errorf("the command does not carry the prompt it was given")
	}

	// The records that came back were parsed and rendered: the run log holds
	// the text and the tool result the fake pi sent, in the shape the log has
	// always had.
	logged, err := os.ReadFile(filepath.Join(cfg.Agent.LogDir, rpcTestID, agent.Name+"-"+rpcTestRun+task.LogSuffix))
	if err != nil {
		t.Fatalf("no run log: %v", err)
	}
	for _, want := range []string{"hello from the fake pi", "[bash ✓: it worked]"} {
		if !bytes.Contains(logged, []byte(want)) {
			t.Errorf("the run log has no %q:\n%s", want, logged)
		}
	}

	// The run ended when the process exited, and that exit code is what the
	// history records - the ticket back in blocked, the .wip gone.
	back := filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md")
	data, err := os.ReadFile(back)
	if err != nil {
		t.Fatalf("the ticket did not come back to %s: %v", back, err)
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %d entries, want 1", len(header.History))
	}
	h := header.History[0]
	if h.Run != rpcTestRun || h.Agent != agent.Name || h.Exit != 0 {
		t.Errorf("history entry = %+v, want the run %s by %s with exit 0", h, rpcTestRun, agent.Name)
	}
	if _, err := os.Stat(wip); !os.IsNotExist(err) {
		t.Errorf("%s is still in the active mailbox, want it back in blocked", wip)
	}
}

// TestRunAgentLogsAResjectedPrompt is the other end of the transport: a prompt
// the protocol refuses is a failed run, not a silent success. The response is
// on the supervisor's log and in the run log, and the run still ends when the
// process exits - history written, ticket back where a person will find it.
func TestRunAgentLogsAResjectedPrompt(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	agent.Nudges = -1 // a refused prompt starts no run, so there is nothing to nudge

	script := filepath.Join(t.TempDir(), "fake-pi.sh")
	if err := os.WriteFile(script, []byte(fakePiRejectScript), 0o755); err != nil {
		t.Fatal(err)
	}

	runAgainstFakePi(t, cfg, agent, wip, script, nil, "")

	logged, err := os.ReadFile(filepath.Join(cfg.Agent.LogDir, rpcTestID, agent.Name+"-"+rpcTestRun+task.LogSuffix))
	if err != nil {
		t.Fatalf("no run log: %v", err)
	}
	if !bytes.Contains(logged, []byte("prompt rejected: Model not found: p/m")) {
		t.Errorf("the run log does not show the refusal:\n%s", logged)
	}

	back := filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md")
	data, err := os.ReadFile(back)
	if err != nil {
		t.Fatalf("the ticket did not come back to %s: %v", back, err)
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %d entries, want 1", len(header.History))
	}
	if h := header.History[0]; h.Run != rpcTestRun || h.Agent != agent.Name || h.Exit != 0 {
		t.Errorf("history entry = %+v, want the run %s by %s with exit 0", h, rpcTestRun, agent.Name)
	}
}

// fakePiSilentScript is the fake pi that ends a turn without calling
// SubmitResults, the way every review tonight did: it answers the prompt, runs a
// turn, settles - and then waits to be told to carry on. Each extra line it reads
// is one nudge, and it ends a turn again after each, without ever submitting.
const fakePiSilentScript = `#!/bin/sh
read -r cmd
printf '%s\n' "$cmd" > "$FAKE_PI_COMMANDS"
printf '%s\n' \
  '{"id":"'$FAKE_PI_ID'","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}' \
  '{"type":"agent_start"}' \
  '{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"here is my review, in prose"}]}}' \
  '{"type":"agent_end"}' \
  '{"type":"agent_settled"}'
while read -r cmd; do
  printf '%s\n' "$cmd" >> "$FAKE_PI_COMMANDS"
  printf '%s\n' '{"type":"agent_end"}' '{"type":"agent_settled"}'
done
exit 0
`

// TestRunAgentNudgesARunThatStopsWithoutSubmitting is the ticket: a turn ends, the
// run has not submitted, and the supervisor says so on the same open stdin - once,
// because that is all this agent is allowed - and when the nudge is ignored the run
// is recorded as a failure in the place a person reads, with its log named.
func TestRunAgentNudgesARunThatStopsWithoutSubmitting(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	agent.Nudges = 1

	script := filepath.Join(t.TempDir(), "fake-pi.sh")
	if err := os.WriteFile(script, []byte(fakePiSilentScript), 0o755); err != nil {
		t.Fatal(err)
	}

	_, commands := runAgainstFakePi(t, cfg, agent, wip, script, nil, "")

	raw, err := os.ReadFile(commands)
	if err != nil {
		t.Fatalf("the fake pi kept no record of its stdin: %v", err)
	}
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("commands written = %d, want the prompt and one nudge:\n%s", len(lines), raw)
	}
	var nudge struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(lines[1], &nudge); err != nil {
		t.Fatalf("the nudge is not one JSON object: %v", err)
	}
	if nudge.Type != "prompt" {
		t.Errorf("nudge type = %q, want prompt", nudge.Type)
	}
	if nudge.ID != rpcTestRun+"-nudge-1" {
		t.Errorf("nudge id = %q, want %q", nudge.ID, rpcTestRun+"-nudge-1")
	}
	if !strings.Contains(nudge.Message, "without calling SubmitResults") {
		t.Errorf("the nudge does not say what was missed: %q", nudge.Message)
	}

	// The ticket says the run is a failure and where to read it, in the one place a
	// person looks.
	back, err := os.ReadFile(filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md"))
	if err != nil {
		t.Fatalf("the task did not come back to blocked: %v", err)
	}
	if !bytes.Contains(back, []byte("# "+nudgeAuthor+" - "+rpcTestRun)) {
		t.Errorf("no supervisor entry under the run:\n%s", back)
	}
	if !bytes.Contains(back, []byte("without calling SubmitResults")) {
		t.Errorf("the entry does not say what happened:\n%s", back)
	}

	// And the run added nothing to the ticket's decision count. The workflow only gets
	// a say from a run that submitted, so a run that never submitted has decided
	// nothing - which is one reason a ticket interrupted a few times is nowhere near
	// the cap agent.maxHops sets.
	header, _, err := task.Parse(back)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if header.Decisions != 0 {
		t.Errorf("a run that ended without submitting left %d decisions on the ticket, want none",
			header.Decisions)
	}
}

// fakePiSilentThenWaitScript settles without submitting, then - after the nudge it
// is sent - waits a moment before settling again, which is the window in which a
// real pi would answer the nudge by calling the tool.
const fakePiSilentThenWaitScript = `#!/bin/sh
read -r cmd
printf '%s\n' "$cmd" > "$FAKE_PI_COMMANDS"
printf '%s\n' \
  '{"id":"'$FAKE_PI_ID'","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}' \
  '{"type":"agent_start"}' \
  '{"type":"agent_end"}' \
  '{"type":"agent_settled"}'
read -r cmd
printf '%s\n' "$cmd" >> "$FAKE_PI_COMMANDS"
sleep 0.3
printf '%s\n' '{"type":"agent_end"}' '{"type":"agent_settled"}'
cat >> "$FAKE_PI_COMMANDS"
exit 0
`

// TestRunAgentSubmitsAfterANudge is the path the review said was untested: a turn
// ends without submitting, the nudge goes out, and the run then submits. Nothing is
// recorded as a failure, and the submission is filed under the agent the task names.
func TestRunAgentSubmitsAfterANudge(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	agent.Nudges = 2

	script := filepath.Join(t.TempDir(), "fake-pi.sh")
	if err := os.WriteFile(script, []byte(fakePiSilentThenWaitScript), 0o755); err != nil {
		t.Fatal(err)
	}

	subs := newSubmissions()
	commands := filepath.Join(t.TempDir(), "commands.jsonl")
	// Answer the nudge the way pi would: once it has been written, submit.
	go func() {
		for range 500 {
			if b, err := os.ReadFile(commands); err == nil && bytes.Count(b, []byte("\n")) >= 2 {
				_, _ = submitResults(cfg, rpcTestRun, subs, submitting("the review, filed after a nudge", true))
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	runAgainstFakePi(t, cfg, agent, wip, script, subs, commands)

	raw, err := os.ReadFile(commands)
	if err != nil {
		t.Fatalf("the fake pi kept no record of its stdin: %v", err)
	}
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("commands written = %d, want the prompt and one nudge:\n%s", len(lines), raw)
	}

	back, err := os.ReadFile(filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md"))
	if err != nil {
		t.Fatalf("the task did not come back to blocked: %v", err)
	}
	if bytes.Contains(back, []byte("# "+nudgeAuthor+" - "+rpcTestRun)) {
		t.Errorf("the run submitted, so no failure entry should have been written:\n%s", back)
	}
	if !bytes.Contains(back, []byte("# coder - "+rpcTestRun)) {
		t.Errorf("the submission is not on the task:\n%s", back)
	}
}

// fakePiWorksThenSettlesScript is the fake pi that does the work and then the one tool
// call the run exists for: it settles once the submission has landed, which is the shape
// of a run that submitted and ended because it had. The signal is a file next to the one
// it keeps its stdin in, so nothing else about the harness has to know about it.
const fakePiWorksThenSettlesScript = `#!/bin/sh
read -r cmd
printf '%s\n' "$cmd" > "$FAKE_PI_COMMANDS"
printf '%s\n' \
  '{"id":"'$FAKE_PI_ID'","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}' \
  '{"type":"agent_start"}'
i=0
while [ ! -f "$FAKE_PI_COMMANDS.submitted" ] && [ "$i" -lt 200 ]; do
  sleep 0.05
  i=$((i + 1))
done
printf '%s\n' '{"type":"agent_end"}' '{"type":"agent_settled"}'
cat >> "$FAKE_PI_COMMANDS"
exit 0
`

// runThatSubmits drives the fixture's claimed task through one run that files results
// while it is still running, through the tracker runAgent reads when the run ends, and
// with the goal claimed as given. It waits for the prompt to reach the fake pi before
// submitting, so the submission arrives during the run and the entry written at its end
// is the one that has to carry the claim.
func runThatSubmits(t *testing.T, cfg *OrcAiConfig, agent AgentSpec, wip, results string, goalCompleted bool) {
	t.Helper()

	script := filepath.Join(t.TempDir(), "fake-pi.sh")
	if err := os.WriteFile(script, []byte(fakePiWorksThenSettlesScript), 0o755); err != nil {
		t.Fatal(err)
	}
	commands := filepath.Join(t.TempDir(), "commands.jsonl")
	signal := commands + ".submitted"

	subs := newSubmissions()
	submitted := make(chan error, 1)
	go func() {
		var err error
		for range 500 {
			if _, statErr := os.Stat(commands); statErr == nil {
				_, err = submitResults(cfg, rpcTestRun, subs, submitting(results, goalCompleted))
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		// Let the fake pi settle whether or not the submission went in: a run that
		// cannot file one is the test's failure to report, not a run to wait for.
		_ = os.WriteFile(signal, nil, 0o644)
		submitted <- err
	}()

	runAgainstFakePi(t, cfg, agent, wip, script, subs, commands)

	if err := <-submitted; err != nil {
		t.Fatalf("the submission failed: %v", err)
	}
}

// A run that hands in work it calls incomplete has it written down twice: in the heading
// of its own submission, which is written when the submission arrives, and on its
// history entry, which the run's end writes from what the tracker kept.
func TestRunAgentRecordsAnUnfinishedSubmission(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)

	runThatSubmits(t, cfg, agent, wip, "The parser is done. The tests are not: out of time.", false)

	back, err := os.ReadFile(filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md"))
	if err != nil {
		t.Fatalf("the task did not come back to blocked: %v", err)
	}
	if !bytes.Contains(back, []byte("# coder - "+rpcTestRun+" (goal not completed)")) {
		t.Errorf("the submission's heading should carry the claim:\n%s", back)
	}
	if bytes.Contains(back, []byte("# "+nudgeAuthor+" - "+rpcTestRun)) {
		t.Errorf("the run submitted, so no failure entry belongs on the ticket:\n%s", back)
	}

	header, _, err := task.Parse(back)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %d entries, want 1", len(header.History))
	}
	if got := header.History[0].GoalCompleted; got == nil || *got {
		t.Errorf("history[0].GoalCompleted = %v, want false on the run that said so", got)
	}
}

// A run that finished writes neither mark: its heading is the plain one, and its history
// entry carries nothing new, which is what keeps a ticket written before the argument
// from reading as anything but finished.
func TestRunAgentRecordsAFinishedSubmission(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)

	runThatSubmits(t, cfg, agent, wip, "Done, with the tests to prove it.", true)

	back, err := os.ReadFile(filepath.Join(cfg.Mailbox.Blocked, rpcTestID+".md"))
	if err != nil {
		t.Fatalf("the task did not come back to blocked: %v", err)
	}
	if !bytes.Contains(back, []byte("# coder - "+rpcTestRun+"\n")) {
		t.Errorf("a finished submission should write the plain heading:\n%s", back)
	}
	if bytes.Contains(back, []byte("goal")) {
		t.Errorf("a finished run should write nothing new:\n%s", back)
	}

	header, _, err := task.Parse(back)
	if err != nil {
		t.Fatalf("the ticket came back unparseable: %v", err)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %d entries, want 1", len(header.History))
	}
	if got := header.History[0].GoalCompleted; got != nil {
		t.Errorf("history[0].GoalCompleted = %v, want nothing said for a run that finished", *got)
	}
}
