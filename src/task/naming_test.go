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

// writeTaskFile writes name in dir as a real task file for id: the frontmatter
// the pipeline reads and a body, not a placeholder.
func writeTaskFile(t *testing.T, dir, name, id string) {
	t.Helper()
	data, err := Encode(Header{ID: id, Agent: "human", Priority: 5}, []byte("# "+id+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Resolve matches a ref against the task files of the directories and returns
// every match: a full id, the file's own name, and patterns with * - nothing
// else. One directory of real task files is the ground the table stands on.
func TestResolve(t *testing.T) {
	dir := t.TempDir()
	const (
		longID = "task-names-allow-only-safe-characters-d2e11bf5"
		fixA   = "fix-1a4b3c4d"
		fixB   = "fix-2b5c6d7e"
		deploy = "deploy-33333333"
	)
	for _, f := range []struct{ name, id string }{
		{longID + ".md", longID},
		{fixA + ".md", fixA},
		{fixB + ".md", fixB},
		{deploy + ".md", deploy},
	} {
		writeTaskFile(t, dir, f.name, f.id)
	}
	// Not task files for this mailbox: none of the refs below may reach them.
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		ref     string
		want    []string // task ids, in the order they must come back; "" means an error
		wantErr string
	}{
		{ref: longID, want: []string{longID}},                                  // full id
		{ref: longID + ".md", want: []string{longID}},                          // the file's own name
		{ref: "d2e11bf5", want: nil},                                           // the hex tail, by itself: no implicit suffix match
		{ref: "*d2e11bf5*", want: []string{longID}},                            // hex tail, with the wildcard
		{ref: "task-names*", want: []string{longID}},                           // prefix
		{ref: "*safe-characters*", want: []string{longID}},                     // contains
		{ref: "*allow-only-safe-characters-d2e11bf5*", want: []string{longID}}, // the whole id, wrapped
		{ref: "*", want: []string{deploy, fixA, fixB, longID}},                 // every task, in filename order
		{ref: "fix*", want: []string{fixA, fixB}},                              // two files, one pattern, stable order
		{ref: "*nope*", want: nil},                                             // a pattern that matches nothing
		{ref: "fix?1a4b3c4d", want: nil},                                       // ? is not a wildcard and no name has it
		{ref: "fix[1a]4b3c4d", want: nil},                                      // [ is not a wildcard either
		{ref: "deploy-3333", wantErr: "no task"},                               // a path separator is refused before matching
		{ref: "..", want: nil},                                                 // nothing but dots names no task
	}
	tests[12] = struct {
		ref     string
		want    []string
		wantErr string
	}{ref: "deploy/33333333", wantErr: "path separator"}

	for _, tt := range tests {
		t.Run(tt.ref, func(t *testing.T) {
			got, err := Resolve([]string{dir}, tt.ref, mdExt)
			switch {
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("Resolve(%q) = %v, %v; want error containing %q", tt.ref, ids(got), err, tt.wantErr)
				}
			case err != nil:
				t.Errorf("Resolve(%q): unexpected error: %v", tt.ref, err)
			case !equalIDs(got, tt.want):
				t.Errorf("Resolve(%q) = %v, want %v", tt.ref, ids(got), tt.want)
			}
		})
	}
}

// ids is the match list reduced to task ids, for an error message that names
// what came back rather than a slice of structs.
func ids(ms []Match) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = m.ID
	}
	return out
}

// equalIDs says whether the matches are exactly want, in order, each from the
// directory it was matched in.
func equalIDs(got []Match, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i].ID != want[i] {
			return false
		}
	}
	return true
}

// The directories come back in the order the caller gave them, then by
// filename: the order is what a refusal lists by, so it has to be stable.
func TestResolveOrdersByDirectoryThenFilename(t *testing.T) {
	a := t.TempDir()
	b := t.TempDir()
	for _, f := range []struct{ dir, id string }{
		{a, "zeta-aaaaaaaa"}, {a, "alpha-11111111"},
		{b, "zeta-bbbbbbbb"}, {b, "alpha-22222222"},
	} {
		writeTaskFile(t, f.dir, f.id+".md", f.id)
	}

	got, err := Resolve([]string{a, b}, "*", mdExt)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	want := []string{"alpha-11111111", "zeta-aaaaaaaa", "alpha-22222222", "zeta-bbbbbbbb"}
	for i, m := range got {
		if m.ID != want[i] {
			t.Fatalf("match %d = %s, want %s (order: %v)", i, m.ID, want[i], ids(got))
		}
	}
	for i, m := range got {
		wantDir := a
		if i >= 2 {
			wantDir = b
		}
		if m.Dir != wantDir || filepath.Dir(m.Path) != wantDir {
			t.Errorf("match %d: Dir = %q, want %q", i, m.Dir, wantDir)
		}
	}

	// A directory that is not there contributes no matches and no error: a
	// mailbox can be wiped while a command runs.
	if got, err := Resolve([]string{a, filepath.Join(a, "gone")}, "*", mdExt); err != nil || len(got) != 2 {
		t.Errorf("Resolve with a missing directory = %v, %v; want the two tasks of the one that is there", ids(got), err)
	}
}

// The resolver sees the task a state name belongs to, and the task file itself
// when it is there: a .wip or .frozen name is never a second candidate for the
// id it is the state of, and it matches the same refs as the plain name.
func TestResolveSeesTheTaskFileBehindAStateName(t *testing.T) {
	dir := t.TempDir()
	const id = "deploy-1a4b3c4d"
	const run = "9f2c1a7b3d4e"
	for _, name := range []string{
		id + ".md",
		id + "." + run + ".md.wip",  // in flight beside its task file
		"parked-22222222.md.frozen", // frozen, the only form there is
		"draft-33333333.md.draft",   // a draft is a candidate: send has to find it to refuse it
	} {
		writeTaskFile(t, dir, name, id)
	}

	for _, tt := range []struct {
		ref  string
		want []string
	}{
		{ref: id, want: []string{id}}, // the task file, not the .wip beside it
		{ref: "*" + "1a4b3c4d" + "*", want: []string{id}},
		{ref: "*", want: []string{id, "draft-33333333", "parked-22222222"}},
	} {
		got, err := Resolve([]string{dir}, tt.ref, mdExt)
		if err != nil || !equalIDs(got, tt.want) {
			t.Errorf("Resolve(%q) = %v, %v; want %v", tt.ref, ids(got), err, tt.want)
		}
	}

	// The .wip path is the match's file when the .wip is all there is, which is
	// how watch follows a task whose hex tail it was given while it runs.
	dir2 := t.TempDir()
	writeTaskFile(t, dir2, id+"."+run+".md.wip", id)
	got, err := Resolve([]string{dir2}, "*"+id[8:]+"*", mdExt)
	if err != nil || len(got) != 1 || got[0].ID != id || !strings.HasSuffix(got[0].Path, WIPSuffix) {
		t.Errorf("Resolve on a lone .wip = %v, %v; want the task behind it", ids(got), err)
	}
}

// Suggest is the near miss's second try: the ref wrapped in *, naming at most
// one task, because a suggestion that names several is a question, not an
// answer.
func TestSuggest(t *testing.T) {
	dir := t.TempDir()
	const longID = "task-names-allow-only-safe-characters-d2e11bf5"
	writeTaskFile(t, dir, longID+".md", longID)
	writeTaskFile(t, dir, "fix-1a4b3c4d.md", "fix-1a4b3c4d")
	writeTaskFile(t, dir, "fix-2b5c6d7e.md", "fix-2b5c6d7e")

	if m, pattern, ok := Suggest([]string{dir}, "d2e11bf5", mdExt); !ok || m.ID != longID || pattern != "*d2e11bf5*" {
		t.Errorf("Suggest(d2e11bf5) = %v, %q, %v; want the task with that hex tail and *d2e11bf5*", m, pattern, ok)
	}
	if m, pattern, ok := Suggest([]string{dir}, "task-names", mdExt); !ok || m.ID != longID || pattern != "*task-names*" {
		t.Errorf("Suggest(task-names) = %v, %q, %v; want the task with that name and *task-names*", m, pattern, ok)
	}
	// The extension comes off before the wrapping: the id is what a pattern
	// matches, and the .md is not part of it.
	if m, pattern, ok := Suggest([]string{dir}, "d2e11bf5.md", mdExt); !ok || m.ID != longID || pattern != "*d2e11bf5*" {
		t.Errorf("Suggest(d2e11bf5.md) = %v, %q, %v; want the task behind that filename, wrapped without it", m, pattern, ok)
	}
	for _, ref := range []string{"fix", "*", "nope", "a/b", "fix?"} {
		if m, pattern, ok := Suggest([]string{dir}, ref, mdExt); ok {
			t.Errorf("Suggest(%q) = %v, %q; want no suggestion", ref, m, pattern)
		}
	}
}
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
