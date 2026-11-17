package main

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/CalebFrench/task"
)

func TestNewTaskID(t *testing.T) {
	pattern := regexp.MustCompile(`^login-crash-[0-9a-f]{8}$`)

	first, err := newTaskID("login-crash")
	if err != nil {
		t.Fatalf("newTaskID: %v", err)
	}
	if !pattern.MatchString(first) {
		t.Errorf("newTaskID(%q) = %q, want %s", "login-crash", first, pattern)
	}

	second, err := newTaskID("login-crash")
	if err != nil {
		t.Fatalf("newTaskID: %v", err)
	}
	if first == second {
		t.Errorf("ids must not repeat: both %q", first)
	}

	// A name that is not [a-zA-Z0-9_-] is refused, not rewritten: the person is
	// told to type a proper name, and no file is minted at all. A name with no
	// alphanumerics at all is refused too, since with it <id> would be a file
	// that starts with a dash and no id anyone can type back.
	for _, bad := range []string{"login crash", `one agent's run`, "a:b", "fix,me", "..", "bad/name", "-"} {
		if _, err := newTaskID(bad); err == nil {
			t.Errorf("newTaskID(%q) should be refused", bad)
		}
	}

	if _, err := newTaskID(""); err == nil {
		t.Error("newTaskID should refuse an empty name; it would mint -<hex>.md")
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

	// Answering where a log lives must not create anything: watch reports paths it
	// never opens, and only a run that actually writes makes its directory.
	if _, err := os.Stat(filepath.Dir(first)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("runLogPath created its directory: %v", err)
	}

	// The next attempt of the same task has its own run id, so its log cannot land
	// on this one and nothing has to be counted on disk to find a free name.
	if err := os.MkdirAll(filepath.Dir(first), 0o755); err != nil {
		t.Fatal(err)
	}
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

// TestRunLogPathRefusesATaskIDThatIsNotAPathComponent is the log directory's own
// half of the guard. The task id is the one part of a log path that a stranger
// chose - it comes from the name of a file dropped into the mailbox - so an id that
// is not one directory name is refused before the Join rather than after, and
// nothing is written outside agent.logDir.
func TestRunLogPathRefusesATaskIDThatIsNotAPathComponent(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	above := t.TempDir()
	cfg.Agent.LogDir = filepath.Join(above, "logs")
	run, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}
	before := dirNames(t, above)

	for _, tc := range notABranchOrPath {
		got, err := runLogPath(cfg, tc.id, "coder", run)
		if err == nil {
			t.Errorf("runLogPath with task id %q = %q, nil; want it refused (%s)", tc.id, got, tc.why)
			continue
		}
		if got != "" {
			t.Errorf("runLogPath with task id %q = %q, want no path beside the error", tc.id, got)
		}
		if want := tc.id + " " + wantPhrase; !strings.Contains(err.Error(), want) {
			t.Errorf("runLogPath with task id %q error = %v, want it to say %q", tc.id, err, want)
		}
	}

	// Nothing was written, and nothing was made to write into: the log directory
	// is not there and its parent holds only what it held before.
	if isDir(cfg.Agent.LogDir) {
		t.Errorf("a refused id made the log directory %s", cfg.Agent.LogDir)
	}
	if after := dirNames(t, above); !slices.Equal(before, after) {
		t.Errorf("%s changed: before %v, after %v", above, before, after)
	}

	// The id that was always fine gets the log path it always had, and the unset
	// log directory still means no file rather than a refusal.
	want := filepath.Join(cfg.Agent.LogDir, "fix-thing-1a4b3c4d", "coder-"+run+task.LogSuffix)
	if got, err := runLogPath(cfg, "fix-thing-1a4b3c4d", "coder", run); err != nil || got != want {
		t.Errorf("runLogPath for a valid id = %q, %v; want %q", got, err, want)
	}
	cfg.Agent.LogDir = ""
	if got, err := runLogPath(cfg, "..", "coder", run); err != nil || got != "" {
		t.Errorf("runLogPath with agent.logDir unset = %q, %v; want no file and no error", got, err)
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

	to, err := moveTask(from, cfg.Mailbox.Active, cfg.Mailbox.TaskExt)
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

	if _, err := moveTask(from, cfg.Mailbox.Active, cfg.Mailbox.TaskExt); err == nil {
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

	if err := setTaskAgent(path, "planner", cfg.Mailbox.TaskExt); err != nil {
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

	// The id is minted once and then says the same thing in the frontmatter and the
	// name, so a file that arrives without one gets it from the name, and a file whose
	// two ids disagree is not something send can guess its way past.
	t.Run("an id missing from the frontmatter comes from the name", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "carry-on-7777aaaa.md")
		before := "---\nagent: human\n---\nPut the bag under the seat.\n"
		if err := os.WriteFile(path, []byte(before), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := setTaskAgent(path, "planner", cfg.Mailbox.TaskExt); err != nil {
			t.Fatalf("setTaskAgent: %v", err)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		header, body, err := task.Parse(data)
		if err != nil {
			t.Fatalf("rewritten file does not parse: %v\n%s", err, data)
		}
		if header.ID != "carry-on-7777aaaa" {
			t.Errorf("id = %q, want the name of the file", header.ID)
		}
		if header.Agent != "planner" || string(body) != "Put the bag under the seat.\n" {
			t.Errorf("header or body wrong: %+v %q", header, body)
		}
	})

	t.Run("an id that is not the name is refused", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "carry-on-7777bbbb.md")
		before := "---\nid: carry-on-7777cccc\nagent: human\n---\nPut the bag under the seat.\n"
		if err := os.WriteFile(path, []byte(before), 0o644); err != nil {
			t.Fatal(err)
		}

		err := setTaskAgent(path, "planner", cfg.Mailbox.TaskExt)
		if err == nil || !strings.Contains(err.Error(), "carry-on-7777cccc") ||
			!strings.Contains(err.Error(), "carry-on-7777bbbb") {
			t.Fatalf("err = %v, want both ids named", err)
		}

		// Nothing written: the person fixing it needs to see what they left behind.
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != before {
			t.Errorf("the refused file changed:\n%s", data)
		}
	})
}

// approveTask promotes a draft exactly as a rename and task send one after the
// other would have done, and a step that refuses leaves the ticket findable as
// it was.
func TestApproveTask(t *testing.T) {
	const id = "fix-backup-5fb761e4"

	// Each subtest gets its own tree and a config loaded in it, so the mailbox
	// directories are absolute paths into the subtest's own temporary directory.
	setUp := func(t *testing.T) *OrcAiConfig {
		t.Helper()
		t.Chdir(t.TempDir())
		cfg, err := loadConfig("")
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		cfg.Agents = map[string]AgentSpec{
			"planner": {},
			"review":  {},
		}
		return cfg
	}

	newDraft := func(t *testing.T, cfg *OrcAiConfig) string {
		t.Helper()
		path, err := writeTaskDraft(cfg, id, "fix backup", "human", 5)
		if err != nil {
			t.Fatalf("writeTaskDraft: %v", err)
		}
		return path
	}

	t.Run("a draft lands in the active directory as a plain ticket", func(t *testing.T) {
		cfg := setUp(t)
		draft := newDraft(t, cfg)

		to, err := approveTask(cfg, id, "planner")
		if err != nil {
			t.Fatalf("approveTask: %v", err)
		}
		if want := filepath.Join(cfg.Mailbox.Active, id+".md"); to != want {
			t.Errorf("to = %q, want %q", to, want)
		}
		if _, err := os.Stat(to); err != nil {
			t.Errorf("published file missing: %v", err)
		}
		if _, err := os.Stat(draft); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("draft should be gone, stat: %v", err)
		}
		leftovers, err := filepath.Glob(filepath.Join(cfg.Mailbox.Active, "*"+task.FrozenSuffix))
		if err != nil {
			t.Fatal(err)
		}
		if len(leftovers) != 0 {
			t.Errorf("no .frozen should survive: %v", leftovers)
		}

		// The header carries the agent that was named, and nothing else moved.
		data, err := os.ReadFile(to)
		if err != nil {
			t.Fatal(err)
		}
		header, _, err := task.Parse(data)
		if err != nil {
			t.Fatalf("published file does not parse: %v\n%s", err, data)
		}
		if header.Agent != "planner" || header.ID != id || header.Priority != 5 {
			t.Errorf("header = %+v, want agent planner, id %s, priority 5", header, id)
		}
	})

	t.Run("the reference resolves by pattern, as every other task command does", func(t *testing.T) {
		cfg := setUp(t)
		newDraft(t, cfg)

		// The name alone no longer matches anything: * is what finds a task by
		// name now, and the pattern says exactly the same in every command.
		if _, err := approveTask(cfg, "fix-backup", "planner"); err == nil {
			t.Fatal("the name without its hex suffix must match nothing")
		}
		if _, err := approveTask(cfg, "fix-backup*", "planner"); err != nil {
			t.Fatalf("approveTask by pattern: %v", err)
		}
		if _, err := os.Stat(filepath.Join(cfg.Mailbox.Active, id+".md")); err != nil {
			t.Errorf("published file missing: %v", err)
		}
	})

	t.Run("a ticket that is not a draft is refused", func(t *testing.T) {
		cfg := setUp(t)
		draft := newDraft(t, cfg)
		plain := strings.TrimSuffix(draft, task.DraftSuffix)
		if err := os.Rename(draft, plain); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(plain)
		if err != nil {
			t.Fatal(err)
		}

		_, err = approveTask(cfg, id, "planner")
		if err == nil {
			t.Fatal("approving a plain ticket should fail")
		}
		if !strings.Contains(err.Error(), "not a draft") || !strings.Contains(err.Error(), "task send") {
			t.Errorf("err = %q, want it to say the ticket is not a draft and point at task send", err)
		}
		after, err := os.ReadFile(plain)
		if err != nil {
			t.Fatalf("plain ticket missing after refusal: %v", err)
		}
		if string(before) != string(after) {
			t.Error("the refused ticket was rewritten")
		}
		if _, err := os.Stat(filepath.Join(cfg.Mailbox.Active, id+".md")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("nothing may land in the active directory: %v", err)
		}
	})

	t.Run("an unknown agent is refused before anything is renamed", func(t *testing.T) {
		cfg := setUp(t)
		draft := newDraft(t, cfg)
		before, err := os.ReadFile(draft)
		if err != nil {
			t.Fatal(err)
		}

		_, err = approveTask(cfg, id, "coder")
		if err == nil {
			t.Fatal("an unconfigured agent should be refused")
		}
		if !strings.Contains(err.Error(), "coder") {
			t.Errorf("err = %q, want the agent named", err)
		}
		if !strings.Contains(err.Error(), "planner") || !strings.Contains(err.Error(), "review") {
			t.Errorf("err = %q, want the configured agents listed", err)
		}
		after, err := os.ReadFile(draft)
		if err != nil {
			t.Fatalf("draft missing after refusal: %v", err)
		}
		if string(before) != string(after) {
			t.Error("the draft was rewritten although the agent is unknown")
		}
		if _, err := os.Stat(filepath.Join(cfg.Mailbox.Active, id+".md")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("nothing may land in the active directory: %v", err)
		}
	})

	t.Run("a ticket whose id and name disagree is refused, still a draft", func(t *testing.T) {
		cfg := setUp(t)
		draft := filepath.Join(cfg.Mailbox.Blocked, "carry-on-7777bbbb.md.draft")
		data := "---\nid: carry-on-7777cccc\nagent: human\n---\nPut the bag under the seat.\n"
		if err := os.MkdirAll(cfg.Mailbox.Blocked, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(draft, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}

		_, err := approveTask(cfg, "*carry-on*", "planner")
		if err == nil {
			t.Fatal("a ticket whose id and name disagree should be refused")
		}
		if !strings.Contains(err.Error(), "carry-on-7777cccc") || !strings.Contains(err.Error(), "carry-on-7777bbbb") {
			t.Errorf("err = %q, want both ids named", err)
		}
		if _, err := os.Stat(draft); err != nil {
			t.Errorf("the draft should still be there: %v", err)
		}
		if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, "carry-on-7777bbbb.md")); !errors.Is(err, fs.ErrNotExist) {
			t.Error("the draft must not be renamed into an inconsistency")
		}
	})

	t.Run("a refused publish renames the ticket back to the draft", func(t *testing.T) {
		cfg := setUp(t)
		draft := newDraft(t, cfg)
		// A plain ticket already in the active directory under the same name is
		// what unfreeze refuses: the published name would collide with it.
		if err := os.MkdirAll(cfg.Mailbox.Active, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cfg.Mailbox.Active, id+".md"), []byte("already here\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		_, err := approveTask(cfg, id, "planner")
		if err == nil {
			t.Fatal("a publish that collides should fail")
		}

		// The ticket is findable as it was: still the draft, in the blocked directory.
		if _, err := os.Stat(draft); err != nil {
			t.Errorf("the draft should be back where it was: %v", err)
		}
		leftovers, err := filepath.Glob(filepath.Join(cfg.Mailbox.Active, "*"+task.FrozenSuffix))
		if err != nil {
			t.Fatal(err)
		}
		if len(leftovers) != 0 {
			t.Errorf("no .frozen should survive: %v", leftovers)
		}
		if data, err := os.ReadFile(filepath.Join(cfg.Mailbox.Active, id+".md")); err != nil || string(data) != "already here\n" {
			t.Errorf("the ticket that was already active was touched: %v %q", err, data)
		}
	})
}

// undraftTask is approve's other half: the one rename off .draft and nothing else.
// The ticket it hands back is approved and still blocked - the same bytes under a
// plainer name - so nothing about it can start a run, and the person who approves
// it in the evening is still the one who sends it in the morning.
func TestUndraftTask(t *testing.T) {
	const id = "fix-backup-5fb761e4"

	// Each subtest gets its own tree and a config loaded in it, so the mailbox
	// directories are absolute paths into the subtest's own temporary directory.
	// No agents are configured on purpose: an approve that sends nothing has no
	// agent to check.
	setUp := func(t *testing.T) *OrcAiConfig {
		t.Helper()
		t.Chdir(t.TempDir())
		cfg, err := loadConfig("")
		if err != nil {
			t.Fatalf("loadConfig: %v", err)
		}
		return cfg
	}

	newDraft := func(t *testing.T, cfg *OrcAiConfig) string {
		t.Helper()
		path, err := writeTaskDraft(cfg, id, "fix backup", "human", 5)
		if err != nil {
			t.Fatalf("writeTaskDraft: %v", err)
		}
		return path
	}

	t.Run("the draft becomes a plain ticket where it stood", func(t *testing.T) {
		cfg := setUp(t)
		draft := newDraft(t, cfg)
		before, err := os.ReadFile(draft)
		if err != nil {
			t.Fatal(err)
		}

		to, err := undraftTask(cfg, id)
		if err != nil {
			t.Fatalf("undraftTask: %v", err)
		}
		want := filepath.Join(cfg.Mailbox.Blocked, id+".md")
		if to != want {
			t.Errorf("to = %q, want %q", to, want)
		}

		after, err := os.ReadFile(want)
		if err != nil {
			t.Fatalf("the approved ticket is not there: %v", err)
		}
		// Byte-identical: the sending form rewrites the agent, this one writes
		// nothing, so what a person read is what is still there.
		if string(after) != string(before) {
			t.Errorf("the ticket was rewritten, not renamed:\n%s\n->\n%s", before, after)
		}
		if _, err := os.Stat(draft); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the draft name should be gone, stat: %v", err)
		}

		// Nothing a watcher reads: the active directory is where a ticket goes to
		// run, and this one stayed put.
		if _, err := os.Stat(filepath.Join(cfg.Mailbox.Active, id+".md")); !errors.Is(err, fs.ErrNotExist) {
			t.Error("approving with no agent must not put the ticket where it would run")
		}
		leftovers, err := filepath.Glob(filepath.Join(cfg.Mailbox.Blocked, "*"+task.FrozenSuffix))
		if err != nil {
			t.Fatal(err)
		}
		if len(leftovers) != 0 {
			t.Errorf("no .frozen should survive: %v", leftovers)
		}
	})

	t.Run("the reference resolves by pattern, as every other task command does", func(t *testing.T) {
		cfg := setUp(t)
		newDraft(t, cfg)

		to, err := undraftTask(cfg, "fix-backup*")
		if err != nil {
			t.Fatalf("undraftTask by pattern: %v", err)
		}
		if want := filepath.Join(cfg.Mailbox.Blocked, id+".md"); to != want {
			t.Errorf("to = %q, want %q", to, want)
		}
	})

	t.Run("a reference that matches nothing is refused", func(t *testing.T) {
		cfg := setUp(t)
		newDraft(t, cfg)

		_, err := undraftTask(cfg, "no-such-task-00000000")
		if err == nil || !strings.Contains(err.Error(), "no task matches") {
			t.Fatalf("err = %v, want the resolver's refusal", err)
		}
		if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+".md")); !errors.Is(err, fs.ErrNotExist) {
			t.Error("a reference that matched nothing must not rename anything")
		}
	})

	t.Run("a ticket that is already plain is refused", func(t *testing.T) {
		cfg := setUp(t)
		draft := newDraft(t, cfg)
		plain := strings.TrimSuffix(draft, task.DraftSuffix)
		if err := os.Rename(draft, plain); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(plain)
		if err != nil {
			t.Fatal(err)
		}

		_, err = undraftTask(cfg, id)
		if err == nil {
			t.Fatal("undrafting a ticket that is approved already should fail")
		}
		// Approving something already approved is a mistake worth hearing about
		// rather than a silent mv, so the refusal says what it found and where.
		if !strings.Contains(err.Error(), "not a draft") || !strings.Contains(err.Error(), id) {
			t.Errorf("err = %q, want it to name %q and say the ticket is not a draft", err, id)
		}
		if !strings.Contains(err.Error(), cfg.Mailbox.Blocked) {
			t.Errorf("err = %q, want it to say which directory the ticket is sitting in", err)
		}
		after, err := os.ReadFile(plain)
		if err != nil {
			t.Fatalf("plain ticket missing after refusal: %v", err)
		}
		if string(before) != string(after) {
			t.Error("the refused ticket was rewritten")
		}
	})

	t.Run("a running or half-edited ticket is refused", func(t *testing.T) {
		for _, suffix := range []string{task.WIPSuffix, task.FrozenSuffix} {
			cfg := setUp(t)
			draft := newDraft(t, cfg)
			state := strings.TrimSuffix(draft, task.DraftSuffix) + suffix
			if err := os.Rename(draft, state); err != nil {
				t.Fatal(err)
			}

			_, err := undraftTask(cfg, id)
			if err == nil {
				t.Fatalf("undrafting a ticket wearing %s should fail", suffix)
			}
			if !strings.Contains(err.Error(), id) {
				t.Errorf("err = %q, want the task named", err)
			}
			if _, err := os.Stat(state); err != nil {
				t.Errorf("%s should be untouched: %v", suffix, err)
			}
		}
	})

	// A frozen name for the same id can sit beside the draft: a command killed
	// between its two renames leaves one, and so does a person who put that name
	// there themselves. The undraft refuses rather than trampling the edit.
	t.Run("a frozen name in the way is refused with the draft intact", func(t *testing.T) {
		cfg := setUp(t)
		draft := newDraft(t, cfg)
		frozen := strings.TrimSuffix(draft, task.DraftSuffix) + task.FrozenSuffix
		if err := os.WriteFile(frozen, []byte("someone is editing this\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(draft)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := undraftTask(cfg, id); err == nil {
			t.Fatal("the rename should refuse a ticket that is already being edited")
		}
		if _, err := os.Stat(draft); err != nil {
			t.Errorf("the draft should still be there: %v", err)
		}
		if after, err := os.ReadFile(draft); err != nil || string(after) != string(before) {
			t.Errorf("the draft changed: %v %q", err, after)
		}
		if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+".md")); !errors.Is(err, fs.ErrNotExist) {
			t.Error("nothing may be published over the edit")
		}
	})
}
