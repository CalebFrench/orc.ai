package task

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// slugNames is what a refusal says when a name carries a character outside the
// set: the character, and the set itself, so the answer is to type a proper
// name rather than to guess what was changed.
func slugNames(r rune) string {
	return fmt.Sprintf("has %q: a task name may contain only [a-zA-Z0-9_-]", r)
}

// Slug checks the name a person typed rather than rewriting it: the whole name
// must be [a-zA-Z0-9_-], and the refusal names the first character that is not.
func TestSlug(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    string
		wantErr string // "" means the name is accepted unchanged
	}{
		{name: "a good name", in: "login-crash_01", want: "login-crash_01"},
		{name: "uppercase is fine as typed", in: "Keep_Me-ASis", want: "Keep_Me-ASis"},
		{name: "a leading dash is the caller's to fix, not ours", in: "-leading", want: "-leading"},
		{name: "a space", in: "login crash", wantErr: slugNames(' ')},
		{name: "an apostrophe", in: `one-agent's-run`, wantErr: slugNames('\'')},
		{name: "a colon", in: "a:b", wantErr: slugNames(':')},
		{name: "a comma", in: "fix,me", wantErr: slugNames(',')},
		{name: "a run of dots", in: "..", wantErr: slugNames('.')},
		{name: "a tab", in: "login\tcrash", wantErr: slugNames('\t')},
		{name: "unicode", in: "login\u00e4scher", wantErr: slugNames('ä')},
		{name: "a path separator", in: "bad/name", wantErr: slugNames('/')},
		{name: "a backslash", in: `back\slash`, wantErr: slugNames('\\')},
		{name: "an empty name", in: "", wantErr: "has nothing to build a filename from"},
		// Nothing but - and _ carries no alphanumerics, and would mint a file
		// that starts with a dash and no id anyone can type back.
		{name: "a lone dash", in: "-", wantErr: "has nothing to build a filename from"},
		{name: "a run of dashes", in: "--", wantErr: "has nothing to build a filename from"},
		{name: "a lone underscore", in: "_", wantErr: "has nothing to build a filename from"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Slug(tt.in)
			switch {
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("Slug(%q) = %q, %v; want an error containing %q", tt.in, got, err, tt.wantErr)
				}
			case err != nil:
				t.Errorf("Slug(%q): unexpected error: %v", tt.in, err)
			case got != tt.want:
				t.Errorf("Slug(%q) = %q, want %q, rewritten", tt.in, got, tt.want)
			}
		})
	}
}

var mdExt = []string{".md"}
var mdAndTask = []string{".md", ".task"}

func TestStem(t *testing.T) {
	tests := []struct {
		in   string
		exts []string
		want string
	}{
		{"login-crash-a3f19c2b.md", mdExt, "login-crash-a3f19c2b"},
		{"login-crash-a3f19c2b.md.draft", mdExt, "login-crash-a3f19c2b"},
		{"login-crash-a3f19c2b.md.wip", mdExt, "login-crash-a3f19c2b"},
		{"login-crash-a3f19c2b.md.frozen", mdExt, "login-crash-a3f19c2b"},
		{"login-crash-a3f19c2b.md.log", mdExt, "login-crash-a3f19c2b"},
		{filepath.Join("tickets", "blocked", "t-1.md.draft"), mdExt, "t-1"},
		{"no-suffix", mdExt, "no-suffix"},
		{"build-1ae4cd69.task", mdAndTask, "build-1ae4cd69"},
		{"build-1ae4cd69.9f2c1a7b3d4e.task.wip", mdAndTask, "build-1ae4cd69"},
	}

	for _, tt := range tests {
		if got := Stem(tt.in, tt.exts); got != tt.want {
			t.Errorf("Stem(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// A task file is one whose name, once the state suffixes are off it, ends in an
// accepted extension - everything else in the mailbox is somebody else's file and
// has to stay untouched.
func TestIsTask(t *testing.T) {
	for _, tt := range []struct {
		name string
		exts []string
		want bool
	}{
		{"deploy-1ae4cd69.md", mdExt, true},
		{"deploy-1ae4cd69.md.draft", mdExt, true},
		{"deploy-1ae4cd69.md.wip", mdExt, true},
		{"deploy-1ae4cd69.md.frozen", mdExt, true},
		{"deploy-1ae4cd69.md.log", mdExt, true},
		{"deploy-1ae4cd69.a1b2c3d4e5f6.md.wip", mdExt, true}, // run id in flight

		// Foreign files that used to get claimed because nothing rejected them.
		{"notes.txt", mdExt, false},
		{"README", mdExt, false},
		{".orc.lock", mdExt, false},

		// An editor's own files: after the state suffixes the names do not end in
		// an accepted extension.
		{"#deploy.md#", mdExt, false},
		{"deploy.md.swp", mdExt, false},

		// A name that is nothing but the extension is not a task.
		{".md", mdExt, false},

		// Matching is case-insensitive.
		{"DEPLOY-1AE4CD69.MD.DRAFT", mdExt, true},

		// A second extension, once configured, is a task file too.
		{"build-1ae4cd69.task", mdAndTask, true},
		{"build-1ae4cd69.task.wip", mdAndTask, true},
		{"build-1ae4cd69.task", mdExt, false}, // ...but not with the default list
	} {
		if got := IsTask(tt.name, tt.exts); got != tt.want {
			t.Errorf("IsTask(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// Plain is the claim rule: the task file with nothing on it. The state-suffixed
// shapes are all ours, and IsTask says so, but none of them starts anything.
func TestPlain(t *testing.T) {
	for _, tt := range []struct {
		name string
		exts []string
		want bool
	}{
		{"deploy-1ae4cd69.md", mdExt, true},
		{"build-1ae4cd69.task", mdAndTask, true},
		{"DEPLOY-1AE4CD69.MD", mdExt, true},
		{"deploy-1ae4cd69.md.draft", mdExt, false},
		{"deploy-1ae4cd69.md.wip", mdExt, false},
		{"deploy-1ae4cd69.md.frozen", mdExt, false},
		{"deploy-1ae4cd69.md.log", mdExt, false},
		{"build-1ae4cd69.task.wip", mdAndTask, false},
		{"notes.txt", mdAndTask, false},
		{".orc.lock", mdExt, false},
		{"#deploy.md#", mdExt, false},
		{"deploy.md.swp", mdAndTask, false},
		{".md", mdExt, false},
	} {
		if got := Plain(tt.name, tt.exts); got != tt.want {
			t.Errorf("Plain(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestExtOf(t *testing.T) {
	for _, tt := range []struct {
		name string
		exts []string
		want string
	}{
		{"deploy-1ae4cd69.md.draft", mdExt, ".md"},
		{"deploy-1ae4cd69.a1b2c3d4e5f6.md.wip", mdExt, ".md"},
		{"build-1ae4cd69.task", mdAndTask, ".task"},
		{"notes.txt", mdAndTask, ""},
		{"deploy.md.swp", mdAndTask, ""},
	} {
		if got := ExtOf(tt.name, tt.exts); got != tt.want {
			t.Errorf("ExtOf(%q) = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestResolve(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"login-crash-11111111.md",
		"login-crash-22222222.md",
		"deploy-33333333.md",
		"build-44444444.task",
		"notes.md.draft",
		"notes.txt",
		"deploy.md.swp",
		"parked-55555555.md.frozen",
		"one-agent's-run-66666666.md",
		"...md",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		ref     string
		exts    []string
		want    string // "" means expect an error
		wantErr string
	}{
		{ref: "deploy-33333333", exts: mdExt, want: "deploy-33333333.md"},
		{ref: "deploy", exts: mdExt, want: "deploy-33333333.md"}, // by name
		{ref: "notes", exts: mdExt, want: "notes.md.draft"},      // state suffix included
		{ref: "login-crash-22222222", exts: mdExt, want: "login-crash-22222222.md"},
		// Names are no longer rewritten on lookup: a ref that is not a task name
		// or an id simply matches nothing.
		{ref: "login crash", exts: mdExt, wantErr: "no task"},
		{ref: "login-crash", exts: mdExt, wantErr: "ambiguous"}, // two tasks share the name

		// An id minted before names were checked keeps resolving, by id and by name.
		{ref: "one-agent's-run-66666666", exts: mdExt, want: "one-agent's-run-66666666.md"},
		{ref: `one-agent's-run`, exts: mdExt, want: `one-agent's-run-66666666.md`},
		{ref: "nope", exts: mdExt, wantErr: "no task"},
		{ref: "a/b", exts: mdExt, wantErr: "not a task name"},

		// A ref with nothing but dots cannot name a task: as typed it would
		// match the ...md above, where the id would be ..
		{ref: "..", exts: mdExt, wantErr: "no task"},
		{ref: "...", exts: mdExt, wantErr: "no task"},

		// A second extension, once configured, is findable the same way.
		{ref: "build-44444444", exts: mdAndTask, want: "build-44444444.task"},
		{ref: "build", exts: mdAndTask, want: "build-44444444.task"}, // by name
		{ref: "build", exts: mdExt, wantErr: "no task"},              // not with the default list

		// Foreign files are not tickets, whatever they are called.
		{ref: "notes.txt", exts: mdAndTask, wantErr: "no task"},
		{ref: "deploy.md.swp", exts: mdAndTask, wantErr: "no task"},

		// Frozen files stay invisible, in either extension.
		{ref: "parked-55555555", exts: mdExt, wantErr: "no task"},
	}

	for _, tt := range tests {
		got, err := Resolve(dir, tt.ref, tt.exts)
		switch {
		case tt.wantErr != "":
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("Resolve(%q) = %q, %v; want error containing %q", tt.ref, got, err, tt.wantErr)
			}
		case err != nil:
			t.Errorf("Resolve(%q): unexpected error: %v", tt.ref, err)
		case filepath.Base(got) != tt.want:
			t.Errorf("Resolve(%q) = %q, want %q", tt.ref, got, tt.want)
		}
	}
}

// The run id sits between the task id and .md for as long as a run is in progress,
// and everything about the file's identity has to keep working around it.
func TestStemAndRunFromName(t *testing.T) {
	const id = "deploy-1a4b3c4d"
	const run = "9f2c1a7b3d4e"

	for _, tt := range []struct {
		path string
		exts []string
		stem string
		run  string
	}{
		{id + ".md", mdExt, id, ""},
		{id + ".md.draft", mdExt, id, ""},
		{id + ".md.wip", mdExt, id, ""},
		{id + ".md.log", mdExt, id, ""},
		{id + "." + run + ".md.frozen", mdExt, id, run}, // claimed, not yet running
		{id + "." + run + ".md.wip", mdExt, id, run},
		{id + "." + run + ".md", mdExt, id, run},
		// The run id sits before the extension, so a second extension reads the
		// same.
		{id + ".task", mdAndTask, id, ""},
		{id + "." + run + ".task.wip", mdAndTask, id, run},
	} {
		if got := Stem(tt.path, tt.exts); got != tt.stem {
			t.Errorf("Stem(%q) = %q, want %q", tt.path, got, tt.stem)
		}
		if got := RunFromName(tt.path, tt.exts); got != tt.run {
			t.Errorf("RunFromName(%q) = %q, want %q", tt.path, got, tt.run)
		}
	}

	// Only a dot followed by twelve hex is a run id, so an ordinary name that
	// happens to end in hex characters keeps reading as a task id.
	for _, notRun := range []string{"notes-deadbeefbeef.md", "notes.md", "notes.Xf2c1a7b3d4.md", "notes.deadbeefbeefg.md"} {
		if got := RunFromName(notRun, mdExt); got != "" {
			t.Errorf("RunFromName(%q) = %q, want nothing", notRun, got)
		}
	}
}

func TestNewRunID(t *testing.T) {
	seen := map[string]bool{}

	for range 200 {
		run, err := NewRunID()
		if err != nil {
			t.Fatalf("NewRunID: %v", err)
		}
		if !ValidRunID(run) {
			t.Fatalf("NewRunID = %q, not a valid run id", run)
		}
		if seen[run] {
			t.Fatalf("NewRunID returned %q twice", run)
		}
		seen[run] = true
	}

	// The id goes into filenames and Docker filter strings, so anything else is
	// refused rather than quoted.
	for _, bad := range []string{"", "0123456789a", "0123456789abc", "0123456789AB", "g123456789ab", "../a", "a b", "*"} {
		if ValidRunID(bad) {
			t.Errorf("ValidRunID(%q) = true, want false", bad)
		}
	}
}
