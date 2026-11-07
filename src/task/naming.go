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
// task file is <task id>.<ext>, where <ext> is one of a configured list of
// extensions (mailbox.taskExt, default .md). State suffixes may follow: a task is
// only eligible when the file is plainly <task id>.<ext>, because .draft means a
// person is still writing it, .frozen means its contents are being edited, .wip
// means an agent is running it, and .log is a run's output rather than a task.
//
// Eligibility is by extension, not by exclusion: a file the mailbox did not name
// with an accepted extension is nobody else's, and the watcher must not claim it.
// That is what IsTask answers, and the extension list belongs to the caller, so
// the same list drives the watcher, the CLI and Resolve: they all agree about
// what a task file is.
//
// .frozen and .wip are mutually exclusive. A file is either being written or being
// worked, never both, so the name alone answers "can I act on this" either way.
//
// A run id is something else again: one per agent attempt, unrelated to the file's
// name, recorded in the header's run field. In a name in progress it sits between
// the task id and the extension, as in <task id>.<run id>.md.wip.
const (
	MarkdownSuffix = ".md"
	DraftSuffix    = ".draft"
	FrozenSuffix   = ".frozen"
	WIPSuffix      = ".wip"
	LogSuffix      = ".log"
)

// stateSuffixes are the claim states a name can carry on top of the task
// extension; what each one means is in the package comment.
var stateSuffixes = []string{DraftSuffix, FrozenSuffix, WIPSuffix, LogSuffix}

// stripState removes every state suffix a name carries. They never stack, so one
// trim each is the whole of it.
func stripState(base string) string {
	for _, s := range stateSuffixes {
		base = strings.TrimSuffix(base, s)
	}
	return base
}

// Plain reports whether name is a task file with nothing on it: it ends in one
// of the accepted extensions and in no state suffix. This is the only shape the
// watcher may claim, and the caller's extensions are what it tests against. A
// .md.draft is still being written, a .md.frozen is mid-transfer, a .md.wip is
// running and a .md.log is a run's output: all ours, and none of them starts
// anything.
func Plain(name string, exts []string) bool {
	base := strings.ToLower(filepath.Base(name))
	return endsInAccepted(base, exts)
}

// IsTask reports whether name is a task file for the extensions exts: its name,
// once the state suffixes are removed, ends with one of them. This is the
// ownership rule - what a ticket is, whatever state it is in - and the one the
// CLI and Resolve filter through, so both agree with the watcher about what a
// task file is. State suffixes still mean nothing may start, which is Plain.
func IsTask(name string, exts []string) bool {
	return endsInAccepted(stripState(strings.ToLower(filepath.Base(name))), exts)
}

// endsInAccepted says whether a lowercased, state-free name ends in one of the
// accepted extensions. A name that is nothing but the extension is not a task,
// and matching is case-insensitive because the caller lowercases first.
func endsInAccepted(base string, exts []string) bool {
	for _, ext := range exts {
		ext = strings.ToLower(ext)
		if len(base) > len(ext) && strings.HasSuffix(base, ext) {
			return true
		}
	}
	return false
}

// ExtOf is the extension a name carries, from exts, or "" for a file the mailbox
// does not own. The test is: strip the state suffixes, then require the remainder
// to end with an accepted extension. deploy-1a4b3c4d.9f2c1a7b3d4e.md.wip and
// build-1a4b3c4d.task both qualify for [.md, .task]; notes.txt, .orc.lock,
// #deploy.md# and deploy.md.swp do not, because what is left over does not end in
// an accepted extension at all.
func ExtOf(path string, exts []string) string {
	base := stripState(strings.ToLower(filepath.Base(path)))
	for _, ext := range exts {
		ext = strings.ToLower(ext)
		if len(base) > len(ext) && strings.HasSuffix(base, ext) {
			return ext
		}
	}
	return ""
}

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
// either name. It reads the name only; nothing is opened. The run id sits
// between the task id and the extension, so state suffixes and an accepted
// extension are off it before the name is read.
func RunFromName(path string, exts []string) string {
	base := stripState(filepath.Base(path))
	base = strings.TrimSuffix(base, ExtOf(base, exts))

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
// with any accepted extension, any state suffix, and any run id removed, so that
// <task id>.md, .md.draft, .md.wip, .md.log, <task id>.task and the in progress
// <task id>.<run id>.md.wip all give <task id>.
func Stem(path string, exts []string) string {
	base := stripState(filepath.Base(path))
	base = strings.TrimSuffix(base, ExtOf(base, exts))
	return strings.TrimSuffix(base, runPart.FindString(base))
}

// Resolve finds the file in dir that ref points at. A ref matches the whole
// task id, or the task name - the task id without its uniqueness suffix - when
// only one file there shares that name. It does not look in subdirectories, and
// it sees only task files: a name that carries none of the extensions exts is
// not a ticket to point at, whatever else sits in the directory.
//
// Frozen files are invisible: that name means someone is mid-edit, so it is not
// yet a task anyone may pick up, and offering it would hand a caller a file that
// is about to change name.
func Resolve(dir, ref string, exts []string) (string, error) {
	// Reject paths before Stem, which would silently take the basename, then match
	// on the slug so "login crash" finds login-crash-<hex>.
	if strings.ContainsAny(ref, `/\`) {
		return "", fmt.Errorf("no task matches %q: not a task name", ref)
	}
	want, err := Slug(Stem(ref, exts))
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
		if !IsTask(entry.Name(), exts) {
			continue // not a task file for this mailbox; nothing to resolve to
		}
		path := filepath.Join(dir, entry.Name())
		stem := Stem(entry.Name(), exts)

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
