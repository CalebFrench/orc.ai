package task

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// A task id is its name plus the uniqueness suffix, as in deploy-1a4b3c4d, and a
// task file is <task id>.md. Suffixes may follow: a task is only eligible when the
// file is plainly <task id>.md, because .draft means a person is still writing it,
// .frozen means its contents are being edited, .wip means an agent is running it,
// and .log is a run's output rather than a task.
//
// .frozen and .wip are mutually exclusive. A file is either being written or being
// worked, never both, so the name alone answers "can I act on this" either way.
//
// A run id is something else again: one per agent attempt, unrelated to the file's
// name, recorded in the header's run field.
const (
	MarkdownSuffix = ".md"
	DraftSuffix    = ".draft"
	FrozenSuffix   = ".frozen"
	WIPSuffix      = ".wip"
	LogSuffix      = ".log"
)

// The task directories themselves come from config (mailbox.blocked,
// .active, .complete) and are not related to each other by path.

// uniqueSuffix matches the random part that makes a generated task id unique.
var uniqueSuffix = regexp.MustCompile(`-[0-9a-f]{8}$`)

// runPart matches the run id a name in progress carries between the task id and
// .md. Run ids are 12 random hex characters, so one run id is unique for good and
// no counter is needed: history entries, log filenames, container labels and the
// heading over each set of results all hold the same string.
var runPart = regexp.MustCompile(`\.[0-9a-f]{12}$`)

// ValidRunID reports whether s could be a run id. Anything else is a typo or a
// stale copy, and there is no point building a filename out of it to look up.
func ValidRunID(s string) bool { return runID.MatchString(s) }

var runID = regexp.MustCompile(`^[0-9a-f]{12}$`)

// NewRunID returns a fresh run id.
func NewRunID() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// RunFromName is the run id a filename carries, or "" when the name has none,
// which is every file with no run behind it. A frozen file being claimed already
// carries the id it is about to run under, so one listing pattern finds a run in
// either name. It reads the name only; nothing is opened.
func RunFromName(path string) string {
	base := filepath.Base(path)
	base = strings.TrimSuffix(base, FrozenSuffix)
	base = strings.TrimSuffix(base, WIPSuffix)
	base = strings.TrimSuffix(base, MarkdownSuffix)

	run := runPart.FindString(base)
	if run == "" {
		return ""
	}
	return run[1:] // drop the leading dot
}

// Slug makes a name usable in a filename: no path characters, no whitespace.
// Case and punctuation are left alone.
func Slug(name string) (string, error) {
	if strings.ContainsAny(name, `/\`) {
		return "", fmt.Errorf("name %q must not contain a path separator", name)
	}
	s := strings.Trim(strings.Join(strings.Fields(name), "-"), "-.")
	if s == "" {
		return "", fmt.Errorf("name %q has nothing to build a filename from", name)
	}
	return s, nil
}

// Stem is the task id a filename stands for - name and uniqueness suffix both -
// with .md, any state suffix, and any run id removed, so that <task id>.md,
// .md.draft, .md.wip, .md.log and the in progress <task id>.<run id>.md.wip all
// give <task id>.
func Stem(path string) string {
	base := filepath.Base(path)
	base = strings.TrimSuffix(base, DraftSuffix)
	base = strings.TrimSuffix(base, FrozenSuffix)
	base = strings.TrimSuffix(base, WIPSuffix)
	base = strings.TrimSuffix(base, LogSuffix)
	base = strings.TrimSuffix(base, MarkdownSuffix)
	return strings.TrimSuffix(base, runPart.FindString(base))
}

// Resolve finds the file in dir that ref points at. A ref matches the whole
// task id, or the task name - the task id without its uniqueness suffix - when
// only one file there shares that name. It does not look in subdirectories.
//
// Frozen files are invisible: that name means someone is mid-edit, so it is not
// yet a task anyone may pick up, and offering it would hand a caller a file that
// is about to change name.
func Resolve(dir, ref string) (string, error) {
	// Reject paths before Stem, which would silently take the basename, then match
	// on the slug so "login crash" finds login-crash-<hex>.
	if strings.ContainsAny(ref, `/\`) {
		return "", fmt.Errorf("no task matches %q: not a task name", ref)
	}
	want, err := Slug(Stem(ref))
	if err != nil {
		return "", fmt.Errorf("no task matches %q: %w", ref, err)
	}
	if want == "" {
		return "", fmt.Errorf("no task matches %q", ref)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("%s: %w", dir, err)
	}

	var exact, byName []string
	for _, entry := range entries {
		if entry.IsDir() || strings.HasSuffix(entry.Name(), FrozenSuffix) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		stem := Stem(entry.Name())

		switch {
		case stem == want:
			exact = append(exact, path)
		case uniqueSuffix.MatchString(stem) && strings.TrimSuffix(stem, uniqueSuffix.FindString(stem)) == want:
			byName = append(byName, path)
		}
	}

	for _, matches := range [][]string{exact, byName} {
		switch len(matches) {
		case 1:
			return matches[0], nil
		case 0:
		default:
			return "", fmt.Errorf("%q is ambiguous:\n  %s", ref, strings.Join(matches, "\n  "))
		}
	}
	return "", fmt.Errorf("no task in %s matches %q", dir, ref)
}
