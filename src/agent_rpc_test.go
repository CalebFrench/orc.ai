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
	"testing"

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
// pi: a config pointed at a real repository, a claimed task file, and the
// agent it names.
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
	for _, dir := range []string{cfg.Mailbox.Active, cfg.Mailbox.Blocked} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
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

	wip := filepath.Join(cfg.Mailbox.Active, rpcTestID+"."+rpcTestRun+".md.wip")
	if err := os.WriteFile(wip, []byte("---\nid: "+rpcTestID+"\nagent: coder\n---\n\n## Fake work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return cfg, agent, wip
}

// runAgainstFakePi drives the fixture's claimed task through one normal run,
// with the script standing in for pi in place of the container. It returns
// the spec the run was given and the path where the fake pi kept what it read
// on stdin.
func runAgainstFakePi(t *testing.T, cfg *OrcAiConfig, agent AgentSpec, wip, script string) (docker.ContainerSpec, string) {
	t.Helper()
	commands := filepath.Join(t.TempDir(), "commands.jsonl")
	var gotSpec docker.ContainerSpec
	real := runContainer
	runContainer = func(ctx context.Context, spec docker.ContainerSpec, stdout, stderr io.Writer) (int64, error) {
		gotSpec = spec
		return fakePi(spec, stdout, stderr, script, commands, rpcTestRun)
	}
	defer func() { runContainer = real }()

	runAgent(context.Background(), cfg, agent, rpcTestRun, newSubmissions(), wip)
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
	prompt, err := renderPrompt(cfg, agent, wip)
	if err != nil {
		t.Fatalf("renderPrompt: %v", err)
	}

	script := filepath.Join(t.TempDir(), "fake-pi.sh")
	if err := os.WriteFile(script, []byte(fakePiScript), 0o755); err != nil {
		t.Fatal(err)
	}

	gotSpec, commands := runAgainstFakePi(t, cfg, agent, wip, script)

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

	script := filepath.Join(t.TempDir(), "fake-pi.sh")
	if err := os.WriteFile(script, []byte(fakePiRejectScript), 0o755); err != nil {
		t.Fatal(err)
	}

	runAgainstFakePi(t, cfg, agent, wip, script)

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
