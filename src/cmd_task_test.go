package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/CalebFrench/task"
)

func TestNewTaskID(t *testing.T) {
	pattern := regexp.MustCompile(`^login-crash-[0-9a-f]{8}$`)

	first, err := newTaskID("login crash")
	if err != nil {
		t.Fatalf("newTaskID: %v", err)
	}
	if !pattern.MatchString(first) {
		t.Errorf("newTaskID(%q) = %q, want %s", "login crash", first, pattern)
	}

	second, err := newTaskID("login crash")
	if err != nil {
		t.Fatalf("newTaskID: %v", err)
	}
	if first == second {
		t.Errorf("ids must not repeat: both %q", first)
	}

	if _, err := newTaskID("bad/name"); err == nil {
		t.Error("newTaskID should reject a name with a path separator")
	}
}

func TestWriteTaskDraft(t *testing.T) {
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("") // no config file: the defaults, made absolute
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	const id = "fix-backup-5fb761e4"
	path, err := writeTaskDraft(cfg, id, "fix backup", "human", 5)
	if err != nil {
		t.Fatalf("writeTaskDraft: %v", err)
	}

	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if want := filepath.Join(wd, "tickets", "blocked", id+".md.draft"); path != want {
		t.Errorf("path = %q, want %q", path, want)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	s := string(data)
	for _, want := range []string{"id: " + id, "agent: human", "priority: 5", "# fix backup"} {
		if !strings.Contains(s, want) {
			t.Errorf("file should contain %q:\n%s", want, s)
		}
	}

	if _, err := writeTaskDraft(cfg, id, "fix backup", "human", 5); err == nil {
		t.Error("a second write with the same id must not overwrite")
	}
}

func TestRunLogPath(t *testing.T) {
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	run, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}
	next, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}

	// Unset logDir means no log file at all.
	if got, err := runLogPath(cfg, "t-1", "planner", run); err != nil || got != "" {
		t.Errorf("with agent.logDir unset: got %q, %v; want no file", got, err)
	}

	cfg.Agent.LogDir = filepath.Join(t.TempDir(), "logs")
	first, err := runLogPath(cfg, "t-1", "planner", run)
	if err != nil {
		t.Fatalf("runLogPath: %v", err)
	}
	if want := filepath.Join(cfg.Agent.LogDir, "t-1", "planner-"+run+".log"); first != want {
		t.Errorf("log path = %q, want %q", first, want)
	}

	// The next attempt of the same task has its own run id, so its log cannot land
	// on this one and nothing has to be counted on disk to find a free name.
	if _, err := os.Create(first); err != nil {
		t.Fatal(err)
	}
	second, err := runLogPath(cfg, "t-1", "planner", next)
	if err != nil {
		t.Fatalf("runLogPath: %v", err)
	}
	if want := filepath.Join(cfg.Agent.LogDir, "t-1", "planner-"+next+".log"); second != want {
		t.Errorf("retry log path = %q, want %q", second, want)
	}

	// The run id goes into a filename, so anything that isn't one is refused. A
	// caller that meant well still gets an error instead of a path outside the log
	// directory.
	for _, bad := range []string{"", "../escape", "a b", run[:11], "AAAA1111bbbb"} {
		if _, err := runLogPath(cfg, "t-1", "planner", bad); err == nil {
			t.Errorf("runLogPath with run %q should fail", bad)
		}
	}
}

// A sent task lands in the active directory under its plain name, with nothing
// left behind in blocked and no .frozen residue.
func TestMoveTask(t *testing.T) {
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	const id = "fix-backup-5fb761e4"
	draft, err := writeTaskDraft(cfg, id, "fix backup", "human", 5)
	if err != nil {
		t.Fatalf("writeTaskDraft: %v", err)
	}
	from := strings.TrimSuffix(draft, task.DraftSuffix)
	if err := os.Rename(draft, from); err != nil {
		t.Fatal(err)
	}

	to, err := moveTask(from, cfg.Mailbox.Active)
	if err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if want := filepath.Join(cfg.Mailbox.Active, id+".md"); to != want {
		t.Errorf("to = %q, want %q", to, want)
	}
	if _, err := os.Stat(to); err != nil {
		t.Errorf("delivered file missing: %v", err)
	}
	if _, err := os.Stat(from); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("original should be gone, stat: %v", err)
	}
	leftovers, err := filepath.Glob(filepath.Join(cfg.Mailbox.Active, "*"+task.FrozenSuffix))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Errorf("no .frozen should survive: %v", leftovers)
	}

	if _, err := moveTask(from, cfg.Mailbox.Active); err == nil {
		t.Error("delivering a task that is not there should fail")
	}
}

// A sent task keeps its body and every other header field; only the agent moves.
func TestSetTaskAgent(t *testing.T) {
	t.Chdir(t.TempDir())

	const id = "fix-backup-5fb761e4"
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	draft, err := writeTaskDraft(cfg, id, "fix backup", "human", 5)
	if err != nil {
		t.Fatalf("writeTaskDraft: %v", err)
	}

	// send refuses drafts, so promote it the way a person would.
	path := strings.TrimSuffix(draft, task.DraftSuffix)
	if err := os.Rename(draft, path); err != nil {
		t.Fatal(err)
	}

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	oldHeader, oldBody, err := task.Parse(before)
	if err != nil {
		t.Fatal(err)
	}

	if err := setTaskAgent(path, "planner"); err != nil {
		t.Fatalf("setTaskAgent: %v", err)
	}

	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	newHeader, newBody, err := task.Parse(after)
	if err != nil {
		t.Fatalf("rewritten file does not parse: %v\n%s", err, after)
	}

	if newHeader.Agent != "planner" {
		t.Errorf("agent = %q, want planner", newHeader.Agent)
	}
	if newHeader.ID != oldHeader.ID || newHeader.Priority != oldHeader.Priority {
		t.Errorf("other header fields changed: %+v -> %+v", oldHeader, newHeader)
	}
	if string(newBody) != string(oldBody) {
		t.Errorf("body changed:\n%q\n->\n%q", oldBody, newBody)
	}
}
