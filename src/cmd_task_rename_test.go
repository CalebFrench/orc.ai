// The tests for `task rename`: a task's name changed where it stands - the file,
// the id: in its frontmatter, and for a ticket that has run its branch and its
// worktree directory - or a refusal that leaves every one of them exactly where it
// was, with the reason said.
//
// The git side is real, the way remove's tests are: throwaway repositories from
// gitRepo, trees cut by worktreeFor, and git's own refusals - a locked tree, and a
// destination directory it would have walked into.
//
// What the tests cannot arrange they force, and they say which they did: the file
// rename fails on a frozen name already sitting in the directory, and the id line
// on a ticket its owner cannot write to. Both are failures after the branch was
// renamed and the tree moved, which is the unwind that matters. The one step no
// test reaches is the publish itself - a rename within one directory onto a name
// already checked empty - so the byte-for-byte restore its undo writes from is
// tested on the helper instead.
package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CalebFrench/task"
)

// renameFixtures is a mailbox with a git side: a repository at docker.workDir,
// worktrees under git.worktreeDir and a log root at agent.logDir, and nothing in
// the mailbox at all. What each test writes there - a plain ticket, a draft, a
// .task file, a name a run wears - is its own business; the git side is present
// even for the tests that never touch it, because a draft in a mailbox that has a
// repository behind it is the ordinary case, and the answer for it is "no branch
// and no tree".
func renameFixtures(t *testing.T) (cfg *OrcAiConfig, repo string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}

	repo = t.TempDir()
	gitRepo(t, repo)

	mb, _, _, _ := newMailbox(t)
	cfg = gitCfg(t, repo, filepath.Join(t.TempDir(), "wt"))
	cfg.Mailbox = mb.Mailbox
	cfg.Mailbox.TaskExt = []string{task.MarkdownSuffix}
	cfg.Agent.LogDir = filepath.Join(t.TempDir(), "logs")

	// The identity a branch's commit and a worktree's HEAD reflog are written
	// with: a container has no machine identity to read.
	for _, kv := range [][2]string{
		{"GIT_AUTHOR_NAME", "orc"}, {"GIT_AUTHOR_EMAIL", "orc@example.com"},
		{"GIT_COMMITTER_NAME", "orc"}, {"GIT_COMMITTER_EMAIL", "orc@example.com"},
	} {
		t.Setenv(kv[0], kv[1])
	}
	return cfg, repo
}

// ranTheWork leaves what a run leaves behind for the task in cfg: a worktree at
// <git.worktreeDir>/<id> on the branch named <id>, with one commit in it. It makes
// no log directory, because the logs are not a rename's to move.
func ranTheWork(t *testing.T, cfg *OrcAiConfig, id string) (worktree, commit string) {
	t.Helper()

	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte("the work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "add the feature")

	sha, err := git(cfg.Docker.WorkDir, "rev-parse", id)
	if err != nil {
		t.Fatalf("rev-parse %s: %v", id, err)
	}
	return wt, sha
}

// readTicketFile reads a ticket back into its header and body, failing the test
// when it is not there or does not parse.
func readTicketFile(t *testing.T, path string) (task.Header, string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	header, body, err := task.Parse(data)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return header, string(body)
}

// ticketBytes is a ticket whole, frontmatter included: what a refusal has to leave
// exactly as it found it, down to the last newline.
func ticketBytes(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// assertGone is the other half of assertStillThere: the name the rename took away
// is really gone, not left behind beside the new one.
func assertGone(t *testing.T, path, what string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("%s at %s is still there (err %v)", what, path, err)
	}
}

// TestRenameADraftStaysADraft is the smallest rename: a draft in blocked/, nothing
// of git's behind it. The file moves, its id moves with it, and it is a draft at
// the far end - the .draft is part of the name that follows the id.
func TestRenameADraftStaysADraft(t *testing.T) {
	cfg, repo := renameFixtures(t)
	const oldID, newID = "fix-backup-5fb761e4", "fix-spool-5fb761e4"

	draft, err := writeTaskDraft(cfg, oldID, "fix backup", "human", 5)
	if err != nil {
		t.Fatalf("writeTaskDraft: %v", err)
	}
	_, oldBody := readTicketFile(t, draft)

	to, err := renameTask(cfg, oldID, "fix-spool")
	if err != nil {
		t.Fatalf("renameTask: %v", err)
	}

	want := filepath.Join(cfg.Mailbox.Blocked, newID+task.MarkdownSuffix+task.DraftSuffix)
	if to != want {
		t.Errorf("renameTask returned %q, want %q", to, want)
	}
	header, body := readTicketFile(t, want)
	if header.ID != newID {
		t.Errorf("frontmatter id = %q, want %q", header.ID, newID)
	}
	if body != oldBody {
		t.Errorf("body changed:\n%q\nwant\n%q", body, oldBody)
	}
	if header.Agent != "human" || header.Priority != 5 {
		t.Errorf("header = %+v, want the draft's own agent and priority", header)
	}
	if task.Plain(filepath.Base(want), cfg.Mailbox.TaskExt) {
		t.Errorf("%s is no longer a draft, and the watcher would claim it", want)
	}
	assertGone(t, draft, "the draft")

	// Nothing of git's moved, because nothing of git's was there.
	if b := branchOut(t, repo, newID); b != "" {
		t.Errorf("branch %s appeared out of a draft rename: %q", newID, b)
	}
}

// TestRenameKeepsTheExtensionItHad: a mailbox that accepts .task renames a .task
// ticket into a .task name, since the extension it had is part of the name that
// follows the id.
func TestRenameKeepsTheExtensionItHad(t *testing.T) {
	cfg, _ := renameFixtures(t)
	cfg.Mailbox.TaskExt = []string{task.MarkdownSuffix, ".task"}
	const oldID = "notes-1a4b3c4d"

	path := filepath.Join(cfg.Mailbox.Blocked, oldID+".task")
	data, err := task.Encode(task.Header{ID: oldID, Agent: "planner", Priority: 2}, []byte("# notes\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	to, err := renameTask(cfg, oldID, "planning-notes")
	if err != nil {
		t.Fatalf("renameTask: %v", err)
	}
	if want := filepath.Join(cfg.Mailbox.Blocked, "planning-notes-1a4b3c4d.task"); to != want {
		t.Errorf("renameTask returned %q, want %q", to, want)
	}
	if header, _ := readTicketFile(t, to); header.ID != "planning-notes-1a4b3c4d" {
		t.Errorf("frontmatter id = %q, want the new id", header.ID)
	}
	assertGone(t, path, "the ticket under its old name")
}

// TestRenameKeepsOnlyTheTailTaskNewMinted is the difference between an identity and
// a name. The tail a rename keeps is the uniqueness suffix task new stamps on - a
// dash and eight hex characters - because that tail is the identity minted once, and
// besides the name it is the only part of the id a rename has any claim to.
//
// Keeping whatever follows the last hyphen instead treats the second half of a
// hand-dropped `fix-login` as an identity that was never minted: someone asked for
// `sign-in` and got `sign-in-login`, a name no command in this project would have
// produced and one that reads as a mistake rather than as a rename. So the tail is
// kept when it is eight hex characters, and a ticket that arrived with no such tail
// is named from the new name alone. The extension it had follows either way, which
// is what keeps a draft a draft.
//
// Eight hex after the last dash is all that tells a minted tail from a hand-written
// one, and a hand-written tail that looks minted is kept for it: dropping a real
// identity is the worse error of the two.
func TestRenameKeepsOnlyTheTailTaskNewMinted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		old   string // the id the ticket arrived with
		to    string // the new name asked for
		want  string // the id it ends up with
		draft bool
	}{
		{"a minted tail is kept", "ran-once-1a4b3c4d", "ran-twice", "ran-twice-1a4b3c4d", false},
		{"a hand-dropped hyphen is half a name", "fix-login", "sign-in", "sign-in", false},
		{"so is a hand-dropped number", "old-12345", "brand-new", "brand-new", false},
		{"an id with no hyphen has nothing to keep", "handwritten", "typed-up", "typed-up", false},
		{"a tail task new cannot mint is no identity", "shipped-DEADBEEF", "delivered", "delivered", false},
		{"a draft drops the name and keeps its .draft", "fix-login", "sign-in", "sign-in", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := renameFixtures(t)
			ext := task.MarkdownSuffix

			var path string
			var err error
			if tc.draft {
				if path, err = writeTaskDraft(cfg, tc.old, tc.old, "coder", 5); err != nil {
					t.Fatalf("writeTaskDraft: %v", err)
				}
				ext += task.DraftSuffix
			} else {
				path = writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: tc.old, Agent: "coder"}, "# the work\n")
			}

			to, err := renameTask(cfg, tc.old, tc.to)
			if err != nil {
				t.Fatalf("renameTask(%s, %s): %v", tc.old, tc.to, err)
			}
			if want := filepath.Join(cfg.Mailbox.Blocked, tc.want+ext); to != want {
				t.Errorf("renameTask returned %q, want %q", to, want)
			}
			assertGone(t, path, "the ticket under its old name")
			if header, _ := readTicketFile(t, to); header.ID != tc.want {
				t.Errorf("frontmatter id = %q, want %q", header.ID, tc.want)
			}
			// The state suffix means what it said: a draft is still no work, and a
			// plain ticket is still plain.
			if plain := task.Plain(filepath.Base(to), cfg.Mailbox.TaskExt); plain != !tc.draft {
				t.Errorf("task.Plain(%q) = %v, want %v", filepath.Base(to), plain, !tc.draft)
			}
		})
	}
}

// TestRenameBlockedTicketKeepsEverySubmission is the reason the command exists at
// all: the body, the rule and the heading over each run's results, moves untouched
// with the file. A fresh ticket written by hand and a renamed one are not the same
// ticket because the second one still has its history - both the one in the header
// and the paragraphs in the body.
func TestRenameBlockedTicketKeepsEverySubmission(t *testing.T) {
	cfg, _ := renameFixtures(t)
	const oldID = "fix-login-1a4b3c4d"

	path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: oldID, Agent: "coder", Priority: 3}, "# fix login\n\nIt 500s on a blank password.\n")
	if err := appendResults(path, "coder", "0123456789ab", "Root cause: the handler dereferences nil.", false); err != nil {
		t.Fatal(err)
	}
	if err := appendResults(path, "reviewer", "abcdef012345", "Agreed, and the test is missing.", false); err != nil {
		t.Fatal(err)
	}
	if err := recordHistory(path, task.HistoryEntry{Run: "0123456789ab", Agent: "coder", Exit: 0}); err != nil {
		t.Fatal(err)
	}
	_, body := readTicketFile(t, path)

	// A pattern with *, the way every task command takes a reference.
	to, err := renameTask(cfg, "fix-*", "login-500s")
	if err != nil {
		t.Fatalf("renameTask: %v", err)
	}

	header, newBody := readTicketFile(t, to)
	if newBody != body {
		t.Errorf("the body changed:\n%s\nwant:\n%s", newBody, body)
	}
	for _, heading := range []string{"# coder - 0123456789ab", "# reviewer - abcdef012345"} {
		if !strings.Contains(newBody, heading) {
			t.Errorf("submission heading %q is gone:\n%s", heading, newBody)
		}
	}
	if header.ID != "login-500s-1a4b3c4d" {
		t.Errorf("frontmatter id = %q, want login-500s-1a4b3c4d", header.ID)
	}
	if header.Agent != "coder" || header.Priority != 3 {
		t.Errorf("header = %+v, want the ticket's own agent and priority", header)
	}
	if len(header.History) != 1 || header.History[0].Run != "0123456789ab" {
		t.Errorf("history = %+v, want the one attempt that ran", header.History)
	}
	assertGone(t, path, "the ticket under its old name")
}

// TestRenameRefusesANameOutsideTheSet is task new's rule applied on the way back
// in: the offending character named, and nothing rewritten - above all, the name
// is not repaired into something else.
func TestRenameRefusesANameOutsideTheSet(t *testing.T) {
	for _, tc := range []struct {
		name string
		char string
	}{
		// A name is one word of [a-zA-Z0-9_-], and the refusal names the one
		// character that broke it.
		{"fix login", " "},
		{"fix.login", "."},
		{"fix/login", "/"},
		{"fix!", "!"},
		{"", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := renameFixtures(t)
			const id = "fix-backup-5fb761e4"
			path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: id, Agent: "coder"}, "# the work\n")
			before := ticketBytes(t, path)

			if _, err := renameTask(cfg, id, tc.name); err == nil {
				t.Fatalf("renameTask(%q) succeeded, want a refusal", tc.name)
			} else if tc.char != "" && !strings.Contains(err.Error(), tc.char) {
				t.Errorf("error %q should name the offending character %q", err, tc.char)
			}

			if got := ticketBytes(t, path); got != before {
				t.Errorf("the ticket changed after a refused name:\n%s\nwant\n%s", got, before)
			}
			// Nothing else appeared either: a refused name is never repaired
			// into one the command could use.
			entries, err := os.ReadDir(cfg.Mailbox.Blocked)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Name() != id+task.MarkdownSuffix {
				names := make([]string, 0, len(entries))
				for _, e := range entries {
					names = append(names, e.Name())
				}
				t.Errorf("blocked/ holds %v, want only %s", names, id+task.MarkdownSuffix)
			}
		})
	}
}

// TestRenameRefusesATakenID: two tickets, the same hex tail, one name each. The id
// a rename would mint already answers to a ticket - in the same directory, and
// then in the other one - and the refusal comes before anything is written, so the
// branch this ticket has runs under its own name still.
func TestRenameRefusesATakenID(t *testing.T) {
	cfg, repo := renameFixtures(t)
	const takenID, id = "alpha-1a4b3c4d", "beta-1a4b3c4d"

	taken := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: takenID, Agent: "coder"}, "# the one that stays\n")
	path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: id, Agent: "coder"}, "# the work\n")
	before := ticketBytes(t, path)
	if _, err := git(repo, "branch", id, "main"); err != nil {
		t.Fatal(err)
	}

	if _, err := renameTask(cfg, id, "alpha"); err == nil {
		t.Fatal("renaming onto a taken id succeeded")
	} else if !strings.Contains(err.Error(), "taken") {
		t.Errorf("error %q should say the id is taken", err)
	}

	if got := ticketBytes(t, path); got != before {
		t.Errorf("the ticket changed:\n%s\nwant\n%s", got, before)
	}
	assertStillThere(t, taken, "the ticket whose id was taken")
	if got := ticketBytes(t, taken); !strings.Contains(got, takenID) {
		t.Errorf("the other ticket was touched: %s", got)
	}
	// The branch is the first thing a rename writes, so it is the proof that
	// nothing was.
	if b := branchOut(t, repo, id); b == "" {
		t.Errorf("branch %s was renamed by a rename that refused", id)
	}
	if b := branchOut(t, repo, "alpha-1a4b3c4d"); b != "" {
		t.Errorf("a second branch named %s appeared: %q", "alpha-1a4b3c4d", b)
	}

	// The same name the ticket already has is refused the same way, and for the
	// same reason: there is nothing to do, and the id it would mint is its own.
	if _, err := renameTask(cfg, id, "beta"); err == nil {
		t.Error("renaming a task to the name it already has succeeded")
	}

	// The name free in this ticket's own directory and taken one directory over is
	// the same collision: one id serves the whole mailbox, and the queued ticket
	// that answers to it has the branch and the worktree that a rename would take.
	if err := os.Rename(taken, filepath.Join(cfg.Mailbox.Active, takenID+task.MarkdownSuffix)); err != nil {
		t.Fatal(err)
	}
	if _, err := renameTask(cfg, id, "alpha"); err == nil {
		t.Error("a ticket renamed onto an id that has queued work succeeded")
	}
	assertStillThere(t, path, "the ticket under its old name")
}

// TestRenameRefusesATaskInFlight: a name that belongs to a run is not a name to
// change - the server holds that path. A run stamp in the name is refused by the
// stamp, and a frozen name by the freeze, which is a claim or an edit either way.
func TestRenameRefusesATaskInFlight(t *testing.T) {
	const id = "in-flight-1a4b3c4d"
	for _, tc := range []struct {
		name string
		file string
		want string
	}{
		{"a run in its name", id + ".0123456789ab" + task.MarkdownSuffix + task.WIPSuffix, "run 0123456789ab"},
		{"a wip with no run id", id + task.MarkdownSuffix + task.WIPSuffix, "in flight"},
		{"a frozen ticket", id + task.MarkdownSuffix + task.FrozenSuffix, "frozen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := renameFixtures(t)

			dir := cfg.Mailbox.Active
			if strings.HasSuffix(tc.file, task.FrozenSuffix) {
				dir = cfg.Mailbox.Blocked
			}
			path := filepath.Join(dir, tc.file)
			data, err := task.Encode(task.Header{ID: id, Agent: "coder", Priority: 5}, []byte("# the work\n"))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatal(err)
			}
			before := ticketBytes(t, path)

			if _, err := renameTask(cfg, id, "renamed"); err == nil {
				t.Fatal("renaming a task in flight succeeded")
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q should say %q", err, tc.want)
			}

			if got := ticketBytes(t, path); got != before {
				t.Errorf("the ticket in flight changed:\n%s\nwant\n%s", got, before)
			}
			assertGone(t, filepath.Join(dir, strings.Replace(tc.file, id, "renamed-1a4b3c4d", 1)),
				"a ticket the refusal made")
		})
	}
}

// TestRenameATicketInCompleteIsOutOfScope: a finished ticket's name is part of its
// history, so the reference does not resolve to it. The refusal says that rather
// than leaving a person to wonder whether the ticket exists at all - one finished
// ticket or several, since a pattern over a family of shipped work is the ordinary
// way to hit this and "no task matches" would be a sentence about a ticket that is
// plainly in the mailbox.
func TestRenameATicketInCompleteIsOutOfScope(t *testing.T) {
	t.Run("one finished ticket", func(t *testing.T) {
		cfg, _ := renameFixtures(t)
		const id = "shipped-1a4b3c4d"

		path := writeTask(t, cfg.Mailbox.Complete, task.Header{ID: id, Agent: "coder"}, "# done\n")
		before := ticketBytes(t, path)

		if _, err := renameTask(cfg, id, "shipped-later"); err == nil {
			t.Fatal("a ticket in complete/ renamed")
		} else if !strings.Contains(err.Error(), cfg.Mailbox.Complete) {
			t.Errorf("error %q should name the directory it will not rename out of", err)
		}
		if got := ticketBytes(t, path); got != before {
			t.Errorf("the finished ticket changed:\n%s\nwant\n%s", got, before)
		}
	})

	// Two finished tickets and no live one: the refusal names both and says they are
	// finished, which is the whole answer. A live ticket the same reference matches
	// is refused by the resolver instead, with the two live ids - rename's reason is
	// never asked for ahead of that one.
	t.Run("two finished tickets name both", func(t *testing.T) {
		cfg, _ := renameFixtures(t)

		first := writeTask(t, cfg.Mailbox.Complete, task.Header{ID: "shipped-one-1a4b3c4d", Agent: "coder"}, "# done\n")
		second := writeTask(t, cfg.Mailbox.Complete, task.Header{ID: "shipped-two-2b5c6d7e", Agent: "coder"}, "# done too\n")
		were := []string{ticketBytes(t, first), ticketBytes(t, second)}

		_, err := renameTask(cfg, "shipped-*", "filed-away")
		if err == nil {
			t.Fatal("finished tickets renamed")
		}
		for _, want := range []string{"shipped-one-1a4b3c4d", "shipped-two-2b5c6d7e", cfg.Mailbox.Complete} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q should name %q", err, want)
			}
		}
		for i, path := range []string{first, second} {
			if got := ticketBytes(t, path); got != were[i] {
				t.Errorf("the finished ticket %d changed:\n%s\nwant\n%s", i+1, got, were[i])
			}
		}
	})
}

// TestRenameAQueuedTicketInActive: a plain file in active/ is waiting for a slot,
// not running, and a rename takes it. The in-flight refusal turns away runs.
func TestRenameAQueuedTicketInActive(t *testing.T) {
	cfg, _ := renameFixtures(t)
	const id = "queued-1a4b3c4d"

	path := writeTask(t, cfg.Mailbox.Active, task.Header{ID: id, Agent: "coder"}, "# the work\n")

	to, err := renameTask(cfg, id, "queued-now")
	if err != nil {
		t.Fatalf("renameTask: %v", err)
	}
	if want := filepath.Join(cfg.Mailbox.Active, "queued-now-1a4b3c4d.md"); to != want {
		t.Errorf("renameTask returned %q, want %q", to, want)
	}
	if header, _ := readTicketFile(t, to); header.ID != "queued-now-1a4b3c4d" {
		t.Errorf("frontmatter id = %q, want the new id", header.ID)
	}
	assertGone(t, path, "the queued ticket under its old name")
}

// TestRenameRefusesAFileWhoseTwoIdsDisagree: the frontmatter id and the name are
// one string by construction, and a file that arrived disagreeing is somebody's
// task that must not be renamed into a third.
func TestRenameRefusesAFileWhoseTwoIdsDisagree(t *testing.T) {
	cfg, _ := renameFixtures(t)
	const id = "renamed-by-hand-1a4b3c4d"

	// The file's name is one task's, its frontmatter another's: the way a hand
	// rename or a replaced frontmatter leaves a ticket.
	path := filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)
	data, err := task.Encode(task.Header{ID: "other-task-9999ffff", Agent: "coder"}, []byte("# the work\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	before := ticketBytes(t, path)

	if _, err := renameTask(cfg, id, "settled-at-last"); err == nil {
		t.Fatal("a ticket whose frontmatter names another task renamed")
	} else if !strings.Contains(err.Error(), "other-task-9999ffff") {
		t.Errorf("error %q should name the id in the frontmatter", err)
	}
	if got := ticketBytes(t, path); got != before {
		t.Errorf("the ticket changed:\n%s\nwant\n%s", got, before)
	}
}

// gitSide is what a ticket that has run has behind it: the tree, and the branch,
// either of them missing and neither a surprise.
type gitSide struct {
	worktree string // the tree's path, "" when there is no tree
	commit   string // the commit the branch was on, "" when there is no branch
}

// TestRenameATicketThatHasRun is the three cases a ticket that ran comes in: the
// branch and the tree, one of them, or the other. All of it named after the id
// goes with the ticket, and none of it is a commit rewritten - the branch points
// at the same commit at the far end as it did at the start.
func TestRenameATicketThatHasRun(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, cfg *OrcAiConfig, id string) gitSide
	}{
		{"branch and worktree", func(t *testing.T, cfg *OrcAiConfig, id string) gitSide {
			wt, sha := ranTheWork(t, cfg, id)
			return gitSide{worktree: wt, commit: sha}
		}},
		{"a branch only", func(t *testing.T, cfg *OrcAiConfig, id string) gitSide {
			// The tree is gone - removed by hand, or by a complete that took it -
			// and the branch it was on is left behind.
			if _, err := git(cfg.Docker.WorkDir, "branch", id, "main"); err != nil {
				t.Fatal(err)
			}
			sha, err := git(cfg.Docker.WorkDir, "rev-parse", id)
			if err != nil {
				t.Fatal(err)
			}
			return gitSide{commit: sha}
		}},
		{"a worktree only", func(t *testing.T, cfg *OrcAiConfig, id string) gitSide {
			// A tree with no branch of the task's name under it: git still owns
			// the directory, and still moves it.
			root, err := worktreeRoot(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(root, id)
			if _, err := git(cfg.Docker.WorkDir, "worktree", "add", "--detach", dir, "main"); err != nil {
				t.Fatal(err)
			}
			return gitSide{worktree: dir}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, repo := renameFixtures(t)
			const oldID = "ran-once-1a4b3c4d"
			const newID = "ran-once-again-1a4b3c4d"

			path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: oldID, Agent: "coder"}, "# the work\n")
			side := tc.setup(t, cfg, oldID)

			to, err := renameTask(cfg, oldID, "ran-once-again")
			if err != nil {
				t.Fatalf("renameTask: %v", err)
			}
			if want := filepath.Join(cfg.Mailbox.Blocked, newID+task.MarkdownSuffix); to != want {
				t.Errorf("renameTask returned %q, want %q", to, want)
			}
			assertGone(t, path, "the ticket under its old name")
			if header, _ := readTicketFile(t, to); header.ID != newID {
				t.Errorf("frontmatter id = %q, want %q", header.ID, newID)
			}

			// The branch went with it, and points at the commit it was on: a ref
			// renamed, no commit rewritten.
			if b := branchOut(t, repo, oldID); b != "" {
				t.Errorf("branch %s is still there: %q", oldID, b)
			}
			if side.commit == "" {
				if b := branchOut(t, repo, newID); b != "" {
					t.Errorf("branch %s appeared where there was no branch to rename: %q", newID, b)
				}
			} else {
				if b := branchOut(t, repo, newID); b == "" {
					t.Fatalf("branch %s was never renamed", newID)
				}
				if sha, err := git(repo, "rev-parse", newID); err != nil {
					t.Errorf("rev-parse %s: %v", newID, err)
				} else if sha != side.commit {
					t.Errorf("branch %s points at %s, want the commit it came from %s", newID, sha, side.commit)
				}
			}

			// And the tree, if there was one: the directory moved, its work with
			// it, and git's own registration pointing at the new place.
			if side.worktree != "" {
				assertGone(t, side.worktree, "the worktree under its old path")
				moved := filepath.Join(filepath.Dir(side.worktree), newID)
				if !isDir(moved) {
					t.Fatalf("the worktree is not at %s", moved)
				}
				if side.commit != "" {
					if _, err := os.Stat(filepath.Join(moved, "feature.txt")); err != nil {
						t.Errorf("the committed work is not in the moved tree: %v", err)
					}
				}
				listing, err := git(repo, "worktree", "list")
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(listing, moved) {
					t.Errorf("git worktree list does not know about %s:\n%s", moved, listing)
				}
				if strings.Contains(listing, side.worktree) {
					t.Errorf("git worktree list still holds the old path %s:\n%s", side.worktree, listing)
				}
			}
		})
	}
}

// TestRenameRefusesAWorktreeGitWillNotMove: a locked tree is git's to refuse, and
// the whole rename comes back. Nothing is renamed - not the branch, which the
// rename took first, not the tree, and not the ticket.
func TestRenameRefusesAWorktreeGitWillNotMove(t *testing.T) {
	cfg, repo := renameFixtures(t)
	const oldID = "locked-1a4b3c4d"

	path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: oldID, Agent: "coder"}, "# the work\n")
	before := ticketBytes(t, path)
	worktree, _ := ranTheWork(t, cfg, oldID)

	if _, err := git(repo, "worktree", "lock", worktree); err != nil {
		t.Fatal(err)
	}

	if _, err := renameTask(cfg, oldID, "unlocked"); err == nil {
		t.Fatal("a worktree git refuses to move renamed anyway")
	} else {
		// Git's own reason, with the tree it is about named.
		if !strings.Contains(err.Error(), worktree) {
			t.Errorf("error %q should name the worktree it could not move", err)
		}
		if !strings.Contains(err.Error(), "locked") {
			t.Errorf("error %q should carry git's reason, which is that the tree is locked", err)
		}
	}

	assertStillThere(t, path, "the ticket")
	if got := ticketBytes(t, path); got != before {
		t.Errorf("the ticket's frontmatter changed:\n%s\nwant\n%s", got, before)
	}
	if !isDir(worktree) {
		t.Errorf("the worktree at %s is gone", worktree)
	}
	assertGone(t, filepath.Join(filepath.Dir(worktree), "unlocked-1a4b3c4d"), "a worktree the refusal moved")

	if b := branchOut(t, repo, oldID); b == "" {
		t.Error("the branch was left renamed by a rename that failed")
	}
	if b := branchOut(t, repo, "unlocked-1a4b3c4d"); b != "" {
		t.Errorf("branch unlocked-1a4b3c4d is there: %q", b)
	}
}

// TestRenamePutsTheBranchBackWhenTheFileRenameFails is the unwind: the branch was
// renamed and the tree moved, and then the file would not move - a frozen name is
// already in the directory, which is what freeze refuses. Everything the rename had
// done goes back, and the ticket is left under its own name with its frontmatter
// exactly as it arrived.
func TestRenamePutsTheBranchBackWhenTheFileRenameFails(t *testing.T) {
	cfg, repo := renameFixtures(t)
	const oldID = "stuck-1a4b3c4d"

	path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: oldID, Agent: "coder"}, "# the work\n")
	before := ticketBytes(t, path)
	worktree, _ := ranTheWork(t, cfg, oldID)

	// The obstruction: the editing name, which freeze refuses to step on, taken by
	// an edit that is happening somewhere else right now.
	frozen := filepath.Join(cfg.Mailbox.Blocked, oldID+".md.frozen")
	if err := os.WriteFile(frozen, []byte("---\nid: stuck\n---\nmid-edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := renameTask(cfg, oldID, "unstuck"); err == nil {
		t.Fatal("the rename published over a frozen file")
	} else if !strings.Contains(err.Error(), "out of circulation") {
		t.Errorf("error %q should say the file would not move", err)
	}

	assertStillThere(t, path, "the ticket")
	if got := ticketBytes(t, path); got != before {
		t.Errorf("the ticket's frontmatter changed:\n%s\nwant\n%s", got, before)
	}
	assertGone(t, filepath.Join(cfg.Mailbox.Blocked, "unstuck-1a4b3c4d.md"), "a ticket the failed rename published")

	if b := branchOut(t, repo, oldID); b == "" {
		t.Error("the branch was not put back after the file rename failed")
	}
	if b := branchOut(t, repo, "unstuck-1a4b3c4d"); b != "" {
		t.Errorf("branch unstuck-1a4b3c4d is still renamed: %q", b)
	}
	if !isDir(worktree) {
		t.Errorf("the worktree was left at %s and not put back", filepath.Join(filepath.Dir(worktree), "unstuck-1a4b3c4d"))
	}
	listing, err := git(repo, "worktree", "list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listing, worktree) {
		t.Errorf("git worktree list does not hold the tree's old path %s:\n%s", worktree, listing)
	}
}

// TestRenameRefusesANameThatCouldNotBeABranchOrADirectory: task new can never be
// handed these, because flag stops parsing at the first positional and `task new
// -oopsdraft` is a flag error. A rename's new name always follows the reference,
// so a leading dash arrives as a name, and task.Slug lets a leading dash through -
// and HEAD is a perfectly spelled word. Both are ids the pipeline refuses to run:
// the watcher logs the ticket back to blocked saying something about an option or
// about HEAD, and `task remove` on the result reads the id as a flag. The id is a
// directory name and a branch name before any of that, so the rename says no and
// the ticket keeps the name it came with.
func TestRenameRefusesANameThatCouldNotBeABranchOrADirectory(t *testing.T) {
	for _, tc := range []struct {
		name string
		old  string // the ticket's id, hand-dropped ones having no hex tail to keep
		want string
	}{
		{"-oops", "plain-one-1a4b3c4d", "as an option"},
		// A ticket dropped in by hand with no hex tail has nothing to keep, so the
		// new file is named from the slug alone - and the slug git will not take.
		{"HEAD", "handwritten", "will not name a branch HEAD"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, _ := renameFixtures(t)

			path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: tc.old, Agent: "coder"}, "# the work\n")
			before := ticketBytes(t, path)

			if _, err := renameTask(cfg, tc.old, tc.name); err == nil {
				t.Fatalf("renaming %s to %q succeeded", tc.old, tc.name)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q should say %q", err, tc.want)
			}

			if got := ticketBytes(t, path); got != before {
				t.Errorf("the ticket changed:\n%s\nwant\n%s", got, before)
			}
			entries, err := os.ReadDir(cfg.Mailbox.Blocked)
			if err != nil {
				t.Fatal(err)
			}
			if len(entries) != 1 || entries[0].Name() != tc.old+task.MarkdownSuffix {
				names := make([]string, 0, len(entries))
				for _, e := range entries {
					names = append(names, e.Name())
				}
				t.Errorf("blocked/ holds %v, want only %s", names, tc.old+task.MarkdownSuffix)
			}
		})
	}
}

// TestRenameRefusesATicketAnotherOneWaitsOn is the consequence that reaches past
// the one file: depends-on is resolved live, by reference, at every look the
// watcher takes, and a reference that matches nothing holds its ticket to no one.
// Rename the ticket a wait points at and the wait can end with nobody's say-so -
// the ticket goes from waiting to queued and the next tick starts work that was
// being held for a reason. This command changes one ticket, so it refuses and names
// the tickets whose wait would end, along with the references each holds.
//
// "Can", because the wait is the ticket's whole unmet set rather than one line of
// its frontmatter: what the guard asks is whether anything at all is left holding
// the ticket afterwards. The subtests below are both halves of that - the wait that
// really does end, and the three waits that survive the rename and must not refuse
// it: held by a second dependency, by another ticket a pattern still matches, and by
// the new name itself.
func TestRenameRefusesATicketAnotherOneWaitsOn(t *testing.T) {
	// The waiting ticket's own id is no match for the pattern below: a ticket whose
	// depends-on resolves to itself is refused by the gate for that reason alone,
	// and this test is about the wait, not about that.
	const dep, waiting = "dep-one-1a4b3c4d", "wait-two-2b2b2b2b"

	t.Run("a ticket waiting on the id", func(t *testing.T) {
		cfg, repo := renameFixtures(t)

		held := writeTask(t, cfg.Mailbox.Active, task.Header{ID: waiting, Agent: "coder", DependsOn: []string{dep}}, "# waits\n")
		path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: dep, Agent: "coder"}, "# the work\n")
		before := ticketBytes(t, path)

		// The wait is real before the rename is even tried, which is what the
		// refusal is protecting.
		if unmet, err := dependencyGate(cfg, held); err != nil || len(unmet) != 1 || unmet[0] != dep {
			t.Fatalf("dependencyGate(%s) = %v, %v; want the one unmet dependency %s", waiting, unmet, err, dep)
		}

		_, err := renameTask(cfg, dep, "dep-renamed")
		if err == nil {
			t.Fatal("a rename that would release a waiting ticket went ahead")
		}
		for _, want := range []string{waiting, dep, "depends-on"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q should name %q - the waiter, the waited-on, and what to edit", err, want)
			}
		}

		if got := ticketBytes(t, path); got != before {
			t.Errorf("the waited-on ticket changed:\n%s\nwant\n%s", got, before)
		}
		assertStillThere(t, held, "the waiting ticket")
		if unmet, err := dependencyGate(cfg, held); err != nil || len(unmet) != 1 || unmet[0] != dep {
			t.Errorf("dependencyGate after the refusal = %v, %v; the wait should be exactly as it was", unmet, err)
		}
		assertGone(t, filepath.Join(cfg.Mailbox.Blocked, "dep-renamed-1a4b3c4d"+task.MarkdownSuffix), "a ticket the refusal made")
		if b := branchOut(t, repo, "dep-renamed-1a4b3c4d"); b != "" {
			t.Errorf("branch dep-renamed-1a4b3c4d appeared: %q", b)
		}
	})

	// A draft waits too, and its wait becomes real the moment somebody approves it,
	// so the same guard covers it. What the refusal cannot say about it is that the
	// watcher would start the work: a draft is not claimable until it is undrafted,
	// and a message saying the watcher was about to run a draft is describing a state
	// that does not exist yet. So each waiter is named with its state, and the reason
	// covers both of them.
	t.Run("a draft that waits on the id is named as a draft", func(t *testing.T) {
		cfg, _ := renameFixtures(t)

		held := filepath.Join(cfg.Mailbox.Blocked, waiting+task.MarkdownSuffix+task.DraftSuffix)
		data, err := task.Encode(task.Header{ID: waiting, Agent: "coder", DependsOn: []string{dep}}, []byte("# waits\n"))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(held, data, 0o644); err != nil {
			t.Fatal(err)
		}
		heldBefore := ticketBytes(t, held)
		path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: dep, Agent: "coder"}, "# the work\n")
		before := ticketBytes(t, path)

		if task.Plain(filepath.Base(held), cfg.Mailbox.TaskExt) {
			t.Fatalf("%s is not a draft, which is the whole point of the subtest", held)
		}
		if unmet, err := dependencyGate(cfg, held); err != nil || len(unmet) != 1 || unmet[0] != dep {
			t.Fatalf("dependencyGate(%s) = %v, %v; want the one unmet dependency %s", waiting, unmet, err, dep)
		}

		_, err = renameTask(cfg, dep, "dep-renamed")
		if err == nil {
			t.Fatal("a rename that would end a draft's wait went ahead")
		}
		for _, want := range []string{waiting, dep, "draft", "depends-on"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q should name %q - the waiter, the waited-on, that the waiter is a draft, and what to edit", err, want)
			}
		}
		// The draft is not work, so nothing here says the watcher could start it.
		if strings.Contains(err.Error(), "the watcher could start") {
			t.Errorf("error %q says the watcher would start a draft:\n%s", err, err)
		}

		if got := ticketBytes(t, path); got != before {
			t.Errorf("the waited-on ticket changed:\n%s\nwant\n%s", got, before)
		}
		assertStillThere(t, held, "the waiting draft")
		if got := ticketBytes(t, held); got != heldBefore {
			t.Errorf("the waiting draft changed:\n%s\nwant\n%s", got, heldBefore)
		}
		if task.Plain(filepath.Base(held), cfg.Mailbox.TaskExt) {
			t.Errorf("%s is no longer a draft", held)
		}
		assertGone(t, filepath.Join(cfg.Mailbox.Blocked, "dep-renamed-1a4b3c4d"+task.MarkdownSuffix), "a ticket the refusal made")
	})

	// The wait is a ticket's whole unmet set, not one line of its frontmatter, so a
	// ticket with something else still unfinished keeps waiting and has nothing to do
	// with this rename. Refusing that would turn away an ordinary rename - a ticket
	// that builds on two others, one of them renamed - for a release that never
	// happens, and the refusal would name a hazard that is not there.
	t.Run("a second unfinished dependency does not refuse", func(t *testing.T) {
		cfg, _ := renameFixtures(t)
		const other = "held-by-9f8e7d6c"

		held := writeTask(t, cfg.Mailbox.Active, task.Header{ID: waiting, Agent: "coder", DependsOn: []string{dep, other}}, "# waits\n")
		path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: dep, Agent: "coder"}, "# the work\n")
		writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: other, Agent: "coder"}, "# the other work\n")

		if unmet, err := dependencyGate(cfg, held); err != nil || len(unmet) != 2 {
			t.Fatalf("dependencyGate(%s) = %v, %v; want %s and %s both unmet", waiting, unmet, err, dep, other)
		}

		to, err := renameTask(cfg, dep, "dep-renamed")
		if err != nil {
			t.Fatalf("a rename that leaves the ticket held by another dependency was refused: %v", err)
		}
		assertGone(t, path, "the ticket under its old name")
		assertStillThere(t, to, "the renamed ticket")

		// Still waiting, on the dependency this rename never touched: the reference
		// naming the retired id now names nothing and holds on no one, which is the
		// whole reason the guard exists, and it is not the whole of this ticket's wait.
		if unmet, err := dependencyGate(cfg, held); err != nil || len(unmet) != 1 || unmet[0] != other {
			t.Errorf("dependencyGate after the rename = %v, %v; want the wait still held by %s", unmet, err, other)
		}
	})

	// The same answer for a pattern with more than one match: rename one of the two
	// tickets dep-* points at and the pattern still points at the other, so the wait
	// goes on. A reference judged on its own cannot see the second ticket - it asks
	// about a mailbox holding the one renamed file - which is how a per-reference
	// guard came to refuse this rename.
	t.Run("a pattern with another ticket behind it does not refuse", func(t *testing.T) {
		cfg, _ := renameFixtures(t)
		const sibling = "dep-second-7d7d7d7d"

		held := writeTask(t, cfg.Mailbox.Active, task.Header{ID: waiting, Agent: "coder", DependsOn: []string{"dep-*"}}, "# waits\n")
		path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: dep, Agent: "coder"}, "# the work\n")
		writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: sibling, Agent: "coder"}, "# more of the same\n")

		if unmet, err := dependencyGate(cfg, held); err != nil || len(unmet) != 2 {
			t.Fatalf("dependencyGate(%s) = %v, %v; want %s and %s both unmet", waiting, unmet, err, dep, sibling)
		}

		// The new name is out of the pattern's reach, so the renamed ticket no longer
		// holds; the sibling does, and that is enough to hold the ticket.
		to, err := renameTask(cfg, dep, "unrelated-x")
		if err != nil {
			t.Fatalf("a rename leaving the pattern another ticket to match was refused: %v", err)
		}
		assertGone(t, path, "the ticket under its old name")
		assertStillThere(t, to, "the renamed ticket")

		if unmet, err := dependencyGate(cfg, held); err != nil || len(unmet) != 1 || unmet[0] != sibling {
			t.Errorf("dependencyGate after the rename = %v, %v; want the wait still held by %s", unmet, err, sibling)
		}
	})

	// And the direction that only ever adds a wait: a reference reaching the ticket
	// only once it is renamed, because the new name is what its pattern was after.
	// Nothing is released, so nothing refuses, and the ticket holds on by the new id.
	t.Run("a reference that first matches the new name does not refuse", func(t *testing.T) {
		cfg, _ := renameFixtures(t)

		held := writeTask(t, cfg.Mailbox.Active, task.Header{ID: waiting, Agent: "coder", DependsOn: []string{dep, "fix-*"}}, "# waits\n")
		path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: dep, Agent: "coder"}, "# the work\n")

		if unmet, err := dependencyGate(cfg, held); err != nil || len(unmet) != 1 || unmet[0] != dep {
			t.Fatalf("dependencyGate(%s) = %v, %v; want only %s unmet - fix-* matches nothing yet", waiting, unmet, err, dep)
		}

		to, err := renameTask(cfg, dep, "fix-renamed")
		if err != nil {
			t.Fatalf("a rename that only lengthens a wait was refused: %v", err)
		}
		assertGone(t, path, "the ticket under its old name")
		assertStillThere(t, held, "the waiting ticket")
		if unmet, err := dependencyGate(cfg, held); err != nil || len(unmet) != 1 || unmet[0] != "fix-renamed-1a4b3c4d" {
			t.Errorf("dependencyGate after the rename = %v, %v; want the wait held by the renamed ticket at %s", unmet, err, to)
		}
	})

	// A pattern is a reference too, and a pattern that still matches the renamed
	// ticket still holds it. Refusing that would turn away the ordinary case - a
	// family of fix- tickets, one of them renamed - for a hazard that is not there.
	t.Run("a pattern that still matches renames", func(t *testing.T) {
		cfg, _ := renameFixtures(t)

		held := writeTask(t, cfg.Mailbox.Active, task.Header{ID: waiting, Agent: "coder", DependsOn: []string{"dep-*"}}, "# waits\n")
		path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: dep, Agent: "coder"}, "# the work\n")

		to, err := renameTask(cfg, dep, "dep-renamed")
		if err != nil {
			t.Fatalf("renameTask: %v", err)
		}
		if want := filepath.Join(cfg.Mailbox.Blocked, "dep-renamed-1a4b3c4d.md"); to != want {
			t.Errorf("renameTask returned %q, want %q", to, want)
		}
		assertGone(t, path, "the ticket under its old name")
		assertStillThere(t, held, "the waiting ticket")
		// Still held, by the same ticket under its new name.
		if unmet, err := dependencyGate(cfg, held); err != nil || len(unmet) != 1 || unmet[0] != "dep-renamed-1a4b3c4d" {
			t.Errorf("dependencyGate = %v, %v; want the wait held by the renamed ticket", unmet, err)
		}
	})

	// A finished ticket's depends-on is a line of history, not a gate: nothing will
	// claim that ticket again, so its reference changing meaning changes nothing the
	// mailbox does.
	t.Run("a finished ticket's depends-on does not refuse", func(t *testing.T) {
		cfg, _ := renameFixtures(t)

		done := writeTask(t, cfg.Mailbox.Complete, task.Header{ID: waiting, Agent: "coder", DependsOn: []string{dep}}, "# shipped\n")
		path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: dep, Agent: "coder"}, "# the work\n")

		if _, err := renameTask(cfg, dep, "dep-renamed"); err != nil {
			t.Fatalf("a finished ticket's depends-on refused the rename: %v", err)
		}
		assertStillThere(t, done, "the finished ticket")
		if got := ticketBytes(t, done); !strings.Contains(got, dep) {
			t.Errorf("the finished ticket should still name the id it waited on:\n%s", got)
		}
		assertGone(t, path, "the ticket under its old name")
	})

	// A reference naming somebody else is nobody's business here.
	t.Run("an unrelated reference does not refuse", func(t *testing.T) {
		cfg, _ := renameFixtures(t)

		held := writeTask(t, cfg.Mailbox.Active, task.Header{ID: waiting, Agent: "coder", DependsOn: []string{"someone-else-9999ffff"}}, "# waits\n")
		writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: dep, Agent: "coder"}, "# the work\n")

		if _, err := renameTask(cfg, dep, "dep-renamed"); err != nil {
			t.Fatalf("renameTask: %v", err)
		}
		assertStillThere(t, held, "the waiting ticket")
	})
}

// TestRenameRefusesANameThatWouldCloseADependsOnLoop is the other direction a rename
// reaches past its own file: a depends-on reference is a pattern resolved at every
// look, so minting a name changes what every pattern in the mailbox can find. A new
// name can land inside one held by a ticket the renamed ticket waits on, and the loop
// that closes there is one the mailbox never lets run - dependencyGate refuses a
// ticket that depends on itself or on a cycle, so each ticket in it stops being
// claimable, status shows them waiting on each other, and nothing in either file says
// why. That is worse than the wait that ends, because nothing recovers on its own,
// and a command looking at one file is exactly the thing that does it by accident.
//
// The guard walks the graph the mailbox would hold afterwards, from the new id, and a
// loop that is already in the graph is left alone: those tickets are unclaimable
// whichever name this one carries, and a rename that did not close the loop is not
// the one to refuse.
func TestRenameRefusesANameThatWouldCloseADependsOnLoop(t *testing.T) {
	// A rename whose new name falls inside a pattern held by one of its own
	// dependencies: the two tickets end up waiting on each other, and neither is ever
	// claimable again.
	t.Run("a name a dependency's own pattern reaches", func(t *testing.T) {
		cfg, repo := renameFixtures(t)
		const xa, za, other = "xa-11111111", "za-22222222", "other-3c3c3c3c"

		waitsOnX := writeTask(t, cfg.Mailbox.Active, task.Header{ID: xa, Agent: "coder", DependsOn: []string{"p-*"}}, "# xa\n")
		path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: za, Agent: "coder", DependsOn: []string{xa, other}}, "# za\n")
		writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: other, Agent: "coder"}, "# other\n")
		before := ticketBytes(t, path)

		// Neither ticket is refused today: p-* matches nothing yet, so xa waits on
		// nothing and za waits on two unfinished tickets.
		if unmet, err := dependencyGate(cfg, waitsOnX); err != nil || len(unmet) != 0 {
			t.Fatalf("dependencyGate(%s) = %v, %v; want claimable, p-* matching nothing yet", xa, unmet, err)
		}

		_, err := renameTask(cfg, za, "p-zed")
		if err == nil {
			t.Fatal("a rename that closed a depends-on loop went ahead")
		}
		for _, want := range []string{za, "p-zed-22222222", xa, "loop"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q should name %q - the two ids and the loop they close", err, want)
			}
		}

		// Nothing moved, so nothing is unclaimable: the refusal has to leave the two
		// tickets exactly as claimable as they were.
		if got := ticketBytes(t, path); got != before {
			t.Errorf("the renamed ticket changed:\n%s\nwant\n%s", got, before)
		}
		assertStillThere(t, path, "the ticket under its old name")
		assertGone(t, filepath.Join(cfg.Mailbox.Blocked, "p-zed-22222222"+task.MarkdownSuffix), "a ticket the refusal made")
		if b := branchOut(t, repo, "p-zed-22222222"); b != "" {
			t.Errorf("branch p-zed-22222222 appeared: %q", b)
		}
		if _, err := dependencyGate(cfg, waitsOnX); err != nil {
			t.Errorf("dependencyGate(%s) after the refusal: %v - nothing should be in a loop", xa, err)
		}
		if unmet, err := dependencyGate(cfg, path); err != nil || len(unmet) != 2 {
			t.Errorf("dependencyGate(%s) after the refusal = %v, %v; want the two dependencies it had", za, unmet, err)
		}
	})

	// The same loop one ticket long: a pattern that reaches the ticket's own new name,
	// so it ends up waiting on itself. The gate's own words for that are the ones the
	// refusal carries.
	t.Run("a name its own pattern reaches", func(t *testing.T) {
		cfg, _ := renameFixtures(t)
		const id = "zz-1a1a1a1a"

		path := writeTask(t, cfg.Mailbox.Active, task.Header{ID: id, Agent: "coder", DependsOn: []string{"zx-*"}}, "# zz\n")
		before := ticketBytes(t, path)

		_, err := renameTask(cfg, id, "zx")
		if err == nil {
			t.Fatal("a rename that would make a ticket depend on itself went ahead")
		}
		if want := "depends on itself"; !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should say %q the way the gate does", err, want)
		}
		if got := ticketBytes(t, path); got != before {
			t.Errorf("the ticket changed:\n%s\nwant\n%s", got, before)
		}
		if _, err := dependencyGate(cfg, path); err != nil {
			t.Errorf("the refused ticket should still be claimable: %v", err)
		}
	})

	// A pattern that picks up the new name with nothing behind it is the harmless
	// direction: one more ticket waiting, nobody stuck. Refusing it would turn away an
	// ordinary rename for a hazard that is only ever a longer wait.
	t.Run("a name that only adds a waiter does not refuse", func(t *testing.T) {
		cfg, _ := renameFixtures(t)
		const dep, waiting = "dep-one-1a4b3c4d", "wait-two-2b2b2b2b"

		held := writeTask(t, cfg.Mailbox.Active, task.Header{ID: waiting, Agent: "coder", DependsOn: []string{"new-*"}}, "# waits\n")
		path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: dep, Agent: "coder", DependsOn: []string{"someone-else-9999ffff"}}, "# the work\n")

		to, err := renameTask(cfg, dep, "new-name")
		if err != nil {
			t.Fatalf("a rename that only lengthened a wait was refused: %v", err)
		}
		assertGone(t, path, "the ticket under its old name")
		assertStillThere(t, to, "the renamed ticket")
		if unmet, err := dependencyGate(cfg, held); err != nil || len(unmet) != 1 || unmet[0] != "new-name-1a4b3c4d" {
			t.Errorf("dependencyGate after the rename = %v, %v; want the wait held by the renamed ticket", unmet, err)
		}
	})

	// And the one case that gets through by design: the loop is in the graph before the
	// rename, so this rename closes nothing, and refusing would blame it for somebody
	// else's frontmatter. What a rename does to a loop it did not close is what it does
	// to any reference: the line naming the retired id names nothing afterwards, so the
	// loop goes away and what is left is an ordinary wait.
	t.Run("a loop that is already there does not refuse", func(t *testing.T) {
		cfg, _ := renameFixtures(t)
		const a, b, e = "loop-a-11111111", "loop-b-22222222", "aside-33333333"

		path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: a, Agent: "coder", DependsOn: []string{b}}, "# a\n")
		waits := writeTask(t, cfg.Mailbox.Active, task.Header{ID: b, Agent: "coder", DependsOn: []string{a, e}}, "# b\n")
		writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: e, Agent: "coder"}, "# e\n")

		// The loop is there before the rename, which is the whole reason the rename is
		// allowed: b already holds a and something else besides, so nothing is released
		// either.
		if loop := dependencyLoop(cfg, a); loop == nil {
			t.Fatalf("dependencyLoop(%s) = nil; the fixture is meant to be in a loop already", a)
		}

		to, err := renameTask(cfg, a, "a-renamed")
		if err != nil {
			t.Fatalf("a rename that closed no loop was refused: %v", err)
		}
		assertGone(t, path, "the ticket under its old name")
		if header, _ := readTicketFile(t, to); header.ID != "a-renamed-11111111" {
			t.Errorf("frontmatter id = %q, want a-renamed-11111111", header.ID)
		}
		// What the rename does to the loop is what a rename does to any reference: b's
		// line naming the retired id now names nothing, so the loop is gone and what is
		// left of b's wait is the dependency this rename never touched. Not the rename's
		// doing that it was a loop, and not its doing that it stopped being one.
		if loop := dependencyLoop(cfg, "a-renamed-11111111"); loop != nil {
			t.Errorf("dependencyLoop after the rename = %v; b's reference to the retired id should name nothing", loop)
		}
		if unmet, err := dependencyGate(cfg, waits); err != nil || len(unmet) != 1 || unmet[0] != e {
			t.Errorf("dependencyGate(%s) after the rename = %v, %v; want the wait held by %s alone", b, unmet, err, e)
		}
		assertStillThere(t, waits, "the ticket on the other side of it")
	})
}

// TestRenameRefusesAWorktreeDirectoryInTheWay is the trap in `git worktree move`:
// given a destination that is already a directory, it moves the tree *inside* it,
// the way mv does, and leaves git's registration pointing at a path nobody would
// guess. The rename checks the ground it means to move onto before it starts, and
// refuses there - with the branch, which it renames first, still named what it was.
func TestRenameRefusesAWorktreeDirectoryInTheWay(t *testing.T) {
	cfg, repo := renameFixtures(t)
	const oldID = "in-the-way-1a4b3c4d"

	path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: oldID, Agent: "coder"}, "# the work\n")
	before := ticketBytes(t, path)
	worktree, _ := ranTheWork(t, cfg, oldID)

	// Something standing where the tree would go: stale leftovers from a rename
	// that went wrong, a directory someone made to look at the name. Empty and
	// plain, which is exactly what git would step into.
	blocker := filepath.Join(filepath.Dir(worktree), "moved-once-1a4b3c4d")
	if err := os.MkdirAll(blocker, 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := renameTask(cfg, oldID, "moved-once"); err == nil {
		t.Fatal("the rename moved a worktree into a directory that was already there")
	} else if !strings.Contains(err.Error(), blocker) {
		t.Errorf("error %q should name the directory in the way", err)
	}

	assertStillThere(t, path, "the ticket")
	if got := ticketBytes(t, path); got != before {
		t.Errorf("the ticket's frontmatter changed:\n%s\nwant\n%s", got, before)
	}
	if !isDir(worktree) {
		t.Errorf("the worktree at %s is gone", worktree)
	}
	if _, err := os.Stat(filepath.Join(blocker, oldID)); err == nil {
		t.Errorf("the tree was moved inside %s after all", blocker)
	}
	if b := branchOut(t, repo, oldID); b == "" {
		t.Error("the branch was renamed by a rename that refused")
	}
	if b := branchOut(t, repo, "moved-once-1a4b3c4d"); b != "" {
		t.Errorf("branch moved-once-1a4b3c4d is there: %q", b)
	}
}

// TestRenameRefusesABranchInTheWay is the third destination a rename writes into,
// asked where the other two are asked: `git branch -m` needs the new id to be free
// ground, and a branch standing there - left by a run, or by a rename that failed
// after its first step - would otherwise be met at the first step, with git's
// sentence standing in for this command's and a leftover looking like a git problem.
//
// A branch is only asked about when there is a branch to move, which is the asymmetry
// this test pins as well as the refusal: a ticket with no branch of its own renames
// onto a name a branch happens to hold, because nothing is renamed onto it and
// somebody else's ref is none of this command's business. The next run of that ticket
// is then cut on the branch it found, which is what any ticket whose branch already
// exists gets - worktreeFor asks git the same question and checks the branch out.
func TestRenameRefusesABranchInTheWay(t *testing.T) {
	t.Run("the branch has somewhere else to go", func(t *testing.T) {
		cfg, repo := renameFixtures(t)
		const oldID, newID = "clash-one-1a4b3c4d", "clash-two-1a4b3c4d"

		path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: oldID, Agent: "coder"}, "# the work\n")
		before := ticketBytes(t, path)
		worktree, commit := ranTheWork(t, cfg, oldID)

		// The name the branch would be renamed onto belongs to another branch.
		if _, err := git(repo, "branch", newID, "main"); err != nil {
			t.Fatal(err)
		}
		leftover, err := git(repo, "rev-parse", newID)
		if err != nil {
			t.Fatal(err)
		}

		// The refusal is this command's, naming the ref it found: were the ground not
		// checked first, git would answer instead, and its sentence about a branch
		// rename that failed mid-operation is a worse guide than a refusal that came
		// before anything was written.
		if _, err := renameTask(cfg, oldID, "clash-two"); err == nil {
			t.Fatal("the rename moved a branch onto a name a branch already had")
		} else if !strings.Contains(err.Error(), newID) || !strings.Contains(err.Error(), "nowhere to be renamed") {
			t.Errorf("error %q should name the branch in the way and say what it blocks", err)
		} else if strings.Contains(err.Error(), "git branch") {
			t.Errorf("error %q is git's, so the branch name was discovered at the step rather than refused before it", err)
		}

		assertStillThere(t, path, "the ticket")
		if got := ticketBytes(t, path); got != before {
			t.Errorf("the ticket's frontmatter changed:\n%s\nwant\n%s", got, before)
		}
		if b := branchOut(t, repo, oldID); b == "" {
			t.Error("the branch was renamed by a rename that refused")
		}
		if sha, err := git(repo, "rev-parse", oldID); err != nil || sha != commit {
			t.Errorf("branch %s points at %q (%v), want the commit it came from %s", oldID, sha, err, commit)
		}
		if sha, err := git(repo, "rev-parse", newID); err != nil || sha != leftover {
			t.Errorf("the branch in the way moved: %q (%v), want %s", sha, err, leftover)
		}
		if !isDir(worktree) {
			t.Errorf("the worktree at %s is gone", worktree)
		}
		listing, err := git(repo, "worktree", "list")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(listing, newID) {
			t.Errorf("git worktree list knows a tree named for the new id:\n%s", listing)
		}
	})

	// With no branch to rename there is no destination, so a branch holding the
	// name does not stop the file. Refusing here would turn a rename away over a
	// ref this command never touches.
	t.Run("with no branch of its own it does not refuse", func(t *testing.T) {
		cfg, repo := renameFixtures(t)
		const oldID, newID = "clash-three-1a4b3c4d", "clash-four-1a4b3c4d"

		path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: oldID, Agent: "coder"}, "# the work\n")
		if _, err := git(repo, "branch", newID, "main"); err != nil {
			t.Fatal(err)
		}
		leftover, err := git(repo, "rev-parse", newID)
		if err != nil {
			t.Fatal(err)
		}

		to, err := renameTask(cfg, oldID, "clash-four")
		if err != nil {
			t.Fatalf("renameTask: %v", err)
		}
		if want := filepath.Join(cfg.Mailbox.Blocked, newID+task.MarkdownSuffix); to != want {
			t.Errorf("renameTask returned %q, want %q", to, want)
		}
		assertGone(t, path, "the ticket under its old name")
		if sha, err := git(repo, "rev-parse", newID); err != nil || sha != leftover {
			t.Errorf("somebody else's branch was touched: %q (%v), want %s", sha, err, leftover)
		}
	})
}

// TestRenameRefusesAWorktreeWithNoRepository is the half of git that a config
// cannot answer for: the tree is standing there and docker.workDir is unset, so
// there is no repository to ask for the move. Going ahead would take the ticket to
// a new name and leave the tree named after an id no ticket has - the litter this
// command exists not to leave - and asking git with no directory of its own would
// answer for whatever repository the command happened to be typed in. The same
// refusal task remove gives for the same shape.
func TestRenameRefusesAWorktreeWithNoRepository(t *testing.T) {
	cfg, repo := renameFixtures(t)
	const oldID = "no-repo-1a4b3c4d"

	path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: oldID, Agent: "coder"}, "# the work\n")
	before := ticketBytes(t, path)
	worktree, _ := ranTheWork(t, cfg, oldID)

	// The config loses its repository. Everything of git's is now unanswerable.
	cfg.Docker.WorkDir = ""

	if _, err := renameTask(cfg, oldID, "somewhere-else"); err == nil {
		t.Fatal("a worktree with no repository to move it renamed anyway")
	} else if !strings.Contains(err.Error(), worktree) || !strings.Contains(err.Error(), "docker.workDir is unset") {
		t.Errorf("error %q should name the tree and the config that cannot place it", err)
	}

	assertStillThere(t, path, "the ticket")
	if got := ticketBytes(t, path); got != before {
		t.Errorf("the ticket's frontmatter changed:\n%s\nwant\n%s", got, before)
	}
	if !isDir(worktree) {
		t.Errorf("the worktree at %s is gone", worktree)
	}
	if b := branchOut(t, repo, oldID); b == "" {
		t.Error("the branch was renamed by a rename that refused")
	}
}

// TestRenameLeavesEverythingWhenTheTicketCannotBeWritten is the failure after the
// freeze: the id line will not go into a ticket its owner cannot write to, so
// everything the rename had already done - the branch renamed, the tree moved, the
// file taken out of circulation - goes back. It is also the test that runs the
// freeze's undo, which nothing else reaches: the publish it would otherwise fail at
// has its ground checked before the first write.
func TestRenameLeavesEverythingWhenTheTicketCannotBeWritten(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if os.Geteuid() == 0 {
		t.Skip("root is not refused a file it has no write permission on")
	}
	cfg, repo := renameFixtures(t)
	const oldID = "read-only-1a4b3c4d"

	path := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: oldID, Agent: "coder"}, "# the work\n")
	before := ticketBytes(t, path)
	worktree, _ := ranTheWork(t, cfg, oldID)

	// The obstruction, kept until the test has looked at what it did. The mailbox
	// directory stays writable, so only the write of the id line fails.
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
	})

	if _, err := renameTask(cfg, oldID, "writable-at-last"); err == nil {
		t.Fatal("the id was written into a ticket nobody may write to")
	} else if !strings.Contains(err.Error(), "was not rewritten") {
		t.Errorf("error %q should say the id line is what failed", err)
	}

	assertStillThere(t, path, "the ticket")
	if got := ticketBytes(t, path); got != before {
		t.Errorf("the ticket's frontmatter changed:\n%s\nwant\n%s", got, before)
	}
	assertGone(t, filepath.Join(cfg.Mailbox.Blocked, "writable-at-last-1a4b3c4d.md"), "a ticket the failed rename published")
	assertGone(t, filepath.Join(cfg.Mailbox.Blocked, oldID+task.MarkdownSuffix+task.FrozenSuffix), "a ticket left frozen")

	if b := branchOut(t, repo, oldID); b == "" {
		t.Error("the branch was not put back after the id rewrite failed")
	}
	if b := branchOut(t, repo, "writable-at-last-1a4b3c4d"); b != "" {
		t.Errorf("branch writable-at-last-1a4b3c4d is still renamed: %q", b)
	}
	if !isDir(worktree) {
		t.Errorf("the worktree was left moved and not put back: %s is gone", worktree)
	}
	listing, err := git(repo, "worktree", "list")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(listing, worktree) {
		t.Errorf("git worktree list does not hold the tree's old path %s:\n%s", worktree, listing)
	}
}

// TestSetTaskIDHandsBackWhatItReplaced is the mechanism the id rewrite's undo
// writes from. That undo runs only when the publish fails, and the publish is a
// rename within one directory onto a name already checked empty, so no test can
// reach the race; the hand-back it depends on is reached here, on a file with a
// comment and a key the header struct does not model - the two things a
// re-encode from the old id would quietly drop, which is the frontmatter a failure
// is not supposed to touch.
func TestSetTaskIDHandsBackWhatItReplaced(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "hand-note-4d4d4d4d.md")
	original := "---\nid: hand-note-4d4d4d4d\nagent: coder   # who runs it next\npriority: 2\nlabels: [ui, urgent]\n---\n\n# the work\n\nIt 500s on a blank password.\n"
	if err := os.WriteFile(path, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}

	was, err := setTaskID(path, "renamed-note-4d4d4d4d")
	if err != nil {
		t.Fatalf("setTaskID: %v", err)
	}
	if string(was) != original {
		t.Errorf("setTaskID handed back\n%q\nwant the bytes that were in the file\n%q", string(was), original)
	}

	// The rewrite itself: the id changes, the body does not, and the header comes
	// back through the encoder - which is task send's encoder too, and writes the
	// header the header struct knows and nothing else. That is the normalization
	// taskUsage says a rename does.
	head, body, err := task.Parse(mustRead(t, path))
	if err != nil {
		t.Fatal(err)
	}
	if head.ID != "renamed-note-4d4d4d4d" {
		t.Errorf("frontmatter id = %q, want renamed-note-4d4d4d4d", head.ID)
	}
	if string(body) != "\n# the work\n\nIt 500s on a blank password.\n" {
		t.Errorf("the body changed: %q", string(body))
	}

	// And the undo: the bytes back, and the file is the file that arrived.
	if err := os.WriteFile(path, was, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := ticketBytes(t, path); got != original {
		t.Errorf("putting the bytes back left\n%s\nwant\n%s", got, original)
	}
}

// mustRead is the file's bytes with no ceremony, for an assertion that has
// nothing to say when they cannot be read.
func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

// TestRenameAReferenceThatMatchesNothingOrTwo is the resolver's own answer, said
// the way every task command says it: nothing names where it looked and the near
// miss it could have meant, and more than one lists every id, because a rename
// that picked one silently would rename the wrong ticket.
func TestRenameAReferenceThatMatchesNothingOrTwo(t *testing.T) {
	t.Run("nothing matches", func(t *testing.T) {
		cfg, _ := renameFixtures(t)
		prefix := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: "someone-else-1a4b3c4d", Agent: "coder"}, "# the work\n")

		// A bare prefix of a ticket that is really there: the resolver matches whole
		// ids and patterns, never a prefix, and says so with the pattern that would
		// have found the one this one was meant for.
		if _, err := renameTask(cfg, "someone", "anything"); err == nil {
			t.Fatal("a bare prefix matched a ticket")
		} else {
			for _, want := range []string{"no task matches", "*someone*", "someone-else-1a4b3c4d"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q should say %q", err, want)
				}
			}
		}
		assertStillThere(t, prefix, "the ticket a prefix did not reach")
	})

	t.Run("two match", func(t *testing.T) {
		cfg, _ := renameFixtures(t)
		const one, two = "pick-me-1111aaaa", "pick-me-2222bbbb"
		first := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: one, Agent: "coder"}, "# one\n")
		second := writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: two, Agent: "coder"}, "# two\n")

		_, err := renameTask(cfg, "pick-me*", "chosen")
		if err == nil {
			t.Fatal("a reference matching two tasks renamed one of them")
		}
		for _, id := range []string{one, two} {
			if !strings.Contains(err.Error(), id) {
				t.Errorf("error %q should list %s", err, id)
			}
		}
		assertStillThere(t, first, "the first ticket")
		assertStillThere(t, second, "the second ticket")
		assertGone(t, filepath.Join(cfg.Mailbox.Blocked, "chosen-1111aaaa.md"), "a ticket the refusal made")
	})
}
