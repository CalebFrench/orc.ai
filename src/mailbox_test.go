package main

import (
	"context"
	"errors"
	"io/fs"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/CalebFrench/task"
)

// mdExt is the default task file extensions, as loadConfig fills it in.
var mdExt = []string{".md"}

func TestFreezeAndUnfreeze(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "t-1.md")
	if err := os.WriteFile(from, []byte("original\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	frozen, err := freeze(from, dir, "", mdExt)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if want := filepath.Join(dir, "t-1.md"+task.FrozenSuffix); frozen != want {
		t.Fatalf("frozen = %q, want %q", frozen, want)
	}
	// .frozen and .wip are mutually exclusive: being edited and being run are
	// different things, and the name should never have to mean both.
	if strings.Contains(filepath.Base(frozen), task.WIPSuffix) {
		t.Errorf("a frozen file should not also claim to be running: %s", frozen)
	}
	if _, err := os.Stat(from); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the original name should be gone, stat: %v", err)
	}

	// The edit happens while the name says so, then one rename publishes it.
	if err := os.WriteFile(frozen, []byte("edited\n"), 0o644); err != nil {
		t.Fatalf("edit: %v", err)
	}

	// Publishing is what turns the claim on: the run suffix arrives here and only
	// here.
	to, err := unfreeze(frozen, "t-1.md"+task.WIPSuffix)
	if err != nil {
		t.Fatalf("unfreeze: %v", err)
	}
	if want := filepath.Join(dir, "t-1.md"+task.WIPSuffix); to != want {
		t.Fatalf("to = %q, want %q", to, want)
	}

	data, err := os.ReadFile(to)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(data) != "edited\n" {
		t.Errorf("content = %q", data)
	}
}

// A second freeze of the same task fails instead of sneaking past the first, which
// is the whole point of the frozen name being a claim.
func TestFreezeRefusesAnAlreadyFrozenTask(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "t-2.md")
	if err := os.WriteFile(from, []byte("x\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	if _, err := freeze(from, dir, "", mdExt); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if _, err := freeze(from, dir, "", mdExt); err == nil {
		t.Fatal("a second freeze should fail")
	}
}

// Publishing never overwrites: the frozen file stays put for a person to sort out.
func TestUnfreezeNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "t-3.md")
	if err := os.WriteFile(from, []byte("new\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	final := filepath.Join(dir, "t-3.md"+task.WIPSuffix)
	if err := os.WriteFile(final, []byte("already there\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	frozen, err := freeze(from, dir, "", mdExt)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}

	if _, err := unfreeze(frozen, "t-3.md"+task.WIPSuffix); err == nil {
		t.Fatal("unfreeze should refuse to overwrite")
	}
	if _, err := os.Stat(frozen); err != nil {
		t.Errorf("the frozen file should still be there for a person: %v", err)
	}

	data, err := os.ReadFile(final)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(data) != "already there\n" {
		t.Errorf("the existing file was changed: %q", data)
	}
}

// Publishing is a rename, so it stays inside the directory the file is frozen in.
// A target elsewhere would be a copy, and a half-copied task under a live name is
// what freezing is there to prevent.
func TestUnfreezePublishesOnlyInItsOwnDirectory(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "t-6.md")
	if err := os.WriteFile(from, []byte("x\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	frozen, err := freeze(from, dir, "", mdExt)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}

	for _, name := range []string{"", "../t-6.md", "subdir/t-6.md", "."} {
		if _, err := unfreeze(frozen, name); err == nil {
			t.Errorf("unfreeze with name %q should fail", name)
		}
	}
	if _, err := os.Stat(frozen); err != nil {
		t.Errorf("the frozen file should be untouched: %v", err)
	}
}

// The run id is in the name from the moment a run owns the file, including while it
// is frozen on the way in, and goes out of it when the file leaves the pipeline.
func TestFreezeCarriesTheRunID(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "note-11223344.md")
	if err := os.WriteFile(from, []byte("body\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	run, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}

	frozen, err := freeze(from, dir, run, mdExt)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if want := "note-11223344." + run + ".md" + task.FrozenSuffix; filepath.Base(frozen) != want {
		t.Fatalf("frozen = %q, want %q", filepath.Base(frozen), want)
	}
	if got := task.RunFromName(frozen, mdExt); got != run {
		t.Errorf("RunFromName = %q, want %q", got, run)
	}
	if got := task.Stem(frozen, mdExt); got != "note-11223344" {
		t.Errorf("Stem = %q, want the task id alone", got)
	}

	claimed, err := unfreeze(frozen, "note-11223344."+run+".md"+task.WIPSuffix)
	if err != nil {
		t.Fatalf("unfreeze: %v", err)
	}
	if want := "note-11223344." + run + ".md" + task.WIPSuffix; filepath.Base(claimed) != want {
		t.Fatalf("claimed as %q, want %q", filepath.Base(claimed), want)
	}
	if strings.Contains(filepath.Base(claimed), task.FrozenSuffix) {
		t.Errorf("a running file is not being edited, so .frozen should be off it: %s", claimed)
	}

	// Back out of the pipeline, and the run id is gone from the name: it names a run
	// that is happening, not one that happened.
	parked, err := moveTask(claimed, filepath.Join(dir, "done"), mdExt)
	if err != nil {
		t.Fatalf("moveTask: %v", err)
	}
	if want := "note-11223344.md"; filepath.Base(parked) != want {
		t.Errorf("parked as %q, want %q", filepath.Base(parked), want)
	}
}

// A .task file keeps its extension through the whole pipeline: frozen, running
// and parked names all carry it, and only the configured list decides what an
// extension is.
func TestFreezeKeepsASecondExtension(t *testing.T) {
	dir := t.TempDir()
	exts := []string{".md", ".task"}
	from := filepath.Join(dir, "build-1ae4cd69.task")
	if err := os.WriteFile(from, []byte("body\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	run, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}

	frozen, err := freeze(from, dir, run, exts)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if want := "build-1ae4cd69." + run + ".task" + task.FrozenSuffix; filepath.Base(frozen) != want {
		t.Fatalf("frozen = %q, want %q", filepath.Base(frozen), want)
	}
	if got := task.Stem(frozen, exts); got != "build-1ae4cd69" {
		t.Errorf("Stem = %q, want the task id", got)
	}

	claimed, err := unfreeze(frozen, task.Stem(frozen, exts)+"."+run+".task"+task.WIPSuffix)
	if err != nil {
		t.Fatalf("unfreeze: %v", err)
	}

	parked, err := moveTask(claimed, dir, exts)
	if err != nil {
		t.Fatalf("moveTask: %v", err)
	}
	if want := "build-1ae4cd69.task"; filepath.Base(parked) != want {
		t.Errorf("parked as %q, want %q", filepath.Base(parked), want)
	}
}

func TestTaskForRun(t *testing.T) {
	cfg := &OrcAiConfig{}
	cfg.Mailbox.Active = t.TempDir()
	cfg.Mailbox.TaskExt = []string{".md", ".task"}

	run, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}

	path := filepath.Join(cfg.Mailbox.Active, "note-11223344."+run+".md"+task.WIPSuffix)
	body := "---\nid: note-11223344\nagent: planner\npriority: 5\n---\nbody text\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	got, header, err := taskForRun(cfg, run)
	if err != nil {
		t.Fatalf("taskForRun: %v", err)
	}
	if got != path {
		t.Errorf("taskForRun = %q, want %q", got, path)
	}
	if header.Agent != "planner" {
		t.Errorf("header = %+v, want the agent for the heading over the results", header)
	}

	// A run in a second extension is found the same way, by the same run id.
	other, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}
	taskPath := filepath.Join(cfg.Mailbox.Active, "build-1ae4cd69."+other+".task"+task.WIPSuffix)
	taskBody := "---\nid: build-1ae4cd69\nagent: planner\npriority: 5\n---\nbody\n"
	if err := os.WriteFile(taskPath, []byte(taskBody), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got, _, err := taskForRun(cfg, other); err != nil || got != taskPath {
		t.Errorf("taskForRun(%q) = %q, %v; want the .task file", other, got, err)
	}

	// A well formed id nothing runs under, and anything that could not be one, both
	// come back as nothing running rather than a filesystem error or a glob.
	third, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}
	for _, token := range []string{third, "", "*", "../note-11223344", "note-11223344:1", "NotHexNotHex00"} {
		_, _, err := taskForRun(cfg, token)
		if err == nil || !strings.Contains(err.Error(), "nothing is running") {
			t.Errorf("taskForRun(%q) = %v, want nothing is running", token, err)
		}
	}
}

func TestRecordHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "login-crash-aaaaaaaa.md.wip")

	body := []byte("## Plan\n\n- restart the auth service\n")
	original, err := task.Encode(
		task.Header{ID: "login-crash-aaaaaaaa", Agent: "planner", Priority: 2}, body)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	// Deliberately not UTC: written as UTC, an attempt has to read back as the same
	// instant rather than the same wall clock in whatever zone the machine is in.
	start := time.Date(2026, 11, 6, 1, 2, 3, 0, time.FixedZone("UTC-6", -6*3600))
	end := start.Add(90 * time.Second)

	if err := recordHistory(path, task.HistoryEntry{
		Agent: "planner", Start: start, End: end, Exit: 0,
	}); err != nil {
		t.Fatalf("recordHistory: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	header, got, err := task.Parse(data)
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, data)
	}

	// Everything that was there survives; only history grows.
	if header.ID != "login-crash-aaaaaaaa" || header.Agent != "planner" || header.Priority != 2 {
		t.Errorf("header changed: %+v", header)
	}
	if string(got) != string(body) {
		t.Errorf("body changed:\n%q", got)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %+v, want one entry", header.History)
	}

	entry := header.History[0]
	if entry.Agent != "planner" || entry.Exit != 0 {
		t.Errorf("entry = %+v", entry)
	}
	if !entry.Start.Equal(start) || !entry.End.Equal(end) {
		t.Errorf("times = %v -> %v, want %v -> %v", entry.Start, entry.End, start, end)
	}

	// Flow style, so an attempt is one entry rather than a block of lines.
	if !strings.Contains(string(data), "{agent: planner,") {
		t.Errorf("attempt should be a flow-style entry:\n%s", data)
	}
	// ...and written in UTC: a run that started at 1:02 in UTC-6 is 07:02Z, with no
	// local offset anywhere in the file.
	if !strings.Contains(string(data), "2026-11-06T07:02:03Z") {
		t.Errorf("start should read as 2026-11-06T07:02:03Z:\n%s", data)
	}
	if strings.Contains(string(data), "-06:00") {
		t.Errorf("history should carry no local offset:\n%s", data)
	}

	if err := recordHistory(path, task.HistoryEntry{
		Agent: "reviewer", Start: end, End: end.Add(5 * time.Second), Exit: 1,
	}); err != nil {
		t.Fatalf("recordHistory: %v", err)
	}

	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	header, _, err = task.Parse(data)
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, data)
	}
	if len(header.History) != 2 {
		t.Fatalf("history = %+v, want two entries", header.History)
	}
	if header.History[0].Agent != "planner" || header.History[1].Agent != "reviewer" {
		t.Errorf("attempts out of order: %+v", header.History)
	}
	if header.History[1].Exit != 1 {
		t.Errorf("second attempt exit = %d, want 1", header.History[1].Exit)
	}
}

// A file that arrives as plain markdown, with no frontmatter at all, gains one.
func TestRecordHistoryAddsFrontmatter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "note-11223344.md.wip")
	if err := os.WriteFile(path, []byte("just a note\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	if err := recordHistory(path, task.HistoryEntry{Agent: "planner", Start: now, End: now, Exit: -1}); err != nil {
		t.Fatalf("recordHistory: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	header, body, err := task.Parse(data)
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, data)
	}
	if string(body) != "just a note\n" {
		t.Errorf("body = %q", body)
	}
	if len(header.History) != 1 || header.History[0].Exit != -1 {
		t.Errorf("history = %+v, want one failed attempt", header.History)
	}
}

// deadDocker points DOCKER_HOST at a socket that accepts connections and never
// answers. A run that reaches the container call sits in its first request
// until its context ends: the test gets a run that is started, .wip and holding
// its slot, with no daemon to ask and nothing to ask of it.
func deadDocker(t *testing.T) {
	t.Helper()

	sock := filepath.Join(t.TempDir(), "docker.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { l.Close() })

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			// Hold the connection and say nothing: the request sits unanswered
			// until the client's context gives up on it.
			_ = conn
		}
	}()

	t.Setenv("DOCKER_HOST", "unix://"+sock)
}

// delayedDocker points DOCKER_HOST at a socket that accepts a connection, holds
// it for hold and hangs up. A run that reaches the container call sits in its
// first request until the hang-up, when the request fails and the run ends on
// its own - no daemon to ask, no context to cancel - handing its file to
// blocked and giving its slot back. That is what a started run that finishes
// in the middle of a test needs, as opposed to deadDocker's, which runs until
// the context ends.
func delayedDocker(t *testing.T, hold time.Duration) {
	t.Helper()

	sock := filepath.Join(t.TempDir(), "docker.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { l.Close() })

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				time.Sleep(hold)
				c.Close()
			}(conn)
		}
	}()

	t.Setenv("DOCKER_HOST", "unix://"+sock)
}

// queuedCfg is a config that can carry a task all the way to the container
// call: a real repository to cut the worktree from, and the mailbox pointed at
// fresh directories that poll fast enough that a tick is measured in
// milliseconds, not the default half-second.
func queuedCfg(t *testing.T, agents map[string]AgentSpec) (cfg *OrcAiConfig, active, blocked string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	// The machine lock lives under the config directory, so a test names one of its
	// own: no test takes the lock the servers on this machine take, and a test that
	// wants two servers sharing one lock sets it once for both of them.
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	repo := t.TempDir()
	gitRepo(t, repo)

	mb, _, _, _ := newMailbox(t)
	cfg = gitCfg(t, repo, filepath.Join(t.TempDir(), "worktrees"))
	cfg.Docker.Image = "orc.ai"
	cfg.Mailbox = mb.Mailbox
	cfg.Mailbox.TaskExt = []string{".md"}
	cfg.Mailbox.Poll = 10 * time.Millisecond
	cfg.Agents = agents
	// The poll asks the machine how full it is on every tick it could start on, and a
	// machine that will not answer is a tick skipped. These tests are about the gate and
	// the ticket, so the machine answers "nothing of ours is up" and the gate alone is
	// the limit. A test that wants the machine's answer makes one with newFakeMachine.
	emptyMachine(t)
	return cfg, mb.Mailbox.Active, mb.Mailbox.Blocked
}

// queuedTask writes one task file into active and answers its path.
func queuedTask(t *testing.T, active, id, agent string) string {
	t.Helper()
	path := filepath.Join(active, id+".md")
	body := "---\nid: " + id + "\nagent: " + agent + "\npriority: 5\n---\n\n## " + id + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// wipOf is the files in dir that carry a run name for id: <id>.<run id>.md.wip.
// An <id>.md.wip with no run id in it - the name this design never makes - is
// reported by none of these, which is why the "nothing but the bare name"
// assertions use taskNames instead.
func wipOf(dir, id string) []string {
	m, err := filepath.Glob(filepath.Join(dir, id+".*"+task.WIPSuffix))
	if err != nil {
		return nil
	}
	var out []string
	for _, p := range m {
		trimmed := strings.TrimSuffix(filepath.Base(p), task.WIPSuffix)
		if strings.HasSuffix(trimmed, ".md") && len(trimmed) > len(id)+len(".md") {
			out = append(out, p)
		}
	}
	return out
}

// taskNames is everything in dir that carries id's name: the bare file and
// every stamped and suffixed form of it. A queued task is exactly one entry, its
// bare name - the same as it was before the mailbox noticed it - and a task
// in flight is exactly one stamped name, with nothing else for that id. An
// <id>.md.wip with no run id in the name, which wipOf cannot see, is one of the
// "everything" this helper reports.
func taskNames(dir, id string) []string {
	m, err := filepath.Glob(filepath.Join(dir, id+".*"))
	if err != nil {
		return nil
	}
	sort.Strings(m)
	return m
}

// rewriteTask replaces path's contents the way a save that lands atomically
// does - a write to the side and one rename over - so a poll sees the old file
// or the new one, never the save half-landed. The rename is also what gives the
// file its fresh mtime, so the two intervals it takes to be seen again start
// here.
func rewriteTask(t *testing.T, path, body string) {
	t.Helper()

	tmp, err := os.CreateTemp(filepath.Dir(path), ".rewrite-*")
	if err != nil {
		t.Fatalf("rewrite temp: %v", err)
	}
	name := tmp.Name()
	tmp.Close()
	if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
	if err := os.Rename(name, path); err != nil {
		t.Fatalf("rewrite: %v", err)
	}
}

// historyOf is the history entries a task file carries.
func historyOf(t *testing.T, path string) []task.HistoryEntry {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return header.History
}

// TestQueuedTaskStaysBareUntilItsSlot drives the mailbox with an agent at max
// 1 and two tasks for it. The first takes the one slot and is claimed with
// its run stamp at the moment it takes it. The second, which arrives while the
// slot is held, is then watched continuously: in every moment the first still
// runs it is a bare <id>.md - no run stamp, no suffix, the same file it was
// before the mailbox noticed it - and it becomes .wip only after the first has
// finished, in this same server, when the slot comes back. Rewrites while it
// waits queue nothing: it comes back with exactly one history entry.
func TestQueuedTaskStaysBareUntilItsSlot(t *testing.T) {
	delayedDocker(t, 500*time.Millisecond)
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 1},
	})
	const first, second = "first-run-11112222", "second-run-33334444"
	queuedTask(t, active, first, "coder")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveMailbox(ctx, holderOf(cfg), active, newSubmissions(), nil, nil)

	// The first takes the slot and is claimed at that moment: the run id and
	// the .wip name appear together, when the run is about to start.
	eventually(t, 10*time.Second, "the first task to be claimed", func() bool {
		return len(wipOf(active, first)) == 1
	})
	if names := taskNames(active, first); len(names) != 1 || len(wipOf(active, first)) != 1 {
		t.Fatalf("the first task's names in active = %v, want its stamped .wip and nothing else", names)
	}

	// The second arrives while the first holds the slot, and is rewritten
	// twice while it waits: a rewrite is not a second queue, it is the same
	// task with a fresh mtime.
	secondPath := queuedTask(t, active, second, "coder")
	for _, note := range []string{"rewritten once while queued", "rewritten twice while queued"} {
		rewriteTask(t, secondPath, "---\nid: "+second+"\nagent: coder\npriority: 5\n---\n\n## "+second+"\n"+note+"\n")
	}

	// The watch: while the first still runs, the second must be nothing but
	// its bare name. The first is checked first in every sample, because a run
	// hands its file to blocked before it gives its slot back, so a sample that
	// sees the first in blocked may already see the second claimed.
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(blocked, first+".md")); err == nil {
			break
		}
		if names := taskNames(active, second); len(names) != 1 || names[0] != secondPath {
			t.Fatalf("the queued task wore something but its bare name while the first ran: %v", names)
		}
		if _, err := os.Stat(secondPath); err != nil {
			t.Fatalf("the queued task is not a bare file while the first runs: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the first task never came back to blocked")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// The slot is free again, and the second is claimed only now - in this
	// server, without a restart, when its turn comes: the run stamp and the
	// .wip suffix appear at that moment and nowhere else.
	eventually(t, 10*time.Second, "the second task to be claimed", func() bool {
		return len(wipOf(active, second)) == 1
	})
	eventually(t, 10*time.Second, "the second task to come back to blocked", func() bool {
		_, err := os.Stat(filepath.Join(blocked, second+".md"))
		return err == nil
	})

	// One entry a piece, not two: the rewrites while queued queued nothing.
	if h := historyOf(t, filepath.Join(blocked, first+".md")); len(h) != 1 {
		t.Errorf("the first task's history = %d entries, want one", len(h))
	}
	if h := historyOf(t, filepath.Join(blocked, second+".md")); len(h) != 1 {
		t.Errorf("the second task's history = %d entries, want one", len(h))
	}
	for _, id := range []string{first, second} {
		if names := taskNames(active, id); len(names) != 0 {
			t.Errorf("nothing of %s may be left in active: %v", id, names)
		}
	}
}

// TestShutdownLeavesAQueuedTaskBare is the shutdown half of the ticket: with
// every slot taken, nothing happens to a queued task - no run id minted, no
// rename, no history entry - and a shutdown that finds it still waiting leaves
// the bare file behind, the same file it was before the mailbox noticed it.
func TestShutdownLeavesAQueuedTaskBare(t *testing.T) {
	deadDocker(t)
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 1},
	})
	const first, second = "held-run-55556666", "queued-run-77778888"
	queuedTask(t, active, first, "coder")

	ctx, cancel := context.WithCancel(context.Background())
	go serveMailbox(ctx, holderOf(cfg), active, newSubmissions(), nil, nil)

	eventually(t, 10*time.Second, "the first task to be claimed", func() bool {
		return len(wipOf(active, first)) == 1
	})

	// The second arrives while the one slot is held, and stays there.
	secondPath := queuedTask(t, active, second, "coder")
	time.Sleep(200 * time.Millisecond) // several ticks, with the slot held

	// While every slot is taken, nothing of the second is touched: it is the
	// bare file, with no run stamp and no other form of it anywhere.
	if names := taskNames(active, second); len(names) != 1 || names[0] != secondPath {
		t.Fatalf("with every slot taken, the queued task is not its bare name: %v", names)
	}

	// Shutdown with the second still waiting.
	cancel()
	eventually(t, 10*time.Second, "the first task to come back to blocked", func() bool {
		_, err := os.Stat(filepath.Join(blocked, first+".md"))
		return err == nil
	})
	if h := historyOf(t, filepath.Join(blocked, first+".md")); len(h) != 1 {
		t.Errorf("the first task's history = %d entries, want one", len(h))
	}

	// The second never got a slot: bare, with no run id minted and no history
	// entry, because nothing ran.
	if names := taskNames(active, second); len(names) != 1 || names[0] != secondPath {
		t.Errorf("the queued task that never got a slot is not its bare name: %v", names)
	}
	if h := historyOf(t, secondPath); len(h) != 0 {
		t.Errorf("nothing ran for the second task, so its history = %d entries, want none", len(h))
	}
	if _, err := os.Stat(filepath.Join(blocked, second+".md")); !os.IsNotExist(err) {
		t.Errorf("nothing ran for the second task, so nothing may be in blocked: %v", err)
	}
}

// TestQueuedTaskRunsAsTheAgentItNamesWhenTheSlotFrees is the ordering the
// ticket is about, from the other side: the agent a run is built from is the
// one the file names at the moment the slot is taken, not the one it named
// when it was first listed. A task queued under one agent, retargeted to
// another while it waits, runs as the second - with the second's slot, side by
// side with the first agent's in-flight run - and the history entry and the
// file name the same agent.
func TestQueuedTaskRunsAsTheAgentItNamesWhenTheSlotFrees(t *testing.T) {
	delayedDocker(t, 500*time.Millisecond)
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder":  {Provider: "p", Model: "m", Max: 1},
		"review": {Provider: "p", Model: "m", Max: 1},
	})
	const first, second = "stay-run-12121212", "move-run-34343434"
	queuedTask(t, active, first, "coder")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveMailbox(ctx, holderOf(cfg), active, newSubmissions(), nil, nil)

	eventually(t, 10*time.Second, "the first task to be claimed", func() bool {
		return len(wipOf(active, first)) == 1
	})

	// The second is written for the coder, whose one slot the first holds: it
	// queues, bare.
	secondPath := queuedTask(t, active, second, "coder")
	time.Sleep(200 * time.Millisecond) // several ticks, with the coder at its max

	// Retarget it while it waits.
	rewriteTask(t, secondPath, "---\nid: "+second+"\nagent: review\npriority: 5\n---\n\n## "+second+"\nretargeted while queued\n")

	// Its slot - the review's, which was free all along - is taken, and the
	// run is built from the file as it reads it now: review. It may start
	// while the first still runs; that is the side by side the poll did not
	// change.
	eventually(t, 10*time.Second, "the retargeted task to be claimed", func() bool {
		return len(wipOf(active, second)) == 1
	})
	for _, id := range []string{first, second} {
		eventually(t, 10*time.Second, id+" to come back to blocked", func() bool {
			_, err := os.Stat(filepath.Join(blocked, id+".md"))
			return err == nil
		})
	}

	// The run was review's: the history entry says so, and so does the file it
	// was published under. Under the old order - the agent read when the task
	// was noticed, before the wait - this run would be the coder's, and the
	// entry would name an agent the file no longer carries.
	if h := historyOf(t, filepath.Join(blocked, second+".md")); len(h) != 1 || h[0].Agent != "review" {
		t.Errorf("the retargeted task's history = %+v, want one entry naming review", h)
	}
	data, err := os.ReadFile(filepath.Join(blocked, second+".md"))
	if err != nil {
		t.Fatalf("read the retargeted task: %v", err)
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if header.Agent != "review" {
		t.Errorf("the file names agent %q, want review", header.Agent)
	}
	if h := historyOf(t, filepath.Join(blocked, first+".md")); len(h) != 1 || h[0].Agent != "coder" {
		t.Errorf("the first task's history = %+v, want one entry naming coder", h)
	}
}

// TestDifferentAgentsRunSideBySide is the queueing behaviour the poll did not
// change: two agents with a slot free run at the same time, whatever the other
// is doing, and a third task whose agent is at its max waits - bare, with no
// run id minted and nothing written for it, like it did before.
func TestDifferentAgentsRunSideBySide(t *testing.T) {
	deadDocker(t)
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder":  {Provider: "p", Model: "m", Max: 1},
		"review": {Provider: "p", Model: "m", Max: 1},
	})
	const coderA, coderB, reviewT = "coder-one-aaaaaaaa", "coder-two-bbbbbbbb", "review-one-cccccccc"
	queuedTask(t, active, coderA, "coder")
	queuedTask(t, active, reviewT, "review")

	ctx, cancel := context.WithCancel(context.Background())
	go serveMailbox(ctx, holderOf(cfg), active, newSubmissions(), nil, nil)

	// Both run at once: different agents share no limit, so two run names sit
	// in the active directory together.
	eventually(t, 10*time.Second, "both agents to be running side by side", func() bool {
		return len(wipOf(active, coderA)) == 1 && len(wipOf(active, reviewT)) == 1
	})

	// A second task for the coder, whose slot is taken: it waits, bare.
	coderBPath := queuedTask(t, active, coderB, "coder")
	time.Sleep(200 * time.Millisecond) // several ticks, with the coder at its max

	if names := taskNames(active, coderB); len(names) != 1 || names[0] != coderBPath {
		t.Fatalf("a task at its agent's max is not its bare name: %v", names)
	}

	// Shutdown: the two in-flight runs land in blocked with an entry each, and
	// the waiting one stays bare, with no run id minted and no history entry.
	cancel()
	for _, id := range []string{coderA, reviewT} {
		eventually(t, 10*time.Second, id+" to come back to blocked", func() bool {
			_, err := os.Stat(filepath.Join(blocked, id+".md"))
			return err == nil
		})
		if h := historyOf(t, filepath.Join(blocked, id+".md")); len(h) != 1 {
			t.Errorf("%s's history = %d entries, want one", id, len(h))
		}
	}
	if names := taskNames(active, coderB); len(names) != 1 || names[0] != coderBPath {
		t.Errorf("a shutdown with a queued task should leave the bare file: %v", names)
	}
	if h := historyOf(t, coderBPath); len(h) != 0 {
		t.Errorf("nothing ran for the waiting task, so its history = %d entries, want none", len(h))
	}
	if _, err := os.Stat(filepath.Join(blocked, coderB+".md")); !os.IsNotExist(err) {
		t.Errorf("nothing ran for the waiting task, so nothing may be in blocked: %v", err)
	}
}

// TestRefusedTaskGoesToBlockedUnderItsBareName: a task that names an agent the
// config does not have is refused - it goes back to blocked under the name it
// arrived with, nothing ran so nothing is stamped, and it is read from where
// it came.
func TestRefusedTaskGoesToBlockedUnderItsBareName(t *testing.T) {
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 1},
	})
	const id = "orphan-task-deadbeef"
	path := queuedTask(t, active, id, "ghost") // an agent the config does not have

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveMailbox(ctx, holderOf(cfg), active, newSubmissions(), nil, nil)

	back := filepath.Join(blocked, id+".md")
	eventually(t, 5*time.Second, "the refused task to come back to blocked", func() bool {
		_, err := os.Stat(back)
		return err == nil
	})
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the refused task should be out of the active mailbox: %v", err)
	}
	if h := historyOf(t, back); len(h) != 0 {
		t.Errorf("a refused task's history = %d entries, want none", len(h))
	}
}

// queuedTaskPrio is queuedTask with a priority and an explicit mtime, so a test
// can say which of several queued tasks is the oldest rather than trusting the
// order the writes happen to land.
func queuedTaskPrio(t *testing.T, active, id, agent string, priority int, mod time.Time) string {
	t.Helper()
	path := filepath.Join(active, id+".md")
	body := "---\nid: " + id + "\nagent: " + agent + "\npriority: " + strconv.Itoa(priority) + "\n---\n\n## " + id + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
	return path
}

// TestQueuedTasksStartInPriorityOrder is the ordering the ticket is about:
// with more tasks waiting than slots, the next free slot goes to the waiting
// task with the lowest priority, 1 beating 5, and a task that arrives later
// with a better priority starts before one that has been waiting longer -
// waiting is not a claim on the next slot.
func TestQueuedTasksStartInPriorityOrder(t *testing.T) {
	delayedDocker(t, 400*time.Millisecond)
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 1},
	})
	const holder, t5, t1, t3 = "hold-slot-00000000", "prio-five-11111111", "prio-one-22222222", "prio-three-33333333"
	queuedTaskPrio(t, active, holder, "coder", 5, time.Now().Add(-10*time.Second))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveMailbox(ctx, holderOf(cfg), active, newSubmissions(), nil, nil)

	eventually(t, 10*time.Second, "the holder to be claimed", func() bool {
		return len(wipOf(active, holder)) == 1
	})

	// Three more tasks for the same agent, at its one slot, written oldest-
	// first: the p5, then the p1, then the p3. With the old order the queue
	// would run p5, p1, p3; the new order must run p1, p3, p5.
	now := time.Now()
	queuedTaskPrio(t, active, t5, "coder", 5, now.Add(-6*time.Second))
	queuedTaskPrio(t, active, t1, "coder", 1, now.Add(-3*time.Second))
	queuedTaskPrio(t, active, t3, "coder", 3, now.Add(-2*time.Second))

	// The slot frees, and the p1 is the one that starts - not the p5, which
	// has been waiting the longest. While the p1 runs, the p3 and the p5 are
	// still their bare names: nothing below it has been touched.
	eventually(t, 10*time.Second, "the p1 to be claimed", func() bool {
		return len(wipOf(active, t1)) == 1
	})
	for _, id := range []string{t3, t5} {
		if names := taskNames(active, id); len(names) != 1 || names[0] != filepath.Join(active, id+".md") {
			t.Fatalf("%s was touched before the p1 started: %v", id, names)
		}
		if _, err := os.Stat(filepath.Join(blocked, id+".md")); !os.IsNotExist(err) {
			t.Fatalf("%s ran before the p1: %v", id, err)
		}
	}

	// Then the p3, with the p5 still bare while it runs.
	eventually(t, 10*time.Second, "the p3 to be claimed", func() bool {
		return len(wipOf(active, t3)) == 1
	})
	if names := taskNames(active, t5); len(names) != 1 || names[0] != filepath.Join(active, t5+".md") {
		t.Fatalf("%s was touched before the p3 started: %v", t5, names)
	}

	// Then the p5, the oldest of the three and last to run.
	eventually(t, 10*time.Second, "the p5 to be claimed", func() bool {
		return len(wipOf(active, t5)) == 1
	})

	// The runs land in blocked in the order they started - a run hands its
	// file to blocked before it gives its slot back, and a claim is a full run
	// behind the last one - so the order they arrive is the order they started.
	wantOrder := []string{t1, t3, t5}
	var order []string
	deadline := time.Now().Add(30 * time.Second)
	for len(order) < len(wantOrder) {
		for _, id := range wantOrder {
			if slices.Contains(order, id) {
				continue
			}
			if _, err := os.Stat(filepath.Join(blocked, id+".md")); err == nil {
				order = append(order, id)
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("tasks in blocked = %v, want all of %v", order, wantOrder)
		}
		time.Sleep(5 * time.Millisecond)
	}
	for i, id := range wantOrder {
		if order[i] != id {
			t.Fatalf("start order = %v, want %v", order, wantOrder)
		}
	}

	// One run a piece, each under its own name: nothing ran twice and nothing
	// was left in active.
	for _, id := range wantOrder {
		if h := historyOf(t, filepath.Join(blocked, id+".md")); len(h) != 1 {
			t.Errorf("%s's history = %d entries, want one", id, len(h))
		}
		if names := taskNames(active, id); len(names) != 0 {
			t.Errorf("nothing of %s may be left in active: %v", id, names)
		}
	}
}

// TestEligibleTasksOrdersByPriorityThenArrival is the ordering rule straight
// off the scan: priority first, 1 highest; a tie, oldest mtime; that tied too,
// name. A missing, zero or negative priority settles to 5 where the file is
// read, and a frontmatter that will not parse is out of the ordering rather
// than sorted in at a default.
//
// The ordering is half of what the walk answers, so the subtests that are about
// what it passed over say what comes back with it: a file inside the save grace
// counted as a ticket arriving, an unparseable one named as one nothing can
// read. Those two are the difference between a queue that is drained and a
// queue that is waiting or broken, which is what a solo's ending turns on.
func TestEligibleTasksOrdersByPriorityThenArrival(t *testing.T) {
	poll := 10 * time.Millisecond

	// write drops one task file into root with the given priority line - "" for
	// none - and mtime, and the order it came back in is compared with want.
	write := func(t *testing.T, root string, name, priority string, mod time.Time) {
		t.Helper()
		path := filepath.Join(root, name)
		body := "---\nid: " + strings.TrimSuffix(name, ".md") + "\nagent: coder\n" + priority + "---\nbody\n"
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatalf("chtimes %s: %v", name, err)
		}
	}

	t.Run("priority beats arrival", func(t *testing.T) {
		root := t.TempDir()
		mod := time.Now().Add(-10 * time.Second)
		write(t, root, "oldest-p5.md", "priority: 5\n", mod.Add(-3*time.Second))
		write(t, root, "middle-p1.md", "priority: 1\n", mod.Add(-2*time.Second))
		write(t, root, "newest-p3.md", "priority: 3\n", mod.Add(-1*time.Second))

		got, _ := eligibleTasks(root, mdExt, poll)
		want := []string{"middle-p1.md", "newest-p3.md", "oldest-p5.md"}
		for i := range want {
			if got[i] != filepath.Join(root, want[i]) {
				t.Fatalf("eligibleTasks = %v, want %v", got, want)
			}
		}
	})

	t.Run("a tie is oldest mtime then name", func(t *testing.T) {
		root := t.TempDir()
		mod := time.Now().Add(-10 * time.Second)
		write(t, root, "b-tie.md", "priority: 5\n", mod.Add(-2*time.Second))
		write(t, root, "a-tie.md", "priority: 5\n", mod.Add(-2*time.Second)) // same mtime: name decides
		write(t, root, "c-tie.md", "priority: 5\n", mod.Add(-1*time.Second))

		got, _ := eligibleTasks(root, mdExt, poll)
		want := []string{"a-tie.md", "b-tie.md", "c-tie.md"}
		for i := range want {
			if got[i] != filepath.Join(root, want[i]) {
				t.Fatalf("eligibleTasks = %v, want %v", got, want)
			}
		}
	})

	t.Run("a missing zero or negative priority settles to 5", func(t *testing.T) {
		root := t.TempDir()
		mod := time.Now().Add(-10 * time.Second)
		write(t, root, "oldest-p1.md", "priority: 1\n", mod.Add(-3*time.Second))
		write(t, root, "no-prio.md", "", mod.Add(-2*time.Second))
		write(t, root, "zero-prio.md", "priority: 0\n", mod.Add(-1*time.Second))
		write(t, root, "negative-prio.md", "priority: -2\n", mod) // all three at 5: oldest mtime first

		got, _ := eligibleTasks(root, mdExt, poll)
		want := []string{"oldest-p1.md", "no-prio.md", "zero-prio.md", "negative-prio.md"}
		for i := range want {
			if got[i] != filepath.Join(root, want[i]) {
				t.Fatalf("eligibleTasks = %v, want %v", got, want)
			}
		}
	})

	t.Run("a frontmatter that will not parse is out of the ordering", func(t *testing.T) {
		root := t.TempDir()
		mod := time.Now().Add(-10 * time.Second)
		// Opens its frontmatter and never closes it: the one form task.Parse
		// reports as an error.
		if err := os.WriteFile(filepath.Join(root, "bad-one.md"),
			[]byte("---\nid: bad-one\nagent: coder\npriority: 1\nnever closed\n"), 0o644); err != nil {
			t.Fatalf("write bad-one: %v", err)
		}
		if err := os.Chtimes(filepath.Join(root, "bad-one.md"), mod.Add(-2*time.Second), mod.Add(-2*time.Second)); err != nil {
			t.Fatalf("chtimes bad-one: %v", err)
		}
		write(t, root, "fine-p5.md", "priority: 5\n", mod.Add(-1*time.Second))

		got, passed := eligibleTasks(root, mdExt, poll)
		if len(got) != 1 || got[0] != filepath.Join(root, "fine-p5.md") {
			t.Fatalf("eligibleTasks = %v, want just fine-p5.md", got)
		}
		if _, err := os.Stat(filepath.Join(root, "bad-one.md")); err != nil {
			t.Fatalf("the untrusted file should be left untouched: %v", err)
		}
		// Named, not left out in silence: a queue holding this file is not a queue holding
		// nothing, and whoever is deciding whether to wait for it has to be able to say which
		// of the two it is looking at.
		if len(passed.unreadable) != 1 || passed.unreadable[0] != filepath.Join(root, "bad-one.md") {
			t.Errorf("unreadable = %v, want bad-one.md named", passed.unreadable)
		}
		if passed.young != 0 {
			t.Errorf("young = %d, want none: both files here have waited out their intervals", passed.young)
		}
	})

	t.Run("a save still landing is counted as arriving", func(t *testing.T) {
		root := t.TempDir()
		mod := time.Now().Add(-10 * time.Second)
		write(t, root, "settled.md", "priority: 5\n", mod)
		write(t, root, "landing.md", "priority: 1\n", time.Now()) // inside the two intervals

		got, passed := eligibleTasks(root, mdExt, poll)
		if len(got) != 1 || got[0] != filepath.Join(root, "settled.md") {
			t.Fatalf("eligibleTasks = %v, want just settled.md", got)
		}
		if passed.young != 1 {
			t.Errorf("young = %d, want the one file still inside the save grace", passed.young)
		}
		if len(passed.unreadable) != 0 {
			t.Errorf("unreadable = %v, want none: a file the walk did not read is not a file it cannot read",
				passed.unreadable)
		}
	})
}

// depsCfg is a mailbox config pointed at fresh directories under one temp
// root, for the dependency checks straight off the filesystem without a poll:
// the harness mailbox with its task extensions, nothing else.
func depsCfg(t *testing.T) *OrcAiConfig {
	t.Helper()
	mb, _, _, _ := newMailbox(t)
	mb.Mailbox.TaskExt = []string{".md"}
	return mb
}

// depTicket writes a plain ticket for id into dir, with depends-on naming
// deps: parked work a depends-on reference can point at, whatever state the
// directory it sits in means.
func depTicket(t *testing.T, dir, id string, deps ...string) string {
	t.Helper()
	path := filepath.Join(dir, id+".md")
	body := "---\nid: " + id + "\nagent: coder\npriority: 5\n"
	if len(deps) > 0 {
		body += "depends-on:\n"
		for _, d := range deps {
			body += "  - " + strconv.Quote(d) + "\n"
		}
	}
	body += "---\n\n## " + id + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// queuedTaskDeps is queuedTask with a depends-on list and an old mtime, so the
// poll sees it on its first tick. References are written quoted, the form a
// pattern needs to stay a string rather than a YAML alias.
func queuedTaskDeps(t *testing.T, active, id, agent string, deps []string, mod time.Time) string {
	t.Helper()
	return queuedTaskDepsPrio(t, active, id, agent, 5, deps, mod)
}

// queuedTaskDepsPrio is queuedTaskDeps with the priority the walk orders by. A test that needs a
// dependent met before the dependency it waits on - which is the order a queue of tickets arrives
// in as often as not, since nothing sorts a queue by its graph - says so with a number here rather
// than with names that happen to sort right.
func queuedTaskDepsPrio(t *testing.T, active, id, agent string, prio int, deps []string, mod time.Time) string {
	t.Helper()
	path := filepath.Join(active, id+".md")
	body := "---\nid: " + id + "\nagent: " + agent + "\npriority: " + strconv.Itoa(prio) + "\n"
	if len(deps) > 0 {
		body += "depends-on:\n"
		for _, d := range deps {
			body += "  - " + strconv.Quote(d) + "\n"
		}
	}
	body += "---\n\n## " + id + "\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
	return path
}

// TestDependencyMatchesResolvesLikeEveryCommand is the resolver contract
// straight off the filesystem: every reference goes through the same list-
// shaped resolver, across the whole mailbox, and finished is one thing.
func TestDependencyMatchesResolvesLikeEveryCommand(t *testing.T) {
	cfg := depsCfg(t)
	depTicket(t, cfg.Mailbox.Blocked, "dep-alpha-11112222")  // parked: not finished
	depTicket(t, cfg.Mailbox.Active, "dep-beta-33334444")    // queued: not finished
	depTicket(t, cfg.Mailbox.Complete, "dep-gamma-55556666") // in complete/: finished

	done := dependencyMatches(cfg, []string{"dep-alpha-11112222", "dep-beta-33334444", "dep-gamma-55556666"})
	if len(done) != 3 {
		t.Fatalf("dependencyMatches = %v, want all three ids", done)
	}
	// A ticket back in blocked is not finished, because its work is not in
	// main yet; a ticket in active is not finished either. Only complete is.
	if done["dep-gamma-55556666"] != true || done["dep-alpha-11112222"] || done["dep-beta-33334444"] {
		t.Errorf("finished = %v, want only the ticket in complete/", done)
	}
	if got := unmetIDs(done); !slices.Equal(got, []string{"dep-alpha-11112222", "dep-beta-33334444"}) {
		t.Errorf("unmet = %v, want the blocked and the active one", got)
	}

	// A reference matching nothing names work that does not exist yet: it
	// holds nothing, and nothing is refused for it.
	if got := dependencyMatches(cfg, []string{"never-written-99998888"}); len(got) != 0 {
		t.Errorf("a no-match reference holds nothing: %v", got)
	}
}

// TestDependencyPatternWaitsForEveryMatch is the "everything this touches"
// reading: a pattern contributes all of its matches, and the wait is over
// only when every one of them is in complete/.
func TestDependencyPatternWaitsForEveryMatch(t *testing.T) {
	cfg := depsCfg(t)
	depTicket(t, cfg.Mailbox.Blocked, "p-one-11111111")
	depTicket(t, cfg.Mailbox.Blocked, "p-two-22222222")
	depTicket(t, cfg.Mailbox.Blocked, "other-33333333")

	done := dependencyMatches(cfg, []string{"p-*"})
	if got := unmetIDs(done); !slices.Equal(got, []string{"p-one-11111111", "p-two-22222222"}) {
		t.Fatalf("unmet = %v, want both matches of the pattern", got)
	}

	// One match landing is not the wait being over.
	if _, err := moveTask(filepath.Join(cfg.Mailbox.Blocked, "p-one-11111111.md"), cfg.Mailbox.Complete, cfg.Mailbox.TaskExt); err != nil {
		t.Fatalf("moveTask: %v", err)
	}
	if got := unmetIDs(dependencyMatches(cfg, []string{"p-*"})); !slices.Equal(got, []string{"p-two-22222222"}) {
		t.Errorf("unmet = %v, want the last match", got)
	}
}

// TestDependencySelfIsRefused: a task whose references resolve to itself is a
// loop of one, named as one.
func TestDependencySelfIsRefused(t *testing.T) {
	cfg := depsCfg(t)
	const self = "self-dep-42424242"
	depTicket(t, cfg.Mailbox.Active, self, self)

	loop := dependencyLoop(cfg, self)
	if !slices.Equal(loop, []string{self, self}) {
		t.Fatalf("dependencyLoop = %v, want the task closed on itself", loop)
	}
	if err := loopError(loop); err == nil || !strings.Contains(err.Error(), "depends on itself") {
		t.Errorf("loopError = %v, want the self-dependency named", err)
	}
}

// TestDependencyCycleIsNamedWhole: A waits on B, B waits on C, C waits on A,
// and the answer names the whole loop rather than one edge of it.
func TestDependencyCycleIsNamedWhole(t *testing.T) {
	cfg := depsCfg(t)
	const a, b, c = "loop-a-11111111", "loop-b-22222222", "loop-c-33333333"
	depTicket(t, cfg.Mailbox.Active, a, b)
	depTicket(t, cfg.Mailbox.Active, b, c)
	depTicket(t, cfg.Mailbox.Active, c, a)

	if got := dependencyLoop(cfg, a); !slices.Equal(got, []string{a, b, c, a}) {
		t.Fatalf("dependencyLoop = %v, want the whole loop from a", got)
	}
	if err := loopError([]string{a, b, c, a}); err == nil || !strings.Contains(err.Error(), "dependency cycle") {
		t.Errorf("loopError = %v, want the cycle named", err)
	}

	// The loop a dependency sits inside is held by it too, and is named: D
	// waits on A, and A's loop lets D run never.
	depTicket(t, cfg.Mailbox.Active, "loop-d-44444444", a)
	if got := dependencyLoop(cfg, "loop-d-44444444"); !slices.Equal(got, []string{a, b, c, a}) {
		t.Errorf("dependencyLoop for the waiter on the loop = %v, want the loop it sits in", got)
	}
}

// TestDependencyChainIsNotACycle: a legitimate chain has no depth limit - six
// deep is not a loop, and the walk reads it to the end.
func TestDependencyChainIsNotACycle(t *testing.T) {
	cfg := depsCfg(t)
	ids := []string{
		"chain-one-11111111", "chain-two-22222222", "chain-three-33333333",
		"chain-four-44444444", "chain-five-55555555", "chain-six-66666666",
	}
	for i := 0; i < len(ids)-1; i++ {
		depTicket(t, cfg.Mailbox.Active, ids[i], ids[i+1])
	}
	depTicket(t, cfg.Mailbox.Active, ids[len(ids)-1])

	if loop := dependencyLoop(cfg, ids[0]); loop != nil {
		t.Fatalf("a chain of six is not a cycle: %v", loop)
	}
	// The head waits on the next link only: the walk is transitive, the wait
	// is one step, and neither is a refusal.
	if got := unmetIDs(dependencyMatches(cfg, []string{ids[1]})); !slices.Equal(got, []string{ids[1]}) {
		t.Errorf("unmet = %v, want the next link", got)
	}
}

// TestDependsOnHeldUntilEveryDependencyIsComplete is the full path: a task
// with two dependencies is not claimed while either is out of complete/ -
// bare, holding no slot, blocking nothing, and written for nothing - and
// becomes claimable the moment the last one lands there, without anyone
// touching it, the usual order applying from there.
func TestDependsOnHeldUntilEveryDependencyIsComplete(t *testing.T) {
	delayedDocker(t, 400*time.Millisecond)
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 1},
	})
	complete := filepath.Join(t.TempDir(), "complete")
	if err := os.MkdirAll(complete, 0o755); err != nil {
		t.Fatalf("mkdir complete: %v", err)
	}
	cfg.Mailbox.Complete = complete

	const waiter, side = "waiter-55556666", "side-run-66667777"
	const depA, depB = "dep-alpha-11112222", "dep-beta-33334444"
	// The dependencies are parked in blocked: nowhere the poll touches, so
	// they stay unmet until a move lands them in complete/.
	depATicket := depTicket(t, blocked, depA)
	depBTicket := depTicket(t, blocked, depB)
	queuedTaskDeps(t, active, waiter, "coder", []string{depA, depB}, time.Now().Add(-10*time.Second))

	// Capture the log, so "once, not once per scan" is an assertion.
	oldLog := log.Writer()
	var logBuf safeBuffer // safeBuffer: the poll goroutine writes, the test reads
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(oldLog) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveMailbox(ctx, holderOf(cfg), active, newSubmissions(), nil, nil)

	assertBare := func(what string) {
		t.Helper()
		if names := taskNames(active, waiter); len(names) != 1 || names[0] != filepath.Join(active, waiter+".md") {
			t.Fatalf("%s: the waiter is not its bare name: %v", what, names)
		}
		if _, err := os.Stat(filepath.Join(blocked, waiter+".md")); !os.IsNotExist(err) {
			t.Fatalf("%s: the waiting task must not be refused: %v", what, err)
		}
	}

	// Both dependencies unmet: bare, and the log says which dependency it is
	// waiting on - once, across several ticks with the slot free.
	time.Sleep(250 * time.Millisecond) // ~25 ticks at the 10ms poll
	assertBare("while both dependencies are unmet")
	if n := waitingLines(&logBuf, waiter); n != 1 {
		t.Errorf("waiting lines = %d, want one while the set is unchanged:\n%s", n, logBuf.String())
	}

	// The waiter holds no slot and blocks nothing: the next task for the same
	// agent, at its one slot, starts while the waiter waits.
	queuedTask(t, active, side, "coder")
	eventually(t, 10*time.Second, "the side task to be claimed while the waiter waits", func() bool {
		return len(wipOf(active, side)) == 1
	})
	eventually(t, 10*time.Second, "the side task to come back to blocked", func() bool {
		_, err := os.Stat(filepath.Join(blocked, side+".md"))
		return err == nil
	})

	// The first dependency finishes: still held, on the other, and the line
	// says so once, because the set changed.
	if _, err := moveTask(depATicket, complete, cfg.Mailbox.TaskExt); err != nil {
		t.Fatalf("move depA: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	assertBare("while the last dependency is unmet")
	if n := waitingLines(&logBuf, waiter); n != 2 {
		t.Errorf("waiting lines = %d, want one per change of the set:\n%s", n, logBuf.String())
	}

	// The last one lands: the waiter is claimable without anyone touching it.
	if _, err := moveTask(depBTicket, complete, cfg.Mailbox.TaskExt); err != nil {
		t.Fatalf("move depB: %v", err)
	}
	eventually(t, 10*time.Second, "the waiter to be claimed", func() bool {
		return len(wipOf(active, waiter)) == 1
	})
	for _, id := range []string{side, waiter} {
		eventually(t, 10*time.Second, id+" to come back to blocked", func() bool {
			_, err := os.Stat(filepath.Join(blocked, id+".md"))
			return err == nil
		})
	}

	// Waiting wrote nothing: the one history entry each is its run's, and
	// nothing is left in active.
	for _, id := range []string{side, waiter} {
		if h := historyOf(t, filepath.Join(blocked, id+".md")); len(h) != 1 {
			t.Errorf("%s's history = %d entries, want one: a wait is not a run", id, len(h))
		}
		if names := taskNames(active, id); len(names) != 0 {
			t.Errorf("nothing of %s may be left in active: %v", id, names)
		}
	}
}

// waitingLines counts the log lines that name what a task is waiting on.
func waitingLines(buf *safeBuffer, id string) int {
	n := 0
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, id) && strings.Contains(line, "waiting on") {
			n++
		}
	}
	return n
}

// TestDependsOnMetIsClaimed: dependencies already in complete/ hold nothing -
// the ticket is claimed on its merits, the usual order applying.
func TestDependsOnMetIsClaimed(t *testing.T) {
	deadDocker(t)
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 1},
	})
	complete := filepath.Join(t.TempDir(), "complete")
	if err := os.MkdirAll(complete, 0o755); err != nil {
		t.Fatalf("mkdir complete: %v", err)
	}
	cfg.Mailbox.Complete = complete

	const waiter, dep = "met-dep-61616161", "met-on-71717171"
	depTicket(t, complete, dep)
	queuedTaskDeps(t, active, waiter, "coder", []string{dep}, time.Now().Add(-10*time.Second))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveMailbox(ctx, holderOf(cfg), active, newSubmissions(), nil, nil)

	eventually(t, 10*time.Second, "the waiter to be claimed", func() bool {
		return len(wipOf(active, waiter)) == 1
	})

	// Let the run land before the directories go away.
	cancel()
	eventually(t, 10*time.Second, "the waiter to come back to blocked", func() bool {
		_, err := os.Stat(filepath.Join(blocked, waiter+".md"))
		return err == nil
	})
}

// TestDependsOnNothingMatchedIsClaimed: a reference that resolves to nothing
// names work that does not exist yet, so it holds nothing - the ticket may
// carry a dependency on a task nobody has written without being stuck by its
// absence, and nothing is refused or logged for the reference.
func TestDependsOnNothingMatchedIsClaimed(t *testing.T) {
	deadDocker(t)
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 1},
	})
	complete := filepath.Join(t.TempDir(), "complete")
	if err := os.MkdirAll(complete, 0o755); err != nil {
		t.Fatalf("mkdir complete: %v", err)
	}
	cfg.Mailbox.Complete = complete

	const waiter = "future-dep-82828282"
	queuedTaskDeps(t, active, waiter, "coder", []string{"never-written-99998888"}, time.Now().Add(-10*time.Second))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveMailbox(ctx, holderOf(cfg), active, newSubmissions(), nil, nil)

	eventually(t, 10*time.Second, "the task to be claimed despite its unwritten dependency", func() bool {
		return len(wipOf(active, waiter)) == 1
	})

	// Let the run land before the directories go away.
	cancel()
	eventually(t, 10*time.Second, "the task to come back to blocked", func() bool {
		_, err := os.Stat(filepath.Join(blocked, waiter+".md"))
		return err == nil
	})
}

// TestDependsOnPatternHeldForEveryMatch, driven through the poll: a pattern
// says "everything this touches", so the ticket starts only when every match
// is in complete/, one landing at a time.
func TestDependsOnPatternHeldForEveryMatch(t *testing.T) {
	delayedDocker(t, 400*time.Millisecond)
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 1},
	})
	complete := filepath.Join(t.TempDir(), "complete")
	if err := os.MkdirAll(complete, 0o755); err != nil {
		t.Fatalf("mkdir complete: %v", err)
	}
	cfg.Mailbox.Complete = complete

	// The waiter's id does not start with "pat-": the pattern must match its
	// dependencies, not it, or it would be a self-dependency.
	const waiter = "wait-pat-93939393"
	const one, two = "pat-one-12121212", "pat-two-34343434"
	oneTicket := depTicket(t, blocked, one)
	twoTicket := depTicket(t, blocked, two)
	queuedTaskDeps(t, active, waiter, "coder", []string{"pat-*"}, time.Now().Add(-10*time.Second))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveMailbox(ctx, holderOf(cfg), active, newSubmissions(), nil, nil)

	// Both matches unmet: held.
	time.Sleep(250 * time.Millisecond)
	if names := taskNames(active, waiter); len(names) != 1 || names[0] != filepath.Join(active, waiter+".md") {
		t.Fatalf("the waiter is not bare while both matches are unmet: %v", names)
	}

	// The first match lands: still held on the second.
	if _, err := moveTask(oneTicket, complete, cfg.Mailbox.TaskExt); err != nil {
		t.Fatalf("move one: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	if names := taskNames(active, waiter); len(names) != 1 || names[0] != filepath.Join(active, waiter+".md") {
		t.Fatalf("the waiter is not bare while the last match is unmet: %v", names)
	}

	// The last match lands: claimable.
	if _, err := moveTask(twoTicket, complete, cfg.Mailbox.TaskExt); err != nil {
		t.Fatalf("move two: %v", err)
	}
	eventually(t, 10*time.Second, "the waiter to be claimed", func() bool {
		return len(wipOf(active, waiter)) == 1
	})

	// Let the run land before the directories go away.
	cancel()
	eventually(t, 10*time.Second, "the waiter to come back to blocked", func() bool {
		_, err := os.Stat(filepath.Join(blocked, waiter+".md"))
		return err == nil
	})
}

// TestDependsOnSelfIsRefusedInMailbox: a self-dependency is refused like an
// unnamed agent - the ticket goes back to blocked under the name it arrived
// with, nothing ran, and nothing of it is left in active.
func TestDependsOnSelfIsRefusedInMailbox(t *testing.T) {
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 1},
	})
	cfg.Mailbox.Complete = filepath.Join(t.TempDir(), "complete")

	const self = "self-dep-42424242"
	queuedTaskDeps(t, active, self, "coder", []string{self}, time.Now().Add(-10*time.Second))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveMailbox(ctx, holderOf(cfg), active, newSubmissions(), nil, nil)

	back := filepath.Join(blocked, self+".md")
	eventually(t, 5*time.Second, "the self-dependent task to be refused to blocked", func() bool {
		_, err := os.Stat(back)
		return err == nil
	})
	if names := taskNames(active, self); len(names) != 0 {
		t.Errorf("nothing of the self-dependent task may be left in active: %v", names)
	}
	if h := historyOf(t, back); len(h) != 0 {
		t.Errorf("nothing ran for the refused task, so its history = %d entries, want none", len(h))
	}
}

// TestDependsOnCycleIsRefusedInMailbox: a cycle is refused with the whole loop
// named, not left as tickets that look queued and never move: each of the
// three comes back to blocked, none is ever claimed.
func TestDependsOnCycleIsRefusedInMailbox(t *testing.T) {
	deadDocker(t)
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder": {Provider: "p", Model: "m", Max: 1},
	})
	cfg.Mailbox.Complete = filepath.Join(t.TempDir(), "complete")

	const a, b, c = "cyc-a-11111111", "cyc-b-22222222", "cyc-c-33333333"
	mod := time.Now().Add(-10 * time.Second)
	queuedTaskDeps(t, active, a, "coder", []string{b}, mod)
	queuedTaskDeps(t, active, b, "coder", []string{c}, mod)
	queuedTaskDeps(t, active, c, "coder", []string{a}, mod)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveMailbox(ctx, holderOf(cfg), active, newSubmissions(), nil, nil)

	for _, id := range []string{a, b, c} {
		eventually(t, 5*time.Second, id+" to be refused to blocked", func() bool {
			_, err := os.Stat(filepath.Join(blocked, id+".md"))
			return err == nil
		})
	}
	for _, id := range []string{a, b, c} {
		if names := taskNames(active, id); len(names) != 0 {
			t.Errorf("nothing of %s may be left in active: %v", id, names)
		}
		if h := historyOf(t, filepath.Join(blocked, id+".md")); len(h) != 0 {
			t.Errorf("nothing ran for %s, so its history = %d entries, want none", id, len(h))
		}
	}
}

// walkLook runs one walk over a queue and answers what it came back with: the result that ended it,
// and the look it took at the queue on the way.
//
// Straight off nextTick rather than off a running poll, because what a walk knows about a queue of
// dependencies is the walk's own business, and a poll would add a machine, a clock and a goroutine
// to a question about two bits. slotsFree is the gate's answer for the one coder slot: false is a
// run in flight that nobody in this test started, which is what a dependency waiting on a slot looks
// like from the queue.
func walkLook(t *testing.T, cfg *OrcAiConfig, slotsFree bool) (claimResult, scanLook) {
	t.Helper()

	captureLog(t) // the walk logs every wait it notes, and this test is about what it concluded
	gates := newAgentGateSet(cfg)
	if !slotsFree {
		release, ok := gates.claim("coder")
		if !ok || release == nil {
			t.Fatalf("the coder gate would not lend its slot, and a queue with a free slot is not the one this test wants")
		}
		t.Cleanup(release)
	}
	got, seen := nextTick(context.Background(), cfg, cfg.Mailbox.Active, gates, newSubmissions(),
		newWaitLog(), newCapacity(), newPlanFailures(), nil)
	return got, seen
}

// TestAWalkNamesTheEndOfAChainAndNotWhatHangsOffIt is the look a walk takes at a queue of
// dependencies that started nothing, in the three shapes that matter to the rotation.
//
// A ticket waiting on a dependency used to be called stuck or waiting off where that dependency's
// file sat, and a chain is the shape that reading gets wrong: a bare ticket in the queue is not the
// same thing as a ticket in the queue that can start, and everything hanging off the one that cannot
// is stuck exactly as deeply. Since the solo ends on this look and every other project on the machine
// waits behind it, "exactly as deeply" is the difference between a queue pronounced drained and a
// queue held open forever.
func TestAWalkNamesTheEndOfAChainAndNotWhatHangsOffIt(t *testing.T) {
	coder := map[string]AgentSpec{"coder": {Provider: "p", Model: "m", Max: 1}}
	old := time.Now().Add(-time.Hour)

	// A chain whose end a person parked in blocked/, met from the wrong end: the ticket at the
	// front of it has the higher priority, so the walk comes to it first, and what it names is the
	// ticket waiting on the parked file. Naming the other would send a person to look at a ticket
	// whose own frontmatter is fine.
	t.Run("a chain that ends in blocked", func(t *testing.T) {
		cfg, active, blocked := queuedCfg(t, coder)
		depTicket(t, blocked, "alpha-dep")
		queuedTaskDeps(t, active, "alpha-mid", "coder", []string{"alpha-dep"}, old)
		queuedTaskDepsPrio(t, active, "alpha-waiting", "coder", 1, []string{"alpha-mid"}, old)

		got, seen := walkLook(t, cfg, true)
		if got != claimLookOn {
			t.Errorf("the walk = %v, want a look that reached the end of the queue", got)
		}
		if seen.waiting {
			t.Error("a chain whose end is parked in blocked/ is not work this project will yet start")
		}
		if !strings.Contains(seen.stuck, "alpha-mid.md") {
			t.Errorf("the walk named %q, want the end of the chain: the ticket waiting on the parked file", seen.stuck)
		}
		if strings.Contains(seen.stuck, "alpha-waiting") {
			t.Errorf("the walk named a ticket three links up the chain: %q", seen.stuck)
		}
		if !strings.Contains(seen.stuck, "alpha-dep") {
			t.Errorf("the walk did not say which dependency the ticket it named is waiting on: %q", seen.stuck)
		}
	})

	// The same chain whose end is a file nothing can read. That file is in the queue, which is the
	// other place a dependency looked fine from; it is reported as itself, in the words that say
	// what is wrong with it, before the walk that finds its dependent is ever reached.
	t.Run("a chain that ends in frontmatter nothing can read", func(t *testing.T) {
		cfg, active, _ := queuedCfg(t, coder)
		broken := filepath.Join(active, "dep-broken.md")
		if err := os.WriteFile(broken, []byte("---\nid: [broken\n"), 0o644); err != nil {
			t.Fatalf("write %s: %v", broken, err)
		}
		if err := os.Chtimes(broken, old, old); err != nil {
			t.Fatalf("chtimes %s: %v", broken, err)
		}
		queuedTaskDeps(t, active, "alpha-broken", "coder", []string{"dep-broken"}, old)

		got, seen := walkLook(t, cfg, true)
		if got != claimLookOn {
			t.Errorf("the walk = %v, want a look that reached the end of the queue", got)
		}
		if seen.waiting {
			t.Error("a chain whose end nothing can read is not work this project will yet start")
		}
		if !strings.Contains(seen.stuck, "dep-broken.md") || !strings.Contains(seen.stuck, "frontmatter nothing can read") {
			t.Errorf("the walk named %q, want the unreadable file at the end of the chain and what is wrong with it", seen.stuck)
		}
		if strings.Contains(seen.stuck, "alpha-broken") {
			t.Errorf("the walk named the dependent of an unreadable ticket as though it were the fault: %q", seen.stuck)
		}
	})

	// A dependency this very walk sent to blocked/, because the agent its header names is not in the
	// config. Nothing watches blocked/, so the ticket waiting on it is stuck from this tick rather
	// than from the one after somebody notices - and it is stuck whichever end of the two the walk
	// came at first, since the answer is settled over everything the walk saw rather than read off
	// where each file sat when its own ticket was reached.
	t.Run("a chain that ends in a ticket the walk itself refused", func(t *testing.T) {
		cfg, active, blocked := queuedCfg(t, coder)
		queuedTaskDepsPrio(t, active, "alpha-waiting", "coder", 1, []string{"alpha-noagent"}, old)
		queuedTaskPrio(t, active, "alpha-noagent", "ghost", 5, old)

		got, seen := walkLook(t, cfg, true)
		if got != claimLookOn {
			t.Errorf("the walk = %v, want a look that reached the end of the queue", got)
		}
		if _, err := os.Stat(filepath.Join(blocked, "alpha-noagent.md")); err != nil {
			t.Errorf("the ticket naming an agent nobody configured = %v, want it back under blocked", err)
		}
		if seen.waiting {
			t.Error("a ticket waiting on one the walk gave up on is not work this project will yet start")
		}
		if !strings.Contains(seen.stuck, "alpha-noagent") {
			t.Errorf("the walk named %q, and never said which dependency it is stuck on", seen.stuck)
		}
	})

	// And the shape that is not stuck at all: a chain whose end is a bare ticket that will start the
	// moment its agent's slot comes free. Everything behind it is waiting, and a rotation that read
	// this as drained would end a solo, and a claim on it, over a queue with work going in it.
	t.Run("a chain whose end only waits on a slot", func(t *testing.T) {
		cfg, active, _ := queuedCfg(t, coder)
		queuedTaskDepsPrio(t, active, "alpha-mid", "coder", 1, nil, old)
		queuedTaskDeps(t, active, "alpha-waiting", "coder", []string{"alpha-mid"}, old)

		got, seen := walkLook(t, cfg, false)
		if got != claimLookOn {
			t.Errorf("the walk = %v, want a look that reached the end of the queue", got)
		}
		if !seen.waiting {
			t.Error("a queue whose ticket will run as soon as a slot frees is a queue still working")
		}
		if seen.stuck != "" {
			t.Errorf("the walk called %q stuck, and every dependency of it will yet be finished", seen.stuck)
		}
	})
}
