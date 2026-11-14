package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
)

// The ref for these tests: a name, the id it stands for, and the pattern
// that finds it by name, the way every task command resolves now.
const (
	cancelTestName = "cancel-me"
	cancelTestID   = cancelTestName + "-1a2b3c4d"
	cancelTestRef  = cancelTestName + "*"
)

// cancelTestRun is the run a cancelled task was running as.
func cancelTestRun(t *testing.T) string {
	t.Helper()
	run, err := task.NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// cancelCfg is a mailbox under a temp directory, the way the other task
// command tests build one.
func cancelCfg(t *testing.T) *OrcAiConfig {
	t.Helper()
	t.Chdir(t.TempDir())
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	return cfg
}

// writeCancelTask writes a task file named name into dir.
func writeCancelTask(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(cancelTicketBody), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// cancelTicketBody is a minimal ticket body: the header is what the cancel
// resolves against, and the body is not read.
const cancelTicketBody = "---\nid: cancel-me-1a2b3c4d\nagent: human\npriority: 5\n---\n# cancel me\n"

// cancelSeams records what the cancel asked of the daemon, with the answers
// a test decides on.
type cancelSeams struct {
	containers map[string][]docker.RunInfo // by task id; a missing key is an empty answer
	stopped    []stoppedRun
}

type stoppedRun struct {
	run   string
	grace time.Duration
}

// installCancelSeams replaces the daemon query and the stop for the test and
// restores both when it ends.
func installCancelSeams(t *testing.T, answers map[string][]docker.RunInfo, codes map[string]int64) *cancelSeams {
	t.Helper()
	seams := &cancelSeams{containers: answers, stopped: nil}

	oldList := listTaskRuns
	listTaskRuns = func(ctx context.Context, taskID string) ([]docker.RunInfo, error) {
		return seams.containers[taskID], nil
	}
	oldStop := stopRun
	stopRun = func(ctx context.Context, run string, grace time.Duration) (int64, error) {
		seams.stopped = append(seams.stopped, stoppedRun{run: run, grace: grace})
		return codes[run], nil
	}
	t.Cleanup(func() {
		listTaskRuns = oldList
		stopRun = oldStop
	})
	return seams
}

// A cancel finds the task's container by its label, stops it with the stop a
// timeout uses - SIGTERM, then the kill after the grace - and says who stopped
// what, with the signal, on the line it prints.
func TestTaskCancelStopsTheTaskRun(t *testing.T) {
	cfg := cancelCfg(t)
	run := cancelTestRun(t)
	writeCancelTask(t, cfg.Mailbox.Active, fmt.Sprintf("%s.%s.md.wip", cancelTestID, run))

	seams := installCancelSeams(t, map[string][]docker.RunInfo{
		cancelTestID: {{
			ID:     "deadbeef0123456789abcdef",
			State:  "running",
			Labels: map[string]string{docker.LabelRun: run, docker.LabelAgent: "coder"},
		}},
	}, map[string]int64{run: 137})

	var out bytes.Buffer
	code, err := cancelTask(context.Background(), cfg, cancelTestRef, &out) // by a pattern, the way every other task command resolves now
	if err != nil {
		t.Fatalf("cancelTask: %v\noutput:\n%s", err, out.String())
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0: a container was stopped\noutput:\n%s", code, out.String())
	}

	s := out.String()
	if !strings.Contains(s, cancelTestID+": run "+run+" cancelled: SIGTERM, killed after "+docker.StopGrace.String()+" if still running; exit 137") {
		t.Errorf("the line does not name the task, the run and the signal:\n%s", s)
	}

	if len(seams.stopped) != 1 {
		t.Fatalf("stopRun called %d times, want 1", len(seams.stopped))
	}
	if seams.stopped[0].run != run {
		t.Errorf("stopped run = %q, want %q", seams.stopped[0].run, run)
	}
	if seams.stopped[0].grace != docker.StopGrace {
		t.Errorf("stop grace = %s, want %s", seams.stopped[0].grace, docker.StopGrace)
	}
}

// More than one container for a task is one that outlived its run: a cancel
// stops every one it finds.
func TestTaskCancelStopsEveryContainerItFinds(t *testing.T) {
	cfg := cancelCfg(t)
	run1, run2 := cancelTestRun(t), cancelTestRun(t)
	writeCancelTask(t, cfg.Mailbox.Active, fmt.Sprintf("%s.%s.md.wip", cancelTestID, run1))

	seams := installCancelSeams(t, map[string][]docker.RunInfo{
		cancelTestID: {
			{ID: "aaaaaaaa0123456789", Labels: map[string]string{docker.LabelRun: run1}},
			{ID: "bbbbbbbb0123456789", Labels: map[string]string{docker.LabelRun: run2}},
		},
	}, map[string]int64{run1: 137, run2: 143})

	var out bytes.Buffer
	code, err := cancelTask(context.Background(), cfg, cancelTestID, &out)
	if err != nil {
		t.Fatalf("cancelTask: %v\noutput:\n%s", err, out.String())
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0\noutput:\n%s", code, out.String())
	}
	if len(seams.stopped) != 2 {
		t.Errorf("stopRun called %d times, want 2\noutput:\n%s", len(seams.stopped), out.String())
	}
}

// A second cancel, and a cancel of anything that is not running, is a no-op
// that says so: nothing is stopped, nothing is renamed, and the exit code
// says the cancel did not apply so a script can tell.
func TestTaskCancelSaysSoWhenNothingIsRunning(t *testing.T) {
	cases := []struct {
		name     string
		fileName string
		dir      func(cfg *OrcAiConfig) string
		wantLine string
	}{
		{
			name:     "queued",
			fileName: cancelTestID + ".md",
			dir:      func(cfg *OrcAiConfig) string { return cfg.Mailbox.Active },
			wantLine: "nothing to cancel: queued, no run yet",
		},
		{
			name:     "run whose container is gone",
			fileName: fmt.Sprintf("%s.%s.md.wip", cancelTestID, cancelTestRun(t)),
			dir:      func(cfg *OrcAiConfig) string { return cfg.Mailbox.Active },
			wantLine: "has no container",
		},
		{
			name:     "in blocked",
			fileName: cancelTestID + ".md",
			dir:      func(cfg *OrcAiConfig) string { return cfg.Mailbox.Blocked },
			wantLine: "no container carries the task's label",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cancelCfg(t)
			path := writeCancelTask(t, tc.dir(cfg), tc.fileName)

			seams := installCancelSeams(t, nil, nil)

			var out bytes.Buffer
			code, err := cancelTask(context.Background(), cfg, cancelTestRef, &out)
			if err != nil {
				t.Fatalf("cancelTask: %v\noutput:\n%s", err, out.String())
			}
			if code != 1 {
				t.Errorf("exit code = %d, want 1: nothing was stopped\noutput:\n%s", code, out.String())
			}
			if !strings.Contains(out.String(), tc.wantLine) {
				t.Errorf("the answer does not say what the task is:\n%s", out.String())
			}
			if len(seams.stopped) != 0 {
				t.Errorf("stopRun called %d times, want 0", len(seams.stopped))
			}

			// The no-op is a no-op: the file is where it was.
			if _, err := os.Stat(path); err != nil {
				t.Errorf("the ticket moved: %v", err)
			}
		})
	}
}

// A ref the mailbox does not hold is a not-found, said as such.
func TestTaskCancelOfAnUnknownTask(t *testing.T) {
	cfg := cancelCfg(t)
	installCancelSeams(t, nil, nil)

	var out bytes.Buffer
	code, err := cancelTask(context.Background(), cfg, "no-such-task", &out)
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	if err == nil || !strings.Contains(err.Error(), "no task matches") {
		t.Errorf("err = %v, want a no-match answer", err)
	}
}
