// These tests drive the status command against a mailbox on disk and a
// container answer supplied by the test: one task in each state, a .wip with
// no container, a .wip whose container has ended and a .wip with no run id to
// ask about, a task held by an unmet dependency and one held by a satisfied
// one, an empty mailbox, a mailbox with no directories at all, a refused
// bucket, a task whose log is missing, an executing bucket across two agents,
// a run nobody gave an agent, a task file that will not parse, the summary's
// two columns down to the character, and the size and age formats on their
// own. One of them fingerprints the mailbox before and after, because the
// report writes nothing.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
)

// statusTestCfg is a config with the defaults made absolute to a fresh
// directory and a log directory the report can look in, the same shape the
// other command tests take.
func statusTestCfg(t *testing.T) *OrcAiConfig {
	t.Helper()
	t.Chdir(t.TempDir())
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.Agent.LogDir = filepath.Join(t.TempDir(), "logs")
	return cfg
}

// writeStatusTask writes a task file under name in dir with the given header,
// its mtime set to mod when one is given, and answers the path.
func writeStatusTask(t *testing.T, dir, name string, h task.Header, mod time.Time) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := task.Encode(h, []byte("# "+h.ID+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if !mod.IsZero() {
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// writeStatusLog writes a run log of size bytes, last written at mod, at the
// path runLogPath names for the task.
func writeStatusLog(t *testing.T, cfg *OrcAiConfig, id, agent, run string, size int64, mod time.Time) {
	t.Helper()
	path, err := runLogPath(cfg, id, agent, run)
	if err != nil || path == "" {
		t.Fatalf("runLogPath: %v (%q)", err, path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	if !mod.IsZero() {
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
}

// mailboxFiles is every file under the mailbox and the log directory, each one
// named with its size and its mtime, sorted: the fingerprint a report is
// compared against to prove it wrote nothing - not a byte, not a rename, and
// not so much as a touch. A log directory the report invented for a task that
// has no log turns up here too, as an entry of its own.
func mailboxFiles(cfg *OrcAiConfig) []string {
	var out []string
	for _, dir := range []string{cfg.Mailbox.Active, cfg.Mailbox.Blocked, cfg.Mailbox.Complete, cfg.Agent.LogDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			line := filepath.Join(dir, e.Name())
			if info, err := e.Info(); err == nil {
				line += fmt.Sprintf(" %d %s", info.Size(), info.ModTime().UTC().Format(time.RFC3339Nano))
			}
			out = append(out, line)
		}
	}
	return out
}

// statusTestMailbox is one task in each state of the mailbox, with a
// container behind two of the runs and none behind the third. The ids are the
// ones the tests name below.
type statusTestMailbox struct {
	queuedID, queuedDepOKID, waitingID string
	coderID, reviewID, stuckID         string
	draftID, blockedID                 string
	completeIDs                        []string
	runCoder, runReview, runStuck      string
	asked                              int
}

func setupStatusMailbox(t *testing.T, cfg *OrcAiConfig, now time.Time) *statusTestMailbox {
	t.Helper()
	m := &statusTestMailbox{
		queuedID:      "alpha-11112222",
		queuedDepOKID: "beta-33334444",
		waitingID:     "gamma-55556666",
		coderID:       "login-crash-1a4b3c4d",
		reviewID:      "fix-backup-5fb761e4",
		stuckID:       "omega-77778888",
		draftID:       "delta-99990000",
		blockedID:     "epsilon-12121212",
		completeIDs:   []string{"finished-34343434", "zeta-56565656"},
		runCoder:      "9a6ce4f11122",
		runReview:     "0badf00d3344",
		runStuck:      "deadbeef9900",
	}

	// active: two bare tasks, one bare task held by a dependency, two runs in
	// flight and one run with no container behind it.
	writeStatusTask(t, cfg.Mailbox.Active, m.queuedID+".md", task.Header{
		ID: m.queuedID, Agent: "coder", Priority: 2,
	}, now.Add(-3*time.Hour))
	writeStatusTask(t, cfg.Mailbox.Active, m.queuedDepOKID+".md", task.Header{
		ID: m.queuedDepOKID, Agent: "coder", Priority: 3,
		DependsOn: []string{m.completeIDs[0]},
	}, now.Add(-2*time.Hour))
	writeStatusTask(t, cfg.Mailbox.Active, m.waitingID+".md", task.Header{
		ID: m.waitingID, Agent: "review", Priority: 1,
		DependsOn: []string{m.blockedID},
	}, now.Add(-2*time.Hour))
	writeStatusTask(t, cfg.Mailbox.Active, m.coderID+"."+m.runCoder+".md.wip", task.Header{
		ID: m.coderID, Agent: "coder", Priority: 1,
	}, now.Add(-30*time.Minute))
	writeStatusTask(t, cfg.Mailbox.Active, m.reviewID+"."+m.runReview+".md.wip", task.Header{
		ID: m.reviewID, Agent: "coder", Priority: 2,
	}, now.Add(-35*time.Minute))
	writeStatusTask(t, cfg.Mailbox.Active, m.stuckID+"."+m.runStuck+".md.wip", task.Header{
		ID: m.stuckID, Agent: "coder", Priority: 4,
	}, now.Add(-40*time.Minute))

	// blocked: a draft, still being written, and a plain ticket held back.
	writeStatusTask(t, cfg.Mailbox.Blocked, m.draftID+".md.draft", task.Header{
		ID: m.draftID, Agent: "coder",
	}, now.Add(-24*time.Hour))
	writeStatusTask(t, cfg.Mailbox.Blocked, m.blockedID+".md", task.Header{
		ID: m.blockedID, Agent: "review", Priority: 1,
	}, now.Add(-24*time.Hour))

	// complete: two finished tickets, one of them the waiting task's
	// dependency's answer.
	for _, id := range m.completeIDs {
		writeStatusTask(t, cfg.Mailbox.Complete, id+".md", task.Header{
			ID: id, Agent: "coder", Priority: 1,
		}, now.Add(-48*time.Hour))
	}

	// The daemon's half of the answer: a running container for two of the runs,
	// and none for the third, which is what makes it stuck. The review run's
	// label says review, not the coder its header named, so the bucket the
	// task lands in is the label's.
	agents := map[string]string{m.runCoder: "coder", m.runReview: "review"}
	realState := statusRunState
	statusRunState = func(ctx context.Context, run string) (*docker.RunInfo, error) {
		m.asked++
		if agent, ok := agents[run]; ok {
			return &docker.RunInfo{
				ID:     run + "0000000000",
				State:  "running",
				Labels: map[string]string{docker.LabelRun: run, docker.LabelAgent: agent},
			}, nil
		}
		return nil, nil
	}
	t.Cleanup(func() { statusRunState = realState })

	// A log for the coder run only: every other task's log columns are -,
	// which is also the missing-log case. The size is the one the command's
	// example output reads: 412.3 KiB.
	writeStatusLog(t, cfg, m.coderID, "coder", m.runCoder, 422195, now.Add(-2*time.Minute))
	return m
}

func report(t *testing.T, cfg *OrcAiConfig, bucket string, now time.Time) (int, string, error) {
	t.Helper()
	var out bytes.Buffer
	code, err := statusReport(context.Background(), cfg, bucket, statusOptions{Now: func() time.Time { return now }}, &out)
	return code, out.String(), err
}

// The summary counts one line per non-empty bucket, aligned so the counts
// read as a column, and leaves the empty buckets out - here every one of the
// seven has a task, so every one is in.
func TestStatusCountsEveryNonEmptyBucket(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)
	m := setupStatusMailbox(t, cfg, now)

	code, got, err := report(t, cfg, "", now)
	if err != nil {
		t.Fatalf("statusReport: %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0\noutput:\n%s", code, got)
	}
	want := "executing coder     1\n" +
		"executing review    1\n" +
		"queued              2\n" +
		"waiting             1\n" +
		"stuck               1\n" +
		"draft               1\n" +
		"blocked             1\n" +
		"complete            2\n"
	if got != want {
		t.Errorf("summary =\n%s\nwant:\n%s", got, want)
	}

	// Whether a run exists is the daemon's label query, asked once per .wip
	// file and nowhere else: three runs in flight, three answers.
	if m.asked != 3 {
		t.Errorf("the daemon was asked %d times, want 3 - once per .wip file", m.asked)
	}

	// And the report wrote nothing: the mailbox and the logs are what they
	// were before the report ran.
	before := mailboxFiles(cfg)
	if code, _, err := report(t, cfg, "executing", now); err != nil || code != 0 {
		t.Fatalf("statusReport(executing): %v (code %d)", err, code)
	}
	if after := mailboxFiles(cfg); strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Errorf("the report changed the mailbox:\nbefore: %v\nafter:  %v", before, after)
	}
}

// A mailbox where only some states hold work prints only those: an empty
// bucket is left out of the summary, and naming one is refused the same way a
// misspelt one is, because printing nothing answers nobody. A file that is not
// a task in a state - a run's log left in a mailbox directory - is in no
// bucket either.
func TestStatusLeavesEmptyBucketsOut(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)

	writeStatusTask(t, cfg.Mailbox.Blocked, "half-written-11112222.md.draft",
		task.Header{ID: "half-written-11112222", Agent: "coder"}, now.Add(-time.Hour))
	writeStatusTask(t, cfg.Mailbox.Complete, "shipped-33334444.md",
		task.Header{ID: "shipped-33334444", Agent: "review"}, now.Add(-72*time.Hour))
	if err := os.MkdirAll(cfg.Mailbox.Active, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Mailbox.Active, "shipped-33334444.c0ffee00cafe.md.log"),
		[]byte("run output that fell out of the log directory\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, got, err := report(t, cfg, "", now)
	if err != nil {
		t.Fatalf("statusReport: %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0\n%s", code, got)
	}
	want := "draft       1\n" + "complete    1\n"
	if got != want {
		t.Errorf("summary =\n%s\nwant:\n%s", got, want)
	}

	// The four states with nothing in them are not printed, and naming one is
	// refused, with the two that do exist listed in the refusal.
	for _, empty := range []string{"queued", "waiting", "stuck", "executing"} {
		code, _, err := report(t, cfg, empty, now)
		if code != 1 || err == nil {
			t.Errorf("status %s in a mailbox that holds none: code = %d, err = %v; want 1 and a refusal", empty, code, err)
			continue
		}
		_, listed, found := strings.Cut(err.Error(), "the buckets that exist are: ")
		if !found {
			t.Errorf("the refusal for %q should list the buckets that exist:\n%v", empty, err)
			continue
		}
		if !strings.Contains(listed, "draft") || !strings.Contains(listed, "complete") {
			t.Errorf("the refusal for %q should name the two buckets that exist:\n%v", empty, err)
		}
		if strings.Contains(listed, empty) {
			t.Errorf("the refusal for %q should not list the empty bucket:\n%v", empty, err)
		}
	}
}

// Two coders and a reviewer read as two lines, not three: the executing
// buckets are per agent, and the count is the agent's runs. The line is the
// command's example, alignment and all - the counts end in one column,
// two-wide, however long the bucket's label is.
func TestStatusCountsRunsPerAgentNotPerTask(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)

	runs := map[string]string{
		"9a6ce4f11122": "coder",
		"1122334455aa": "coder",
		"0badf00d3344": "review",
	}
	ids := []string{"login-crash-1a4b3c4d", "fix-nav-2b2b2b2b", "sign-off-4c4c4c4c"}
	runIDs := []string{"9a6ce4f11122", "1122334455aa", "0badf00d3344"}
	for i, id := range ids {
		writeStatusTask(t, cfg.Mailbox.Active, id+"."+runIDs[i]+".md.wip",
			task.Header{ID: id, Agent: "coder", Priority: i + 1}, now.Add(-time.Duration(i+1)*time.Minute))
	}
	// A queued task whose count is two digits, to show the counts still line up
	// with the executing labels, which are longer than any plain bucket name.
	for i := 0; i < 11; i++ {
		id := fmt.Sprintf("backlog-%08x", i)
		writeStatusTask(t, cfg.Mailbox.Active, id+".md",
			task.Header{ID: id, Agent: "review", Priority: 3}, now.Add(-time.Hour))
	}

	realState := statusRunState
	statusRunState = func(ctx context.Context, run string) (*docker.RunInfo, error) {
		if agent, ok := runs[run]; ok {
			return &docker.RunInfo{ID: run + "0000000000", State: "running",
				Labels: map[string]string{docker.LabelRun: run, docker.LabelAgent: agent}}, nil
		}
		return nil, nil
	}
	t.Cleanup(func() { statusRunState = realState })

	code, got, err := report(t, cfg, "", now)
	if err != nil || code != 0 {
		t.Fatalf("statusReport: %v (code %d)", err, code)
	}
	want := "executing coder     2\n" +
		"executing review    1\n" +
		"queued             11\n"
	if got != want {
		t.Errorf("summary =\n%s\nwant:\n%s", got, want)
	}
}

// A task can be both queued and waiting, and it says waiting: the
// dependency is the longer wait. A dependency that is finished is not a
// hold, and its task says queued.
func TestStatusTellsQueuedAndWaitingApart(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)
	m := setupStatusMailbox(t, cfg, now)

	code, got, err := report(t, cfg, "queued", now)
	if err != nil {
		t.Fatalf("statusReport(queued): %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0\n%s", code, got)
	}
	for _, id := range []string{m.queuedID, m.queuedDepOKID} {
		if !strings.Contains(got, id) {
			t.Errorf("queued should list %s:\n%s", id, got)
		}
	}
	if strings.Contains(got, m.waitingID) {
		t.Errorf("a task held by an unmet dependency is waiting, not queued:\n%s", got)
	}

	code, got, err = report(t, cfg, "waiting", now)
	if err != nil {
		t.Fatalf("statusReport(waiting): %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0\n%s", code, got)
	}
	if !strings.Contains(got, m.waitingID) {
		t.Errorf("waiting should list %s:\n%s", m.waitingID, got)
	}
	// Waiting without the reason is only half an answer: the dependency
	// still unmet is named on the line.
	if !strings.Contains(got, "waiting on "+m.blockedID) {
		t.Errorf("the waiting line should name the unmet dependency %s:\n%s", m.blockedID, got)
	}
}

// A .wip with no container behind it is stuck, and a stuck bucket does not
// change the exit status: reporting is not a failure.
func TestStatusStuckIsReportedNotFailed(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)
	m := setupStatusMailbox(t, cfg, now)

	code, got, err := report(t, cfg, "stuck", now)
	if err != nil {
		t.Fatalf("statusReport(stuck): %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0: a stuck bucket is a report, not a failure\n%s", code, got)
	}
	if !strings.Contains(got, m.stuckID) || !strings.Contains(got, m.runStuck) {
		t.Errorf("stuck should list %s and its run %s:\n%s", m.stuckID, m.runStuck, got)
	}
}

// A daemon that cannot be asked cannot prove a container is gone, so the runs
// the mailbox says are in flight are reported stuck - the .wip is the fact
// either way - with the reason said once however many runs it leaves, and with
// the exit status still 0.
func TestStatusWithoutADaemonReportsTheRunsAsStuck(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)
	m := setupStatusMailbox(t, cfg, now)

	realState := statusRunState
	statusRunState = func(ctx context.Context, run string) (*docker.RunInfo, error) {
		return nil, errors.New("cannot reach the daemon")
	}
	t.Cleanup(func() { statusRunState = realState })

	var out, warn bytes.Buffer
	code, err := statusReport(context.Background(), cfg, "stuck",
		statusOptions{Now: func() time.Time { return now }, Warn: &warn}, &out)
	if err != nil || code != 0 {
		t.Fatalf("a daemon that will not answer is reported, not failed: code %d, err %v", code, err)
	}
	got := out.String()
	for _, id := range []string{m.coderID, m.reviewID, m.stuckID} {
		if !strings.Contains(got, id) {
			t.Errorf("every .wip the daemon cannot vouch for belongs in stuck, including %s:\n%s", id, got)
		}
	}
	if n := strings.Count(warn.String(), "cannot reach the daemon"); n != 1 {
		t.Errorf("the reason should be said once for the whole report, said %d times:\n%s", n, warn.String())
	}
}

// A container the daemon can see but says has ended is no container behind the
// run: RunContainer removes its own, so one that stopped and stayed is a
// container its server outlived - the host going down, a SIGKILL, a daemon
// restarted without live-restore - and that is a run that ended without the
// server recording it. So an ended container is stuck and not executing, its
// own line is said on stderr, and the exit status is still 0; a container
// Docker reports running, or created with a start in progress, is executing.
func TestStatusCountsOnlyARunningContainerAsExecuting(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)

	runs := []struct {
		id, run string
		info    *docker.RunInfo
	}{
		{"live-run-11111111", "aaaaaaaaaaaa", &docker.RunInfo{
			ID: "aaaaaaaaaaaa0000", State: "running", Status: "Up 4 minutes",
			Labels: map[string]string{docker.LabelRun: "aaaaaaaaaaaa", docker.LabelAgent: "coder"}}},
		{"starting-run-22222222", "bbbbbbbbbbbb", &docker.RunInfo{
			ID: "bbbbbbbbbbbb0000", State: "created", Status: "Created",
			Labels: map[string]string{docker.LabelRun: "bbbbbbbbbbbb", docker.LabelAgent: "coder"}}},
		{"ended-run-33333333", "cccccccccccc", &docker.RunInfo{
			ID: "cccccccccccc0000", State: "exited", Status: "Exited (137) 3 hours ago",
			Labels: map[string]string{docker.LabelRun: "cccccccccccc", docker.LabelAgent: "coder"}}},
	}
	byRun := map[string]*docker.RunInfo{}
	for i, r := range runs {
		writeStatusTask(t, cfg.Mailbox.Active, r.id+"."+r.run+".md.wip",
			task.Header{ID: r.id, Agent: "coder", Priority: i + 1}, now.Add(-time.Duration(i+1)*time.Minute))
		byRun[r.run] = r.info
	}
	realState := statusRunState
	statusRunState = func(ctx context.Context, run string) (*docker.RunInfo, error) {
		return byRun[run], nil
	}
	t.Cleanup(func() { statusRunState = realState })

	var out, warn bytes.Buffer
	code, err := statusReport(context.Background(), cfg, "",
		statusOptions{Now: func() time.Time { return now }, Warn: &warn}, &out)
	if err != nil || code != 0 {
		t.Fatalf("an ended container is reported, not failed: code %d, err %v", code, err)
	}
	want := "executing coder    2\n" + "stuck              1\n"
	if out.String() != want {
		t.Errorf("summary =\n%s\nwant:\n%s", out.String(), want)
	}

	// The container's own line is said once, for the run it ended with, and no
	// live run is dragged into it.
	ended := runs[2]
	if n := strings.Count(warn.String(), fmt.Sprintf("run %s is not running: %s", ended.run, ended.info.Status)); n != 1 {
		t.Errorf("the ended container's line should be said once for its run, said %d times:\n%s", n, warn.String())
	}
	for _, r := range runs[:2] {
		if strings.Contains(warn.String(), r.run) {
			t.Errorf("a run whose container is live should not be explained on stderr: %s (%s):\n%s", r.run, r.id, warn.String())
		}
	}

	// The same reading in the listings: the ended run is in stuck with its run
	// id, so whoever acts on it has the container to look at, and it is in no
	// executing bucket.
	code, got, err := report(t, cfg, "stuck", now)
	if err != nil || code != 0 {
		t.Fatalf("status stuck: code %d, err %v\n%s", code, err, got)
	}
	if !strings.Contains(got, "ended-run-33333333") || !strings.Contains(got, "cccccccccccc") {
		t.Errorf("stuck should list the ended run and its run id:\n%s", got)
	}

	code, got, err = report(t, cfg, "executing", now)
	if err != nil || code != 0 {
		t.Fatalf("status executing: code %d, err %v\n%s", code, err, got)
	}
	if strings.Contains(got, "ended-run-33333333") {
		t.Errorf("a run whose container has exited is not executing:\n%s", got)
	}
	for _, r := range runs[:2] {
		if !strings.Contains(got, r.id) {
			t.Errorf("executing should list %s, whose container Docker reports as live:\n%s", r.id, got)
		}
	}
}

// A container that has ended is stuck whether Docker gives its human line -
// "Exited (137) 3 hours ago" - or only the state word, and a container the
// listing says nothing about is not a running one either: the reason names the
// absence rather than printing blank, because the line is the whole of what
// status knows about how the run ended.
func TestStatusSaysHowTheContainerEnded(t *testing.T) {
	cases := []struct {
		name string
		info *docker.RunInfo
		want string
	}{
		{"docker's human line", &docker.RunInfo{State: "exited", Status: "Exited (1) 12 minutes ago"},
			"Exited (1) 12 minutes ago"},
		{"the state word alone", &docker.RunInfo{State: "dead"}, "dead"},
		{"nothing at all", &docker.RunInfo{}, "state unknown"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := statusTestCfg(t)
			now := time.Now().Truncate(time.Second)
			run := "ffee00ffee00"
			writeStatusTask(t, cfg.Mailbox.Active, "gone-run-11223344."+run+".md.wip",
				task.Header{ID: "gone-run-11223344", Agent: "coder"}, now.Add(-time.Hour))

			realState := statusRunState
			statusRunState = func(ctx context.Context, r string) (*docker.RunInfo, error) {
				return c.info, nil
			}
			t.Cleanup(func() { statusRunState = realState })

			var out, warn bytes.Buffer
			code, err := statusReport(context.Background(), cfg, "",
				statusOptions{Now: func() time.Time { return now }, Warn: &warn}, &out)
			if err != nil || code != 0 {
				t.Fatalf("code %d, err %v\n%s", code, err, out.String())
			}
			if want := "stuck    1\n"; out.String() != want {
				t.Errorf("summary =\n%s\nwant:\n%s", out.String(), want)
			}
			if want := fmt.Sprintf("orc.ai status: run %s is not running: %s\n", run, c.want); warn.String() != want {
				t.Errorf("stderr =\n%s\nwant:\n%s", warn.String(), want)
			}
		})
	}
}

// A run whose container carries no ai.orc.agent label and whose header names no
// agent still has an executing bucket, and that bucket has a name: reading
// "executing" and then a gap reads as a label cut off in the printing, and one
// with nothing after it cannot be typed back. The task's own agent column stays
// -, because a task has no agent to print even where its bucket needs a name.
func TestStatusNamesARunNobodyGaveAnAgent(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)

	writeStatusTask(t, cfg.Mailbox.Active, "orphan-run-11223344.dddddddddddd.md.wip",
		task.Header{ID: "orphan-run-11223344"}, now.Add(-time.Hour))
	realState := statusRunState
	statusRunState = func(ctx context.Context, run string) (*docker.RunInfo, error) {
		return &docker.RunInfo{ID: run + "0000000000", State: "running", Status: "Up 1 hour",
			Labels: map[string]string{docker.LabelRun: run}}, nil
	}
	t.Cleanup(func() { statusRunState = realState })

	code, got, err := report(t, cfg, "", now)
	if err != nil || code != 0 {
		t.Fatalf("status: code %d, err %v\n%s", code, err, got)
	}
	if want := "executing unknown    1\n"; got != want {
		t.Errorf("summary =\n%s\nwant:\n%s", got, want)
	}

	// The name the summary prints is the name the listing takes.
	code, got, err = report(t, cfg, "executing unknown", now)
	if err != nil || code != 0 {
		t.Fatalf("status executing unknown: code %d, err %v\n%s", code, err, got)
	}
	fields := strings.Fields(got)
	if len(fields) != 5 || fields[0] != "orphan-run-11223344" || fields[1] != "-" || fields[2] != "dddddddddddd" {
		t.Errorf("the nameless run should list under its id with - for its agent:\n%s", got)
	}
}

// A bucket that names nothing is refused, with exit 1 and the buckets that
// do exist listed, so the answer to a missed name is the list, not a guess.
func TestStatusRefusesAnUnknownBucket(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)
	m := setupStatusMailbox(t, cfg, now)

	code, _, err := report(t, cfg, "bogus", now)
	if code != 1 {
		t.Errorf("exit code = %d, want 1 for an unknown bucket\n%s", code, err)
	}
	if err == nil {
		t.Fatal("an unknown bucket should be refused")
	}
	for _, want := range []string{`no bucket "bogus"`, "executing coder", "queued", "waiting", "stuck", "draft", "blocked", "complete"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal should name %q:\n%v", want, err)
		}
	}

	// An agent with no runs is a bucket that names nothing, refused the same
	// way, and so is executing itself when no agent has a run - not the case
	// here, where two do.
	code, _, err = report(t, cfg, "executing nobody", now)
	if code != 1 || err == nil {
		t.Errorf("executing nobody: code = %d, err = %v; want 1 and a refusal", code, err)
	}
	if !strings.Contains(err.Error(), "executing coder") {
		t.Errorf("the refusal should list the buckets that exist:\n%v", err)
	}

	// But a bucket that exists is not refused.
	code, got, err := report(t, cfg, "executing review", now)
	if err != nil || code != 0 {
		t.Fatalf("statusReport(executing review): %v (code %d)", err, code)
	}
	if !strings.Contains(got, m.reviewID) {
		t.Errorf("executing review should list %s:\n%s", m.reviewID, got)
	}
}

// The bucket names live in three places that have to agree: the order the summary prints,
// the argument position that decides whether a word is a bucket or a project, and the
// switch in named that answers a name with its tasks. A state added to one and not to
// another is a bucket the report prints and the command line refuses, or one the command
// line offers and the report answers with "no bucket", and only a test notices which. So
// every name in the list is asked of one mailbox that holds a task in each of them.
func TestStatusAnswersEveryBucketItNames(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)
	setupStatusMailbox(t, cfg, now)

	// Every label the summary prints is a name the argument position takes, which is the
	// direction that leaves somebody reading a bucket they cannot ask for.
	code, summary, err := report(t, cfg, "", now)
	if err != nil || code != 0 {
		t.Fatalf("status: code %d, err %v\n%s", code, err, summary)
	}
	for _, line := range strings.Split(summary, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue // the blank at the end of the output, and any line that is no count
		}
		// The first word only: `executing coder` is the bucket plus its agent, and the
		// argument position decides on the word in front.
		if !isStatusBucket(fields[0]) {
			t.Errorf("the summary prints bucket %q, which `status %s` would read as a project or refuse:\n%s", fields[0], fields[0], summary)
		}
	}

	// And every name the argument position takes is answered here, not refused as a name
	// nothing knows. The two-word forms ride along: `executing <agent>` is the same switch.
	for _, name := range append(append([]string{}, statusBucketNames...), "executing coder", "executing review") {
		code, got, err := report(t, cfg, name, now)
		if code != 0 || err != nil {
			t.Errorf("status %q on a mailbox holding every state: code %d, err %v. a name in statusBucketNames that the report cannot answer is the drift, not this fixture.\n%s",
				name, code, err, got)
		}
	}
}

// An empty mailbox prints one line saying so rather than nothing, and it is
// still a 0: printing buckets - even the line that there are none - is
// success.
func TestStatusPrintsAnEmptyMailbox(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)

	for _, dir := range []string{cfg.Mailbox.Active, cfg.Mailbox.Blocked, cfg.Mailbox.Complete} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	code, got, err := report(t, cfg, "", now)
	if err != nil {
		t.Fatalf("statusReport: %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0 for an empty mailbox\n%s", code, got)
	}
	if got != "mailbox is empty\n" {
		t.Errorf("an empty mailbox should print one line saying so, got %q", got)
	}

	code, _, err = report(t, cfg, "queued", now)
	if code != 1 || err == nil {
		t.Errorf("a bucket in an empty mailbox: code = %d, err = %v; want 1 and a refusal", code, err)
	}
	if !strings.Contains(err.Error(), "mailbox is empty") {
		t.Errorf("the refusal should say the mailbox is empty:\n%v", err)
	}
}

// executing lists every agent's runs with the agent named per line,
// executing <agent> narrows to one, and the agent on the line is who the
// container's label says it is, not who the file's header named.
func TestStatusExecutingAcrossAgents(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)
	m := setupStatusMailbox(t, cfg, now)

	code, got, err := report(t, cfg, "executing", now)
	if err != nil {
		t.Fatalf("statusReport(executing): %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0\n%s", code, got)
	}
	for _, want := range []string{m.coderID, "coder", m.runCoder, m.reviewID, "review", m.runReview} {
		if !strings.Contains(got, want) {
			t.Errorf("executing should contain %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, m.stuckID) {
		t.Errorf("a run with no container is stuck, not executing:\n%s", got)
	}
	// The review run's header said coder and its label says review: the
	// label is who ran it.
	line := func(id string) string {
		for _, l := range strings.Split(got, "\n") {
			if strings.Contains(l, id) {
				return l
			}
		}
		t.Fatalf("no line for %s in\n%s", id, got)
		return ""
	}
	if !strings.Contains(line(m.reviewID), "review") {
		t.Errorf("the review run's line should name review, the label's agent:\n%s", line(m.reviewID))
	}
	if !strings.Contains(line(m.coderID), "coder") {
		t.Errorf("the coder run's line should name coder:\n%s", line(m.coderID))
	}

	code, got, err = report(t, cfg, "executing coder", now)
	if err != nil {
		t.Fatalf("statusReport(executing coder): %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0\n%s", code, got)
	}
	if !strings.Contains(got, m.coderID) {
		t.Errorf("executing coder should list %s:\n%s", m.coderID, got)
	}
	if strings.Contains(got, m.reviewID) {
		t.Errorf("executing coder should not list %s:\n%s", m.reviewID, got)
	}
}

// The size and age of the task's newest log are on the line, one decimal and
// a human unit, and coarse; a task with no log reads - in both columns.
func TestStatusShowsTheNewestLog(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)
	m := setupStatusMailbox(t, cfg, now)

	code, got, err := report(t, cfg, "executing coder", now)
	if err != nil {
		t.Fatalf("statusReport: %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0\n%s", code, got)
	}
	if !strings.Contains(got, "412.3 KiB") {
		t.Errorf("the log's size should read 412.3 KiB (one decimal, human unit):\n%s", got)
	}
	if !strings.Contains(got, "2m ago") {
		t.Errorf("the log's age should read 2m ago:\n%s", got)
	}

	// The task whose log is missing shows - in both columns, and still
	// exits 0: a report that found no log is not a failure.
	code, got, err = report(t, cfg, "executing review", now)
	if err != nil {
		t.Fatalf("statusReport: %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0\n%s", code, got)
	}
	for _, l := range strings.Split(got, "\n") {
		if strings.Contains(l, m.reviewID) {
			fields := strings.Fields(l)
			if len(fields) < 5 || fields[3] != "-" || fields[4] != "-" {
				t.Errorf("a task with no log should show - in both log columns:\n%s", l)
			}
		}
	}

	// The newest is by modification time, not by name: an older run's log
	// that is bigger does not win.
	biggerOlder := now.Add(-time.Hour)
	olderRun := "00000000cafe"
	writeStatusLog(t, cfg, m.coderID, "coder", olderRun, 5*1024*1024, biggerOlder)
	_, got, err = report(t, cfg, "executing coder", now)
	if err != nil {
		t.Fatalf("statusReport: %v", err)
	}
	if !strings.Contains(got, "412.3 KiB") {
		t.Errorf("the newest log is the latest mtime, not the biggest file:\n%s", got)
	}
}

// Within a bucket the order is the order the mailbox would claim: priority,
// then oldest first, then id. complete is by id, since priority no longer
// means anything there.
func TestStatusOrdersByClaimOrder(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)

	old, mid := now.Add(-3*time.Hour), now.Add(-time.Hour)
	writeStatusTask(t, cfg.Mailbox.Active, "aaa-11111111.md", task.Header{ID: "aaa-11111111", Agent: "coder", Priority: 1}, old)
	writeStatusTask(t, cfg.Mailbox.Active, "ddd-44444444.md", task.Header{ID: "ddd-44444444", Agent: "coder", Priority: 1}, old)
	writeStatusTask(t, cfg.Mailbox.Active, "bbb-22222222.md", task.Header{ID: "bbb-22222222", Agent: "coder", Priority: 1}, mid)
	writeStatusTask(t, cfg.Mailbox.Active, "ccc-33333333.md", task.Header{ID: "ccc-33333333", Agent: "coder"}, old) // no priority: 5
	// The complete bucket's tasks carry better priorities and older mtimes
	// than their ids would suggest, and still sort by id.
	writeStatusTask(t, cfg.Mailbox.Complete, "zeta-56565656.md", task.Header{ID: "zeta-56565656", Agent: "coder", Priority: 1}, old)
	writeStatusTask(t, cfg.Mailbox.Complete, "finished-34343434.md", task.Header{ID: "finished-34343434", Agent: "coder"}, old.Add(time.Hour))

	code, got, err := report(t, cfg, "queued", now)
	if err != nil {
		t.Fatalf("statusReport(queued): %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0\n%s", code, got)
	}
	// aaa and ddd tie on priority and mtime, and the id decides; bbb is the
	// same priority but newer; ccc's missing priority settles to 5, last.
	want := []string{"aaa-11111111", "ddd-44444444", "bbb-22222222", "ccc-33333333"}
	gotOrder := []string{}
	for _, l := range strings.Split(strings.TrimSpace(got), "\n") {
		gotOrder = append(gotOrder, strings.Fields(l)[0])
	}
	if strings.Join(gotOrder, ",") != strings.Join(want, ",") {
		t.Errorf("queued order = %v, want %v\n%s", gotOrder, want, got)
	}

	code, got, err = report(t, cfg, "complete", now)
	if err != nil {
		t.Fatalf("statusReport(complete): %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0\n%s", code, got)
	}
	gotOrder = []string{}
	for _, l := range strings.Split(strings.TrimSpace(got), "\n") {
		gotOrder = append(gotOrder, strings.Fields(l)[0])
	}
	if strings.Join(gotOrder, ",") != "finished-34343434,zeta-56565656" {
		t.Errorf("complete order = %v, want id order regardless of priority\n%s", gotOrder, got)
	}
}

// A .wip whose name carries no run id has no run to look up, so the daemon is
// not asked about it at all: the file is the whole of what is known, and it
// says a run nobody can find a container for, which is stuck.
func TestStatusWipWithNoRunIDIsStuckWithoutAsking(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)

	writeStatusTask(t, cfg.Mailbox.Active, "no-run-11223344.md.wip",
		task.Header{ID: "no-run-11223344", Agent: "coder"}, now.Add(-time.Hour))

	asked := 0
	realState := statusRunState
	statusRunState = func(ctx context.Context, run string) (*docker.RunInfo, error) {
		asked++
		return nil, nil
	}
	t.Cleanup(func() { statusRunState = realState })

	code, got, err := report(t, cfg, "stuck", now)
	if err != nil || code != 0 {
		t.Fatalf("a .wip with no run id is a report, not a failure: code %d, err %v", code, err)
	}
	if !strings.Contains(got, "no-run-11223344") {
		t.Errorf("a .wip no container can be labelled with is stuck:\n%s", got)
	}
	if asked != 0 {
		t.Errorf("there is no run id to ask the daemon about; it was asked %d times", asked)
	}
}

// The report never makes the log directory it looks in: a task with no log is
// answered with two dashes, not with an empty directory left behind, the way
// watch refuses to make one for a run it only reports.
func TestStatusCreatesNoLogDirectory(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)

	writeStatusTask(t, cfg.Mailbox.Active, "nolog-11223344.md",
		task.Header{ID: "nolog-11223344", Agent: "coder"}, now.Add(-time.Hour))
	writeStatusTask(t, cfg.Mailbox.Complete, "done-55667788.md",
		task.Header{ID: "done-55667788", Agent: "coder"}, now.Add(-time.Hour))

	for _, bucket := range []string{"", "queued", "complete"} {
		if code, got, err := report(t, cfg, bucket, now); err != nil || code != 0 {
			t.Fatalf("status %q: code %d, err %v\n%s", bucket, code, err, got)
		}
	}

	if _, err := os.Stat(cfg.Agent.LogDir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the report made the log directory it only reads (%s): stat err = %v", cfg.Agent.LogDir, err)
	}
}

// agent.logDir unset means run output is saved nowhere, which is a config the
// server runs with: both log columns read -, and the bucket still prints and
// still exits 0.
func TestStatusWithoutALogDirShowsNoLog(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)

	writeStatusTask(t, cfg.Mailbox.Active, "nolog-11223344.md",
		task.Header{ID: "nolog-11223344", Agent: "coder"}, now.Add(-time.Hour))
	cfg.Agent.LogDir = ""

	code, got, err := report(t, cfg, "queued", now)
	if err != nil || code != 0 {
		t.Fatalf("an unsaved run log is a report, not a failure: code %d, err %v", code, err)
	}
	fields := strings.Fields(got)
	if len(fields) != 5 || fields[3] != "-" || fields[4] != "-" {
		t.Errorf("with no log directory both log columns should be -, got:\n%s", got)
	}
}

// The two buckets that live in blocked/ list their tasks: the id, the agent the
// header names, - for the run nobody has started, and the log columns. A draft
// is not in blocked's list and a plain ticket is not in draft's.
func TestStatusListsTheDraftAndBlockedBuckets(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)
	m := setupStatusMailbox(t, cfg, now)

	for _, want := range []struct{ bucket, id, agent string }{
		{"draft", m.draftID, "coder"},
		{"blocked", m.blockedID, "review"},
	} {
		code, got, err := report(t, cfg, want.bucket, now)
		if err != nil || code != 0 {
			t.Fatalf("status %s: code %d, err %v\n%s", want.bucket, code, err, got)
		}
		lines := strings.Split(strings.TrimSpace(got), "\n")
		if len(lines) != 1 {
			t.Errorf("status %s should list exactly one task, got:\n%s", want.bucket, got)
			continue
		}
		fields := strings.Fields(lines[0])
		if len(fields) != 5 || fields[0] != want.id || fields[1] != want.agent {
			t.Errorf("status %s line = %q, want %s then %s:\n%s", want.bucket, lines[0], want.id, want.agent, got)
			continue
		}
		// No run in flight and no log written: the three columns that need
		// either are -, the absence made visible.
		if strings.Join(fields[2:], " ") != "- - -" {
			t.Errorf("status %s should show - for the run and for both log columns, got:\n%s", want.bucket, lines[0])
		}
	}
}

// A task file that will not parse is still counted - a mailbox holding a broken
// file must not lose it from a glance - at the priority a missing one settles
// to, with - for the agent nobody can read out of it.
func TestStatusCountsATaskFileItCannotParse(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)

	if err := os.MkdirAll(cfg.Mailbox.Blocked, 0o755); err != nil {
		t.Fatal(err)
	}
	// Frontmatter opened and never closed: task.Parse refuses it.
	broken := filepath.Join(cfg.Mailbox.Blocked, "broken-11223344.md")
	if err := os.WriteFile(broken, []byte("---\nid: broken-11223344\nagent: coder\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(broken, now, now); err != nil {
		t.Fatal(err)
	}

	code, got, err := report(t, cfg, "", now)
	if err != nil || code != 0 {
		t.Fatalf("status: code %d, err %v", code, err)
	}
	if !strings.Contains(got, "blocked") || !strings.Contains(got, "1") {
		t.Errorf("the unparseable task should still be counted in blocked:\n%s", got)
	}

	code, got, err = report(t, cfg, "blocked", now)
	if err != nil || code != 0 {
		t.Fatalf("status blocked: code %d, err %v", code, err)
	}
	fields := strings.Fields(got)
	if len(fields) != 5 || fields[0] != "broken-11223344" || fields[1] != "-" {
		t.Errorf("an unreadable header is counted with - for its agent, got:\n%s", got)
	}
}

// A count of three digits does not shift the column the one-digit counts end
// in: the count column is as wide as the widest count, so every line of the
// summary ends at the same column however big the mailbox gets.
func TestStatusKeepsTheCountColumnAlignedPastTwoDigits(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)

	for i := 0; i < 103; i++ {
		id := fmt.Sprintf("shipped-%08x", i)
		writeStatusTask(t, cfg.Mailbox.Complete, id+".md",
			task.Header{ID: id, Agent: "coder"}, now.Add(-time.Hour))
	}
	writeStatusTask(t, cfg.Mailbox.Active, "login-crash-1a4b3c4d.9a6ce4f11122.md.wip",
		task.Header{ID: "login-crash-1a4b3c4d", Agent: "coder"}, now)
	writeStatusTask(t, cfg.Mailbox.Active, "holdon-22334455.md",
		task.Header{ID: "holdon-22334455", Agent: "review"}, now.Add(-time.Minute))

	realState := statusRunState
	statusRunState = func(ctx context.Context, run string) (*docker.RunInfo, error) {
		return &docker.RunInfo{ID: run + "0000000000", State: "running",
			Labels: map[string]string{docker.LabelRun: run, docker.LabelAgent: "coder"}}, nil
	}
	t.Cleanup(func() { statusRunState = realState })

	code, got, err := report(t, cfg, "", now)
	if err != nil || code != 0 {
		t.Fatalf("status: code %d, err %v", code, err)
	}
	want := "executing coder     1\n" +
		"queued              1\n" +
		"complete          103\n"
	if got != want {
		t.Errorf("summary =\n%s\nwant:\n%s", got, want)
	}
}

// The newest log is found under the task id, not under the agent: a task that
// ran first as a coder and then as a reviewer reports the reviewer's log, and
// nothing guesses about which agent ran last.
func TestStatusNewestLogIgnoresWhichAgentWroteIt(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)
	id := "twice-11223344"

	writeStatusTask(t, cfg.Mailbox.Active, id+".md", task.Header{ID: id, Agent: "review"}, now.Add(-time.Hour))
	writeStatusLog(t, cfg, id, "coder", "aaaaaaaaaaaa", 1024, now.Add(-3*time.Hour))            // 1.0 KiB, older
	writeStatusLog(t, cfg, id, "review", "bbbbbbbbbbbb", 3*1024*1024, now.Add(-90*time.Minute)) // 3.0 MiB, newer

	code, got, err := report(t, cfg, "queued", now)
	if err != nil || code != 0 {
		t.Fatalf("status queued: code %d, err %v", code, err)
	}
	if !strings.Contains(got, "3.0 MiB") || !strings.Contains(got, "1h ago") {
		t.Errorf("the newest log by mtime is the reviewer's 3.0 MiB one, written 90m ago:\n%s", got)
	}
	if strings.Contains(got, "1.0 KiB") {
		t.Errorf("the older coder log should not be reported:\n%s", got)
	}
}

// A mailbox that is not there at all - a fresh clone, tickets/ never made - is
// an empty one: the glance says so and exits 0, and naming any bucket is the
// same refusal an empty mailbox gets.
func TestStatusOnAMailboxThatDoesNotExist(t *testing.T) {
	cfg := statusTestCfg(t)
	now := time.Now().Truncate(time.Second)

	code, got, err := report(t, cfg, "", now)
	if err != nil || code != 0 {
		t.Fatalf("a mailbox with no directories is empty, not broken: code %d, err %v\n%s", code, err, got)
	}
	if got != "mailbox is empty\n" {
		t.Errorf("summary = %q, want the one line saying the mailbox is empty", got)
	}

	if code, _, err := report(t, cfg, "queued", now); code != 1 || err == nil {
		t.Errorf("naming a bucket in a mailbox that is not there: code %d, err %v; want 1 and a refusal", code, err)
	}
}

// The size and the age are each one small function, tested on their own,
// because the rest of the command builds its lines out of them.
func TestHumanSize(t *testing.T) {
	cases := []struct {
		n    int64
		want string
	}{
		{0, "0 B"},
		{1, "1 B"},
		{1023, "1023 B"},
		{1024, "1.0 KiB"},
		{422195, "412.3 KiB"}, // the size the command's example output reads
		{422336, "412.4 KiB"},
		{1048575, "1.0 MiB"},
		{1258291, "1.2 MiB"},
		{1073741824, "1.0 GiB"},
		{5368709120, "5.0 GiB"},
	}
	for _, c := range cases {
		if got := humanSize(c.n); got != c.want {
			t.Errorf("humanSize(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

func TestHumanAge(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{0, "0m ago"},
		{30 * time.Second, "0m ago"},
		{2 * time.Minute, "2m ago"},
		{59 * time.Minute, "59m ago"},
		{3 * time.Hour, "3h ago"},
		{23*time.Hour + 59*time.Minute, "23h ago"},
		{4 * 24 * time.Hour, "4d ago"},
		{4*24*time.Hour + 12*time.Hour, "4d ago"},
	}
	for _, c := range cases {
		if got := humanAge(c.d); got != c.want {
			t.Errorf("humanAge(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}
