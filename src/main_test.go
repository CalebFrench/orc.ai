package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CalebFrench/task"
)

// These tests run a whole command line through run, the dispatch main turns into
// an exit status, rather than calling runApprove directly. That is the point: the
// bug they exist for was a missing `return` under `case "approve"`, so the
// approve undrafted the ticket, printed the path it moved to, and then fell
// through to the flag parsing below with "approve" still in argv - which refused
// the leftover word and exited 2. A command that worked reported that the
// command line was wrong, and anything retrying on a nonzero status sent the
// same ticket twice.
//
// Anything that stops short of the dispatch cannot see it: approveTask is happy
// either way, and runApprove's own return never reaches the switch.

// approveConfig is the config the command tests write: two agents, each with the
// provider and model validateAgents insists on, and nothing else, so the mailbox
// directories are the defaults under the test's own working directory.
// approveConfig is the machine's half of the fixture below: the two agents `approve` may
// name, which a machine may default and a project may override. It holds no image, because
// the machine's file is refused for writing one.
const approveConfig = `agents:
  coder:
    provider: fake
    model: fake-model
  review:
    provider: fake
    model: fake-model
`

// approveMailbox is one test mailbox: its own working directory, a config file to
// name with -config, and the config as loadConfig hands it to the command, with
// the mailbox directories absolute and inside that directory.
type approveMailbox struct {
	cfg     *OrcAiConfig
	cfgPath string
}

func newApproveMailbox(t *testing.T) approveMailbox {
	t.Helper()
	t.Chdir(t.TempDir())

	// Two files, because the command reads two layers: `-config` names the machine's, and the
	// project is the working directory's own config.yaml. One file cannot be both - the
	// machine's half is refused for writing docker.image, which is the project's to name - so
	// the fixture writes the pair the way a server would find them.
	const machineFile = "machine.yaml"
	if err := os.WriteFile(machineFile, []byte(approveConfig), 0o644); err != nil {
		t.Fatalf("write the machine's config: %v", err)
	}
	if err := os.WriteFile(projectConfigName,
		[]byte("docker:\n  image: "+defaultProjectImage+"\n"), 0o644); err != nil {
		t.Fatalf("write the project's config: %v", err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("pwd: %v", err)
	}
	cfg, err := loadLayers(machineFile, projectConfigName, wd, projectConfigRequired)
	if err != nil {
		t.Fatalf("loadLayers: %v", err)
	}
	return approveMailbox{cfg: cfg, cfgPath: machineFile}
}

// draft writes <id><ext>.draft in the blocked directory, the way task new leaves
// it: agent human, still undrafted.
func (m approveMailbox) draft(t *testing.T, id string) string {
	t.Helper()
	path, err := writeTaskDraft(m.cfg, id, "fix backup", "human", 5)
	if err != nil {
		t.Fatalf("writeTaskDraft: %v", err)
	}
	return path
}

// active is where a sent ticket lands: the plain name in the active directory.
func (m approveMailbox) active(id string) string {
	return filepath.Join(m.cfg.Mailbox.Active, id+m.cfg.Mailbox.TaskExt[0])
}

// runCommand runs one command line the way main does, and hands back the exit
// code with what the two streams got. It is the whole point of these tests: the
// exit code is what a shell, a Makefile or an agent's own script sees, and only
// the dispatch produces it.
func runCommand(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()

	dir := t.TempDir()
	outPath, errPath := filepath.Join(dir, "stdout"), filepath.Join(dir, "stderr")

	out, err := os.Create(outPath)
	if err != nil {
		t.Fatalf("create stdout capture: %v", err)
	}
	errf, err := os.Create(errPath)
	if err != nil {
		t.Fatalf("create stderr capture: %v", err)
	}

	// The command writes through os.Stdout and os.Stderr, which are *os.File, so
	// the capture has to be files too: a pipe would fill and block the command
	// before it finished.
	savedOut, savedErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = out, errf
	defer func() { os.Stdout, os.Stderr = savedOut, savedErr }()

	code = run(args)

	// Closed before the read, so what is on disk is all there was.
	if err := out.Close(); err != nil {
		t.Fatalf("close stdout capture: %v", err)
	}
	if err := errf.Close(); err != nil {
		t.Fatalf("close stderr capture: %v", err)
	}
	return code, readCapture(t, outPath), readCapture(t, errPath)
}

func readCapture(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read capture %s: %v", path, err)
	}
	return string(data)
}

// A successful approve exits 0 and prints one thing: the path the ticket moved
// to. Before the fix this command line ended 2, having refused its own subcommand
// as an unexpected argument after the ticket was already sent.
func TestApproveCommandExitsZeroAndPrintsThePath(t *testing.T) {
	m := newApproveMailbox(t)
	const id = "fix-backup-5fb761e4"
	draft := m.draft(t, id)

	code, stdout, stderr := runCommand(t, "approve", "-config", m.cfgPath, id, "coder")

	if code != 0 {
		t.Errorf("exit code = %d, want 0. stdout %q stderr %q", code, stdout, stderr)
	}
	if want := m.active(id) + "\n"; stdout != want {
		t.Errorf("stdout = %q, want exactly the path it moved to plus a newline %q", stdout, want)
	}
	if stderr != "" {
		t.Errorf("a successful approve prints nothing on stderr, got %q", stderr)
	}

	// And the move really happened: the ticket is in the active directory under
	// the plain name, the draft is gone, and the agent named is the one written.
	if _, err := os.Stat(m.active(id)); err != nil {
		t.Errorf("published ticket missing: %v", err)
	}
	if _, err := os.Stat(draft); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the draft should be gone, stat: %v", err)
	}
	data, err := os.ReadFile(m.active(id))
	if err != nil {
		t.Fatal(err)
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("published ticket does not parse: %v\n%s", err, data)
	}
	if header.Agent != "coder" || header.ID != id {
		t.Errorf("header = %+v, want agent coder and id %s", header, id)
	}
}

// The one-argument form approves without sending: the ticket loses its .draft
// suffix, stays in the blocked directory with its bytes identical, and nothing
// lands where a watcher could claim it. It is the half of approve for "yes, and
// not yet", and the path it prints is the ticket's new name in blocked, since
// that is where a person finds it in the morning to send it.
func TestApproveWithoutAgentUndraftsWithoutSending(t *testing.T) {
	m := newApproveMailbox(t)
	const id = "fix-backup-5fb761e4"
	draft := m.draft(t, id)
	before, err := os.ReadFile(draft)
	if err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := runCommand(t, "approve", "-config", m.cfgPath, id)

	plain := filepath.Join(m.cfg.Mailbox.Blocked, id+m.cfg.Mailbox.TaskExt[0])
	if code != 0 {
		t.Errorf("exit code = %d, want 0. stdout %q stderr %q", code, stdout, stderr)
	}
	if want := plain + "\n"; stdout != want {
		t.Errorf("stdout = %q, want exactly the path it ends up at plus a newline %q", stdout, want)
	}
	if stderr != "" {
		t.Errorf("a successful approve prints nothing on stderr, got %q", stderr)
	}

	after, err := os.ReadFile(plain)
	if err != nil {
		t.Fatalf("the approved ticket is not there: %v", err)
	}
	// Byte-identical, not merely equivalent: approving without an agent renames and
	// writes nothing, so the header a person last read is the header still there.
	if string(after) != string(before) {
		t.Errorf("approve with no agent wrote to the ticket; it is a rename and nothing else:\n%s\n->\n%s", before, after)
	}
	if _, err := os.Stat(draft); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the draft name should be gone, stat: %v", err)
	}

	// Nothing that could start: no copy in the active directory, and no frozen name
	// left behind in either one.
	if _, err := os.Stat(m.active(id)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("approve with no agent must not send: %v", err)
	}
	for _, dir := range []string{m.cfg.Mailbox.Blocked, m.cfg.Mailbox.Active} {
		leftovers, err := filepath.Glob(filepath.Join(dir, "*"+task.FrozenSuffix))
		if err != nil {
			t.Fatal(err)
		}
		if len(leftovers) != 0 {
			t.Errorf("no .frozen should survive in %s: %v", dir, leftovers)
		}
	}

	// The agent it names is still the one task new wrote. Whoever sends it later
	// names who runs it; an approve on its own does not guess.
	header, _, err := task.Parse(after)
	if err != nil {
		t.Fatalf("the approved ticket does not parse: %v\n%s", err, after)
	}
	if header.Agent != "human" || header.ID != id {
		t.Errorf("header = %+v, want the ticket's own agent human and id %s", header, id)
	}
}

// A refusal is 1, not 2 and not 0: the command line was fine and the ticket was
// not. Every one of these leaves the ticket where it was.
func TestApproveCommandRefusalsExitOne(t *testing.T) {
	// Each subtest builds its own mailbox, so a refusal in one cannot be the
	// residue of another.
	setUp := func(t *testing.T) (approveMailbox, string) {
		t.Helper()
		m := newApproveMailbox(t)
		return m, m.draft(t, "fix-backup-5fb761e4")
	}

	t.Run("an agent that is not configured", func(t *testing.T) {
		m, draft := setUp(t)

		code, stdout, stderr := runCommand(t, "approve", "-config", m.cfgPath, "fix-backup-5fb761e4", "nobody")

		if code != 1 {
			t.Errorf("exit code = %d, want 1. stdout %q stderr %q", code, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("a refused approve prints no path, got %q", stdout)
		}
		for _, want := range []string{"nobody", "coder", "review"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr should name %q, got %q", want, stderr)
			}
		}
		assertStillDraft(t, m, draft)
	})

	t.Run("a reference that matches nothing", func(t *testing.T) {
		m, draft := setUp(t)

		code, stdout, stderr := runCommand(t, "approve", "-config", m.cfgPath, "no-such-task-00000000", "coder")

		if code != 1 {
			t.Errorf("exit code = %d, want 1. stdout %q stderr %q", code, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("a refused approve prints no path, got %q", stdout)
		}
		if !strings.Contains(stderr, "no task matches") {
			t.Errorf("stderr should say nothing matched, got %q", stderr)
		}
		assertStillDraft(t, m, draft)
	})

	t.Run("a reference that matches more than one task", func(t *testing.T) {
		m := newApproveMailbox(t)
		first := m.draft(t, "fix-backup-1111aaaa")
		second := filepath.Join(m.cfg.Mailbox.Blocked, "fix-backup-2222bbbb.md.draft")
		data := []byte("---\nid: fix-backup-2222bbbb\nagent: human\n---\nThe other one.\n")
		if err := os.WriteFile(second, data, 0o644); err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr := runCommand(t, "approve", "-config", m.cfgPath, "fix-backup*", "coder")

		if code != 1 {
			t.Errorf("exit code = %d, want 1. stdout %q stderr %q", code, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("a refused approve prints no path, got %q", stdout)
		}
		for _, want := range []string{"fix-backup-1111aaaa", "fix-backup-2222bbbb"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr should list %q, got %q", want, stderr)
			}
		}
		assertStillDraft(t, m, first)
	})

	t.Run("a draft that cannot be read", func(t *testing.T) {
		m, draft := setUp(t)
		if err := os.Chmod(draft, 0); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		t.Cleanup(func() { os.Chmod(draft, 0o644) })

		code, stdout, stderr := runCommand(t, "approve", "-config", m.cfgPath, "fix-backup-5fb761e4", "coder")

		if code != 1 {
			t.Errorf("exit code = %d, want 1. stdout %q stderr %q", code, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("a refused approve prints no path, got %q", stdout)
		}
	})

	// A ticket that is not a draft at all - approve's own refusal, the one that
	// sends a person to task send - is a refusal too, and still 1.
	t.Run("a ticket that is already plain", func(t *testing.T) {
		m, draft := setUp(t)
		plain := strings.TrimSuffix(draft, task.DraftSuffix)
		if err := os.Rename(draft, plain); err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr := runCommand(t, "approve", "-config", m.cfgPath, "fix-backup-5fb761e4", "coder")

		if code != 1 {
			t.Errorf("exit code = %d, want 1. stdout %q stderr %q", code, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("a refused approve prints no path, got %q", stdout)
		}
		if !strings.Contains(stderr, "not a draft") || !strings.Contains(stderr, "task send") {
			t.Errorf("stderr should say the ticket is not a draft and point at task send, got %q", stderr)
		}
		if _, err := os.Stat(plain); err != nil {
			t.Errorf("the plain ticket should be untouched: %v", err)
		}
	})

	// Approving with no agent goes down the same refusals: the reference resolves
	// the same way, and a ticket that is not a draft is not a draft whichever form
	// was typed.
	t.Run("a reference that matches nothing, with no agent", func(t *testing.T) {
		m, draft := setUp(t)

		code, stdout, stderr := runCommand(t, "approve", "-config", m.cfgPath, "no-such-task-00000000")

		if code != 1 {
			t.Errorf("exit code = %d, want 1. stdout %q stderr %q", code, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("a refused approve prints no path, got %q", stdout)
		}
		if !strings.Contains(stderr, "no task matches") {
			t.Errorf("stderr should say nothing matched, got %q", stderr)
		}
		assertStillDraft(t, m, draft)
	})

	t.Run("a reference that matches more than one task, with no agent", func(t *testing.T) {
		m := newApproveMailbox(t)
		first := m.draft(t, "fix-backup-1111aaaa")
		second := filepath.Join(m.cfg.Mailbox.Blocked, "fix-backup-2222bbbb.md.draft")
		data := []byte("---\nid: fix-backup-2222bbbb\nagent: human\n---\nThe other one.\n")
		if err := os.WriteFile(second, data, 0o644); err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr := runCommand(t, "approve", "-config", m.cfgPath, "fix-backup*")

		if code != 1 {
			t.Errorf("exit code = %d, want 1. stdout %q stderr %q", code, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("a refused approve prints no path, got %q", stdout)
		}
		for _, want := range []string{"fix-backup-1111aaaa", "fix-backup-2222bbbb"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("stderr should list %q, got %q", want, stderr)
			}
		}
		assertStillDraft(t, m, first)
	})

	t.Run("a ticket that is already plain, with no agent", func(t *testing.T) {
		m, draft := setUp(t)
		plain := strings.TrimSuffix(draft, task.DraftSuffix)
		if err := os.Rename(draft, plain); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(plain)
		if err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr := runCommand(t, "approve", "-config", m.cfgPath, "fix-backup-5fb761e4")

		if code != 1 {
			t.Errorf("exit code = %d, want 1. stdout %q stderr %q", code, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("a refused approve prints no path, got %q", stdout)
		}
		// Approving something already approved is a mistake worth hearing about
		// rather than a silent mv, so the refusal says what it found.
		if !strings.Contains(stderr, "not a draft") {
			t.Errorf("stderr should say the ticket is not a draft, got %q", stderr)
		}
		after, err := os.ReadFile(plain)
		if err != nil {
			t.Fatalf("the plain ticket should be untouched: %v", err)
		}
		if string(before) != string(after) {
			t.Error("the refused ticket was rewritten")
		}
	})

	t.Run("a ticket that is running, with no agent", func(t *testing.T) {
		m, draft := setUp(t)
		running := strings.TrimSuffix(draft, task.DraftSuffix) + task.WIPSuffix
		if err := os.Rename(draft, running); err != nil {
			t.Fatal(err)
		}

		code, stdout, stderr := runCommand(t, "approve", "-config", m.cfgPath, "fix-backup-5fb761e4")

		if code != 1 {
			t.Errorf("exit code = %d, want 1. stdout %q stderr %q", code, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("a refused approve prints no path, got %q", stdout)
		}
		if !strings.Contains(stderr, "is running") {
			t.Errorf("stderr should name the state the ticket is in, got %q", stderr)
		}
		if _, err := os.Stat(running); err != nil {
			t.Errorf("the running ticket should be untouched: %v", err)
		}
	})
}

// A wrong command line is 2: the ticket was never looked at. No task at all, more
// words than one task and one agent, an unknown flag, and a config path that does
// not exist. Note what is *not* here: a task with no agent, which is the second
// form of the command and approves the ticket without sending it.
func TestApproveCommandUsageErrorsExitTwo(t *testing.T) {
	t.Run("no arguments at all", func(t *testing.T) {
		m := newApproveMailbox(t)
		m.draft(t, "fix-backup-5fb761e4")

		code, stdout, stderr := runCommand(t, "approve")

		assertUsage(t, code, stderr, "needs a task")
		if stdout != "" {
			t.Errorf("a usage error prints no path, got %q", stdout)
		}
		assertStillDraft(t, m, filepath.Join(m.cfg.Mailbox.Blocked, "fix-backup-5fb761e4.md.draft"))
	})

	// One agent is the most the command takes, so a third word is a command-line
	// mistake and not a second agent to fall back on.
	t.Run("more than one agent", func(t *testing.T) {
		m := newApproveMailbox(t)
		m.draft(t, "fix-backup-5fb761e4")
		code, stdout, stderr := runCommand(t, "approve", "-config", m.cfgPath, "fix-backup-5fb761e4", "coder", "review")
		assertUsage(t, code, stderr, "needs a task")
		if _, err := os.Stat(m.active("fix-backup-5fb761e4")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a usage error must not send anything: %v", err)
		}
		if _, err := os.Stat(filepath.Join(m.cfg.Mailbox.Blocked, "fix-backup-5fb761e4.md.draft")); err != nil {
			t.Errorf("a usage error must not undraft anything: %v", err)
		}
		if stdout != "" {
			t.Errorf("a usage error prints no path, got %q", stdout)
		}
	})

	t.Run("an unknown flag", func(t *testing.T) {
		m := newApproveMailbox(t)
		m.draft(t, "fix-backup-5fb761e4")
		code, _, stderr := runCommand(t, "approve", "-config", m.cfgPath, "-nope", "fix-backup-5fb761e4", "coder")
		if code != 2 {
			t.Errorf("exit code = %d, want 2. stderr %q", code, stderr)
		}
		if !strings.Contains(stderr, "-nope") {
			t.Errorf("stderr should name the flag it refused, got %q", stderr)
		}
		// The flag package prints the usage itself when a flag is refused; the
		// command must not print it a second time on the way out. The whole usage
		// block is the marker, because it now lists two forms and so no one line of
		// it appears only once per printing.
		if n := strings.Count(stderr, approveUsage); n != 1 {
			t.Errorf("the usage should be printed once, found %d:\n%s", n, stderr)
		}
		if _, err := os.Stat(m.active("fix-backup-5fb761e4")); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a usage error must not send anything: %v", err)
		}
	})

	t.Run("a config that does not exist", func(t *testing.T) {
		m := newApproveMailbox(t)
		m.draft(t, "fix-backup-5fb761e4")

		code, stdout, stderr := runCommand(t, "approve", "-config", "no-such-config.yaml", "fix-backup-5fb761e4", "coder")

		if code != 2 {
			t.Errorf("exit code = %d, want 2. stdout %q stderr %q", code, stdout, stderr)
		}
		if stdout != "" {
			t.Errorf("a usage error prints no path, got %q", stdout)
		}
		if !strings.Contains(stderr, "no-such-config.yaml") {
			t.Errorf("stderr should name the config it could not read, got %q", stderr)
		}
		assertStillDraft(t, m, filepath.Join(m.cfg.Mailbox.Blocked, "fix-backup-5fb761e4.md.draft"))
	})
}

// A command that refuses a flag set its own usage, so -h answers with it once
// and leaves happy: that is what asking for help means. It is spelled here
// because runApprove parses with ContinueOnError to keep the exit in main, and
// under that handling -h is an error the flag package returns rather than an
// exit of its own, so an unhandled ErrHelp would turn help into exit 2.
func TestApproveCommandHelpExitsZero(t *testing.T) {
	newApproveMailbox(t)

	code, stdout, stderr := runCommand(t, "approve", "-h")

	if code != 0 {
		t.Errorf("exit code = %d, want 0. stdout %q stderr %q", code, stdout, stderr)
	}
	if !strings.Contains(stderr, approveUsage) {
		t.Errorf("stderr should carry the approve usage, got %q", stderr)
	}
	// Both forms are in the usage, since which one you typed is the whole point of
	// the command: the text has to say what each does.
	for _, want := range []string{"<ref> <agent>", "<ref>\n"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("the usage should show the form %q, got %q", want, stderr)
		}
	}
	if n := strings.Count(stderr, approveUsage); n != 1 {
		t.Errorf("the usage should be printed once, found %d:\n%s", n, stderr)
	}
	if stdout != "" {
		t.Errorf("help prints no path, got %q", stdout)
	}
}

// assertUsage checks the shape every usage error has: exit 2, the reason said,
// and the usage text with it, once.
func assertUsage(t *testing.T, code int, stderr, reason string) {
	t.Helper()
	if code != 2 {
		t.Errorf("exit code = %d, want 2. stderr %q", code, stderr)
	}
	if !strings.Contains(stderr, reason) {
		t.Errorf("stderr should say %q, got %q", reason, stderr)
	}
	if n := strings.Count(stderr, approveUsage); n != 1 {
		t.Errorf("the usage should be printed once, found %d:\n%s", n, stderr)
	}
}

// assertStillDraft is what every refusal owes: the ticket is findable where it
// was, under the draft name, with its contents untouched, and nothing landed in
// the active directory.
func assertStillDraft(t *testing.T, m approveMailbox, draft string) {
	t.Helper()

	data, err := os.ReadFile(draft)
	if err != nil {
		t.Fatalf("the draft should still be there: %v", err)
	}
	if header, _, err := task.Parse(data); err != nil {
		t.Errorf("the draft does not parse: %v\n%s", err, data)
	} else if header.Agent != "human" {
		t.Errorf("a refused approve rewrote the ticket's agent to %q", header.Agent)
	}
	if _, err := os.Stat(m.active("fix-backup-5fb761e4")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("nothing may land in the active directory: %v", err)
	}
	leftovers, err := filepath.Glob(filepath.Join(m.cfg.Mailbox.Active, "*"+task.FrozenSuffix))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Errorf("no .frozen should survive a refusal: %v", leftovers)
	}
}
