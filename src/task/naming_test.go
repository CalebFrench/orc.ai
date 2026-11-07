package task

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSlug(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"login crash", "login-crash", false},
		{"  login   crash  ", "login-crash", false},
		{"login\tcrash", "login-crash", false},
		{"Fix LDAP/SAML thing", "", true},
		{`back\slash`, "", true},
		{"---", "", true},
		{"...", "", true},
		{"Keep_Me.As-is", "Keep_Me.As-is", false},
	}

	for _, tt := range tests {
		got, err := Slug(tt.in)
		switch {
		case tt.wantErr && err == nil:
			t.Errorf("Slug(%q) = %q, want an error", tt.in, got)
		case !tt.wantErr && err != nil:
			t.Errorf("Slug(%q): unexpected error: %v", tt.in, err)
		case !tt.wantErr && got != tt.want:
			t.Errorf("Slug(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestStem(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"login-crash-a3f19c2b.md", "login-crash-a3f19c2b"},
		{"login-crash-a3f19c2b.md.draft", "login-crash-a3f19c2b"},
		{"login-crash-a3f19c2b.md.wip", "login-crash-a3f19c2b"},
		{"login-crash-a3f19c2b.md.frozen", "login-crash-a3f19c2b"},
		{"login-crash-a3f19c2b.md.log", "login-crash-a3f19c2b"},
		{filepath.Join("tickets", "blocked", "t-1.md.draft"), "t-1"},
		{"no-suffix", "no-suffix"},
	}

	for _, tt := range tests {
		if got := Stem(tt.in); got != tt.want {
			t.Errorf("Stem(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestResolve(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"login-crash-11111111.md",
		"login-crash-22222222.md",
		"deploy-33333333.md",
		"notes.md.draft",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		ref     string
		want    string // "" means expect an error
		wantErr string
	}{
		{ref: "deploy-33333333", want: "deploy-33333333.md"},
		{ref: "deploy", want: "deploy-33333333.md"}, // by name
		{ref: "notes", want: "notes.md.draft"},      // state suffix included
		{ref: "login-crash-22222222", want: "login-crash-22222222.md"},
		{ref: "login crash", wantErr: "ambiguous"}, // two tasks share the name
		{ref: "nope", wantErr: "no task"},
		{ref: "a/b", wantErr: "not a task name"},
	}

	for _, tt := range tests {
		got, err := Resolve(dir, tt.ref)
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

	for _, tt := range []struct{ path, stem, run string }{
		{id + ".md", id, ""},
		{id + ".md.draft", id, ""},
		{id + ".md.wip", id, ""},
		{id + ".md.log", id, ""},
		{id + "." + run + ".md.frozen", id, run}, // claimed, not yet running
		{id + "." + run + ".md.wip", id, run},
		{id + "." + run + ".md", id, run},
	} {
		if got := Stem(tt.path); got != tt.stem {
			t.Errorf("Stem(%q) = %q, want %q", tt.path, got, tt.stem)
		}
		if got := RunFromName(tt.path); got != tt.run {
			t.Errorf("RunFromName(%q) = %q, want %q", tt.path, got, tt.run)
		}
	}

	// Only a dot followed by twelve hex is a run id, so an ordinary name that
	// happens to end in hex characters keeps reading as a task id.
	for _, notRun := range []string{"notes-deadbeefbeef.md", "notes.md", "notes.Xf2c1a7b3d4.md", "notes.deadbeefbeefg.md"} {
		if got := RunFromName(notRun); got != "" {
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
