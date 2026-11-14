package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
)

const watchTestID = "login-crash-1a2b3c4d"

// safeBuffer is the test's half of the watch's output: the watch writes to it
// on its own goroutine while the test reads it, and bytes.Buffer is not
// thread-safe, so the tests would race without it.
type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// watchTestCfg is a config with the defaults made absolute to a fresh
// directory, the same shape the other command tests take.
func watchTestCfg(t *testing.T) *OrcAiConfig {
	t.Chdir(t.TempDir())
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	return cfg
}

// writeWatchedTask writes a plain <id>.md with the given header into dir.
func writeWatchedTask(t *testing.T, dir, id string, header task.Header) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := task.Encode(header, []byte("# "+id+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, id+".md")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// noDaemon is the container answer for tests that must not reach a daemon.
var noDaemon = func(ctx context.Context, run string) (*docker.RunInfo, error) {
	return nil, fmt.Errorf("no docker daemon in tests")
}

// runWithHistory is a history entry for run, ended at now.
func runWithHistory(t *testing.T, run string, exit int) task.HistoryEntry {
	t.Helper()
	now := time.Now()
	return task.HistoryEntry{
		Run:   run,
		Agent: "coder",
		Start: now.Add(-2 * time.Minute),
		End:   now,
		Exit:  exit,
	}
}

// A task already out of the active directory is already done: its last
// history entry is printed and the watch returns, never asking the daemon
// anything, because a finished run's container is long gone.
func TestWatchReportsAFinishedTask(t *testing.T) {
	cfg := watchTestCfg(t)
	run, err := task.NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	writeWatchedTask(t, cfg.Mailbox.Blocked, watchTestID, task.Header{
		ID:      watchTestID,
		Agent:   "human",
		History: []task.HistoryEntry{runWithHistory(t, run, 0)},
	})

	var out safeBuffer
	asked := 0
	fake := func(ctx context.Context, r string) (*docker.RunInfo, error) {
		asked++
		return nil, nil
	}

	code, err := watchTask(context.Background(), cfg, watchTestID, watchOptions{RunState: fake}, &out)
	if err != nil {
		t.Fatalf("watchTask: %v", err)
	}
	if code != watchExitOK {
		t.Errorf("exit code = %d, want 0\noutput:\n%s", code, out.String())
	}
	if asked != 0 {
		t.Errorf("a finished task must not be asked of the daemon: asked %d times", asked)
	}
	s := out.String()
	for _, want := range []string{"watching " + watchTestID, run, "exit 0 in 2m0s", "log discarded, agent.logDir unset"} {
		if !strings.Contains(s, want) {
			t.Errorf("output should contain %q:\n%s", want, s)
		}
	}
}

// The exit code the run recorded is the code the watch exits with.
func TestWatchExitsNonZeroOnAFailedRun(t *testing.T) {
	cfg := watchTestCfg(t)
	run, err := task.NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	writeWatchedTask(t, cfg.Mailbox.Blocked, watchTestID, task.Header{
		ID:      watchTestID,
		Agent:   "human",
		History: []task.HistoryEntry{runWithHistory(t, run, 7)},
	})

	var out safeBuffer
	code, err := watchTask(context.Background(), cfg, watchTestID, watchOptions{RunState: noDaemon}, &out)
	if err != nil {
		t.Fatalf("watchTask: %v", err)
	}
	if code != watchExitFailed {
		t.Errorf("exit code = %d, want 1\noutput:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "exit 7 in 2m0s") {
		t.Errorf("output should report the run's exit code:\n%s", out.String())
	}
}

// A run the timeout stopped is reported as timed out, not as a finished run:
// the state line names the deadline and the run id, and the exit is the
// kill's, so a person watching sees the reason without opening the log.
func TestWatchSaysTimedOutRatherThanFinished(t *testing.T) {
	cfg := watchTestCfg(t)
	run, err := task.NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	entry := runWithHistory(t, run, 137)
	entry.Timeout = time.Hour
	writeWatchedTask(t, cfg.Mailbox.Blocked, watchTestID, task.Header{
		ID:      watchTestID,
		Agent:   "human",
		History: []task.HistoryEntry{entry},
	})

	var out safeBuffer
	code, err := watchTask(context.Background(), cfg, watchTestID, watchOptions{RunState: noDaemon}, &out)
	if err != nil {
		t.Fatalf("watchTask: %v", err)
	}
	if code != watchExitFailed {
		t.Errorf("exit code = %d, want 1: the run was killed, not finished\noutput:\n%s", code, out.String())
	}
	s := out.String()
	if !strings.Contains(s, "run "+run+" timed out after 1h0m0s: exit 137 in 2m0s") {
		t.Errorf("the state line does not name the timeout and the run:\n%s", s)
	}
	if strings.Contains(s, "finished:") {
		t.Errorf("a timed-out run is not reported as finished:\n%s", s)
	}
}

// A run a person stopped is reported as cancelled, with the signal named on
// the state line - not as finished, which would read the stop's exit code as
// an answer.
func TestWatchSaysCancelledRatherThanFinished(t *testing.T) {
	cfg := watchTestCfg(t)
	run, err := task.NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	entry := runWithHistory(t, run, 137)
	entry.Cancelled = true
	writeWatchedTask(t, cfg.Mailbox.Blocked, watchTestID, task.Header{
		ID:      watchTestID,
		Agent:   "human",
		History: []task.HistoryEntry{entry},
	})

	var out safeBuffer
	code, err := watchTask(context.Background(), cfg, watchTestID, watchOptions{RunState: noDaemon}, &out)
	if err != nil {
		t.Fatalf("watchTask: %v", err)
	}
	if code != watchExitFailed {
		t.Errorf("exit code = %d, want 1: the run was stopped, not finished\noutput:\n%s", code, out.String())
	}
	s := out.String()
	if !strings.Contains(s, "run "+run+" cancelled with SIGTERM: exit 137 in 2m0s") {
		t.Errorf("the state line does not say the run was cancelled with the signal:\n%s", s)
	}
	if strings.Contains(s, "finished:") {
		t.Errorf("a cancelled run is not reported as finished:\n%s", s)
	}
}

// A queued task - plain in active, no run yet - says so and keeps waiting
// until the watch is interrupted.
func TestWatchWaitsOnAQueuedTask(t *testing.T) {
	cfg := watchTestCfg(t)
	writeWatchedTask(t, cfg.Mailbox.Active, watchTestID, task.Header{ID: watchTestID, Agent: "coder"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out safeBuffer
	done := make(chan int, 1)
	go func() {
		code, _ := watchTask(ctx, cfg, watchTestID, watchOptions{RunState: noDaemon}, &out)
		done <- code
	}()

	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case code := <-done:
		if code != watchExitInterrupted {
			t.Errorf("exit code = %d, want 130 after cancel\noutput:\n%s", code, out.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not return after its context ended")
	}
	if !strings.Contains(out.String(), "queued, no run yet") {
		t.Errorf("a queued task should say so:\n%s", out.String())
	}
}

// A ref nothing in either directory matches is a not-found, with the reason
// said.
func TestWatchRefusesAnUnknownRef(t *testing.T) {
	cfg := watchTestCfg(t)
	var out safeBuffer
	code, err := watchTask(context.Background(), cfg, "no-such-task", watchOptions{RunState: noDaemon}, &out)
	if err == nil {
		t.Error("an unknown ref should be an error")
	}
	if code != watchExitNotFound {
		t.Errorf("exit code = %d, want 3", code)
	}
	// And when a ref that would have matched exists, the refusal names it: the
	// hex tail by itself matches nothing, and *<hex>* is the reference to try.
	writeWatchedTask(t, cfg.Mailbox.Blocked, watchTestID, task.Header{ID: watchTestID, Agent: "human"})
	var out2 safeBuffer
	if _, err := watchTask(context.Background(), cfg, "1a2b3c4d", watchOptions{RunState: noDaemon}, &out2); err == nil {
		t.Fatal("the hex tail alone matches nothing")
	} else if !strings.Contains(err.Error(), "*1a2b3c4d* matches "+watchTestID) {
		t.Errorf("err = %v; want the refusal to name the reference that would have matched", err)
	}
}

// The reference can be a pattern: *<hex>* finds the running task while
// <id>.<run>.md.wip is where the run sits, the same way the plain id does.
func TestWatchResolvesByPattern(t *testing.T) {
	cfg := watchTestCfg(t)
	run, err := task.NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	data, err := task.Encode(task.Header{ID: watchTestID, Agent: "coder"}, []byte("# "+watchTestID+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	wipPath := filepath.Join(cfg.Mailbox.Active, watchTestID+"."+run+".md.wip")
	if err := os.MkdirAll(cfg.Mailbox.Active, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wipPath, data, 0o644); err != nil {
		t.Fatal(err)
	}

	// The container is alive for as long as the test lasts: the watch is found
	// by the pattern, follows the id, and gives up on the -timeout while the
	// run is still in flight.
	fake := func(ctx context.Context, r string) (*docker.RunInfo, error) {
		return &docker.RunInfo{
			ID:     "0123456789abcdef0123456789abcdef",
			State:  "running",
			Labels: map[string]string{docker.LabelAgent: "coder"},
		}, nil
	}

	var out safeBuffer
	done := make(chan int, 1)
	go func() {
		code, _ := watchTask(context.Background(), cfg, "*1a2b3c4d*", watchOptions{RunState: fake, Timeout: 2 * time.Second}, &out)
		done <- code
	}()

	select {
	case code := <-done:
		if code != watchExitTimeout {
			t.Errorf("exit code = %d, want 4: the pattern must find the task and follow it, and only then time out", code)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the watch never ended")
	}
	if !strings.Contains(out.String(), "watching "+watchTestID+" at "+wipPath) {
		t.Errorf("the watch should have started from the pattern, at the .wip:\n%s", out.String())
	}
}

// A plain task sitting in blocked with no history never started: it is a
// not-found, not a success.
func TestWatchReportsANeverStartedTask(t *testing.T) {
	cfg := watchTestCfg(t)
	writeWatchedTask(t, cfg.Mailbox.Blocked, watchTestID, task.Header{ID: watchTestID, Agent: "human"})

	var out safeBuffer
	code, err := watchTask(context.Background(), cfg, watchTestID, watchOptions{RunState: noDaemon}, &out)
	if err != nil {
		t.Fatalf("watchTask: %v", err)
	}
	if code != watchExitNotFound {
		t.Errorf("exit code = %d, want 3\noutput:\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "never started") {
		t.Errorf("a task with no history should say it never started:\n%s", out.String())
	}
}

// The whole follow through the handback: claimed in active, container alive,
// container gone, the file frozen into blocked, the run recorded, unfrozen to
// plain. The frozen window in the middle is real - the file is renamed and
// rewritten in place - and the watch must keep following the id through all of
// it rather than re-resolve and lose it.
func TestWatchFollowsARunThroughTheHandback(t *testing.T) {
	cfg := watchTestCfg(t)
	run, err := task.NewRunID()
	if err != nil {
		t.Fatal(err)
	}

	data, err := task.Encode(task.Header{ID: watchTestID, Agent: "coder"}, []byte("# "+watchTestID+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	wipPath := filepath.Join(cfg.Mailbox.Active, watchTestID+"."+run+".md.wip")
	if err := os.MkdirAll(cfg.Mailbox.Active, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wipPath, data, 0o644); err != nil {
		t.Fatal(err)
	}

	// The container is alive while the run is in flight and gone by the time
	// the handback begins, so both the started line and the no-container note
	// are exercised.
	var mu sync.Mutex
	live := true
	stateOf := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return live
	}
	fake := func(ctx context.Context, r string) (*docker.RunInfo, error) {
		if !stateOf() {
			return nil, nil
		}
		return &docker.RunInfo{
			ID:     "0123456789abcdef0123456789abcdef",
			State:  "running",
			Labels: map[string]string{docker.LabelAgent: "coder"},
		}, nil
	}

	var out safeBuffer
	done := make(chan int, 1)
	go func() {
		code, _ := watchTask(context.Background(), cfg, watchTestID, watchOptions{RunState: fake}, &out)
		done <- code
	}()

	waitFor := func(want string, d time.Duration) {
		t.Helper()
		deadline := time.Now().Add(d)
		for !strings.Contains(out.String(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("the watch never said %q:\n%s", want, out.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor("claimed, running as "+run, 5*time.Second)
	waitFor("container started", 5*time.Second)

	// The container is gone while the file still says in flight: the orphan
	// note, then the handback.
	mu.Lock()
	live = false
	mu.Unlock()
	waitFor("has no container", 5*time.Second)

	// Freeze into blocked...
	frozenPath := filepath.Join(cfg.Mailbox.Blocked, watchTestID+".md.frozen")
	if err := os.MkdirAll(cfg.Mailbox.Blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(wipPath, frozenPath); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // let the watch see the file mid-handback

	// ...record the attempt while it is frozen...
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	header.History = append(header.History, runWithHistory(t, run, 0))
	frozenData, err := task.Encode(header, []byte("# "+watchTestID+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(frozenPath, frozenData, 0o644); err != nil {
		t.Fatal(err)
	}

	// ...and unfreeze to plain.
	if err := os.Rename(frozenPath, filepath.Join(cfg.Mailbox.Blocked, watchTestID+".md")); err != nil {
		t.Fatal(err)
	}

	select {
	case code := <-done:
		if code != watchExitOK {
			t.Errorf("exit code = %d, want 0\noutput:\n%s", code, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the watch did not finish after the handback:\n%s", out.String())
	}

	s := out.String()
	for _, want := range []string{
		"claimed, running as " + run,
		"container started",
		"has no container",
		"exit 0 in 2m0s",
		"log discarded, agent.logDir unset",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("output should contain %q:\n%s", want, s)
		}
	}
}

// Between state changes the watch says one line when the log gains a line:
// the first output, then a heartbeat once the beat has passed. No new line,
// no heartbeat.
func TestWatchHeartbeatsOnNewLogLines(t *testing.T) {
	cfg := watchTestCfg(t)
	run, err := task.NewRunID()
	if err != nil {
		t.Fatal(err)
	}

	cfg.Agent.LogDir = filepath.Join(t.TempDir(), "logs")
	logPath := filepath.Join(cfg.Agent.LogDir, watchTestID, "coder-"+run+".log")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte("thinking about it\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(cfg.Mailbox.Active, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := task.Encode(task.Header{ID: watchTestID, Agent: "coder"}, []byte("# "+watchTestID+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Mailbox.Active, watchTestID+"."+run+".md.wip"), data, 0o644); err != nil {
		t.Fatal(err)
	}

	// A stopped clock: the watch's elapsed time is whatever this says.
	start := time.Now()
	var mu sync.Mutex
	now := start
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	fake := func(ctx context.Context, r string) (*docker.RunInfo, error) {
		return &docker.RunInfo{
			ID:     "0123456789abcdef0123456789abcdef",
			State:  "running",
			Labels: map[string]string{docker.LabelAgent: "coder"},
		}, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out safeBuffer
	done := make(chan int, 1)
	go func() {
		code, _ := watchTask(ctx, cfg, watchTestID, watchOptions{RunState: fake, Now: clock, Beat: 10 * time.Second}, &out)
		done <- code
	}()

	waitFor := func(want string, d time.Duration) {
		t.Helper()
		deadline := time.Now().Add(d)
		for !strings.Contains(out.String(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("the watch never said %q:\n%s", want, out.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor("first output: thinking about it", 5*time.Second)

	// New log line, and the beat has passed: a heartbeat with the elapsed time
	// and the new line.
	if err := os.WriteFile(logPath, []byte("thinking about it\nran the tests\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	advance(11 * time.Second)
	waitFor("11s elapsed, run "+run+": ran the tests", 5*time.Second)

	// No new line: nothing more is said, even though beats keep passing.
	advance(60 * time.Second)
	time.Sleep(1500 * time.Millisecond)
	if n := strings.Count(out.String(), "elapsed, run"); n != 1 {
		t.Errorf("the watch said %d heartbeats with nothing new, want 1:\n%s", n, out.String())
	}

	cancel()
	select {
	case code := <-done:
		if code != watchExitInterrupted {
			t.Errorf("exit code = %d, want 130 after cancel", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not return after its context ended")
	}
}

// A task that leaves the queue without ever being claimed - moved to blocked
// or deleted - is a not-found: it never started.
func TestWatchGivesUpOnATaskThatLeavesTheQueue(t *testing.T) {
	cfg := watchTestCfg(t)
	activePath := writeWatchedTask(t, cfg.Mailbox.Active, watchTestID, task.Header{ID: watchTestID, Agent: "coder"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out safeBuffer
	done := make(chan int, 1)
	go func() {
		code, _ := watchTask(ctx, cfg, watchTestID, watchOptions{RunState: noDaemon}, &out)
		done <- code
	}()

	waitFor := func(want string, d time.Duration) {
		t.Helper()
		deadline := time.Now().Add(d)
		for !strings.Contains(out.String(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("the watch never said %q:\n%s", want, out.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor("queued, no run yet", 5*time.Second)

	if err := os.MkdirAll(cfg.Mailbox.Blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(activePath, filepath.Join(cfg.Mailbox.Blocked, watchTestID+".md")); err != nil {
		t.Fatal(err)
	}

	select {
	case code := <-done:
		if code != watchExitNotFound {
			t.Errorf("exit code = %d, want 3\noutput:\n%s", code, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the watch did not give up:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "never started") {
		t.Errorf("output should say the task never started:\n%s", out.String())
	}
}

// A queued task that is deleted is the same not-found: it never started.
func TestWatchGivesUpOnADeletedTask(t *testing.T) {
	cfg := watchTestCfg(t)
	activePath := writeWatchedTask(t, cfg.Mailbox.Active, watchTestID, task.Header{ID: watchTestID, Agent: "coder"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out safeBuffer
	done := make(chan int, 1)
	go func() {
		code, _ := watchTask(ctx, cfg, watchTestID, watchOptions{RunState: noDaemon}, &out)
		done <- code
	}()

	waitFor := func(want string, d time.Duration) {
		t.Helper()
		deadline := time.Now().Add(d)
		for !strings.Contains(out.String(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("the watch never said %q:\n%s", want, out.String())
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitFor("queued, no run yet", 5*time.Second)
	if err := os.Remove(activePath); err != nil {
		t.Fatal(err)
	}

	select {
	case code := <-done:
		if code != watchExitNotFound {
			t.Errorf("exit code = %d, want 3\noutput:\n%s", code, out.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("the watch did not give up:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "left the queue without starting a run") {
		t.Errorf("output should say the task left the queue:\n%s", out.String())
	}
}

// Nothing is written: the two mailbox directories hold exactly the same
// files before and after the watch, and no log directory appears for a task
// the watch only reports.
func TestWatchWritesNothing(t *testing.T) {
	cfg := watchTestCfg(t)
	cfg.Agent.LogDir = filepath.Join(t.TempDir(), "logs")
	writeWatchedTask(t, cfg.Mailbox.Active, watchTestID, task.Header{ID: watchTestID, Agent: "coder"})

	snapshot := func() []string {
		var names []string
		err := filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if !d.IsDir() {
				names = append(names, p)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		return names
	}
	before := snapshot()

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the first look happens anyway, then the wait is over
	var out safeBuffer
	if _, err := watchTask(ctx, cfg, watchTestID, watchOptions{RunState: noDaemon}, &out); err != nil {
		t.Fatalf("watchTask: %v", err)
	}
	if !strings.Contains(out.String(), "queued, no run yet") {
		t.Errorf("the watch should have made its first look:\n%s", out.String())
	}

	if after := snapshot(); !slices.Equal(after, before) {
		t.Errorf("the watch changed the tree:\nbefore %v\nafter  %v", before, after)
	}
	if _, err := os.Stat(cfg.Agent.LogDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a watch must not create a log directory: %v", err)
	}
}
