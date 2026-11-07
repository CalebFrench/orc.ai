package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/CalebFrench/task"
)

// errCrossDevice is what a rename reports when the two directories live on
// different filesystems, which task directories are allowed to do.
var errCrossDevice = syscall.EXDEV

// serveMailbox runs a container for each task already queued in root - the
// mailbox's active directory, which holds every queued and in-flight task - and
// then for each file that arrives afterwards. A bare <task id>.<ext> - ext one of
// the mailbox's task extensions - is eligible for an agent; anything else in the
// directory is somebody else's file and is never claimed, mentioned or touched.
// Claiming renames the file to <task id>.<run id>.<ext>.wip, keeping its own
// extension, which keeps the backlog scan and the watcher from both firing, keeps
// logs and appends from looking like new work, and puts the run id where a
// listing can see it.
//
// A claimed task runs on its own goroutine, and how many of the same agent may
// run at once is the per-agent slot count, agents.<name>.max. Agents with their
// own slot free run at the same time, whatever other agents are running. agent.max
// is not enforced here: it is the global limit another piece of work will build,
// and enforcing it half-way, within one server, would serialise agents that were
// meant to run side by side. Tasks naming an agent that isn't configured go back
// to the blocked directory. serveMailbox never stops the server.
func serveMailbox(ctx context.Context, cfg *OrcAiConfig, root string, submissions *submissions) {
	perAgent := make(map[string]chan struct{}, len(cfg.Agents))
	for name, spec := range cfg.Agents {
		perAgent[name] = make(chan struct{}, max(spec.Max, 1))
	}

	// claim opens the first of two freeze windows - mint a run id, take the file at
	// that name, publish it as in flight - and the run closes the second one when it
	// writes history on the way back to blocked. Freezing is per phase, so no
	// rewrite ever lands on a name a person or another writer may be looking at;
	// only an agent's single submission appends in the open. The .wip suffix appears
	// at the publish and nowhere else: while the file is frozen it is being worked
	// on, not running.
	claim := func(path string) {
		run, err := task.NewRunID()
		if err != nil {
			log.Printf("mailbox: %v", err)
			return
		}

		frozen, err := freeze(path, root, run, cfg.Mailbox.TaskExt)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				log.Printf("mailbox: %v", err)
			}
			return // already claimed by another event, or gone
		}
		log.Printf("mailbox: claimed %s", frozen)

		agent, ok := taskAgent(cfg, frozen)
		if !ok {
			// Nothing watches the blocked directory, so this waits for a person
			// instead of arriving again in a loop. The run id goes out of the name
			// with it: nothing ran.
			if _, err := moveTask(frozen, cfg.Mailbox.Blocked, cfg.Mailbox.TaskExt); err != nil {
				log.Printf("mailbox: %v", err)
			}
			return
		}

		// The file keeps the extension it arrived with: renaming a .task into a .md
		// would change its identity out from under it.
		claimed, err := unfreeze(frozen, task.Stem(frozen, cfg.Mailbox.TaskExt)+"."+run+taskFileExt(frozen, cfg.Mailbox.TaskExt)+task.WIPSuffix)
		if err != nil {
			log.Printf("mailbox: %v", err)
			return
		}

		go func() {
			release, ok := acquire(ctx, perAgent[agent.Name])
			if !ok {
				log.Printf("mailbox: %s never ran: shutting down", claimed)
				return
			}
			defer release()

			runAgent(ctx, cfg, agent, run, submissions, claimed)
		}()
	}

	opts := Options{Debounce: cfg.Mailbox.Debounce, Ext: cfg.Mailbox.TaskExt}
	if err := Backlog(root, opts, claim); err != nil {
		log.Printf("mailbox: backlog: %v", err)
	}

	if err := Watch(ctx, root, opts, claim); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("mailbox: watcher stopped: %v", err)
	}
}

// acquire takes one slot in each channel, in order, and returns the function that
// gives them back. It reports false, having taken nothing, if ctx ends first.
// Always asking in the same order is what keeps two runs from holding a slot
// each and waiting on the other forever.
func acquire(ctx context.Context, slots ...chan struct{}) (release func(), ok bool) {
	for i, slot := range slots {
		select {
		case slot <- struct{}{}:
		case <-ctx.Done():
			for j := 0; j < i; j++ {
				<-slots[j]
			}
			return nil, false
		}
	}

	return func() {
		for i := len(slots) - 1; i >= 0; i-- {
			<-slots[i]
		}
	}, true
}

// taskForRun is the file a run belongs to, and its header, which is where the
// agent's name comes from. The run id sits in the name of every file in progress,
// <task id>.<run id>.md.wip, so finding it is one glob and no file is opened. A
// token nothing is running under is refused, which covers an attempt that has
// finished, one that never started, and a token copied out of an old run.
func taskForRun(cfg *OrcAiConfig, token string) (string, task.Header, error) {
	if !task.ValidRunID(token) {
		return "", task.Header{}, fmt.Errorf("nothing is running as %q", token)
	}

	// One pattern per extension: the file keeps its own through a run, and glob
	// has no way to say either of them.
	var matches []string
	for _, ext := range cfg.Mailbox.TaskExt {
		m, err := filepath.Glob(filepath.Join(cfg.Mailbox.Active, "*."+token+ext+task.WIPSuffix))
		if err != nil {
			return "", task.Header{}, err
		}
		matches = append(matches, m...)
	}

	switch len(matches) {
	case 0:
		return "", task.Header{}, fmt.Errorf("nothing is running as %q", token)
	case 1:
	default:
		// Only possible if someone copied a file by hand into the active directory.
		return "", task.Header{}, fmt.Errorf("run %q is in progress as %d files: %s",
			token, len(matches), strings.Join(matches, ", "))
	}

	data, err := os.ReadFile(matches[0])
	if err != nil {
		return "", task.Header{}, err
	}

	header, _, err := task.Parse(data)
	if err != nil {
		return "", task.Header{}, fmt.Errorf("%s: %w", matches[0], err)
	}
	return matches[0], header, nil
}

// submissions remembers which runs have already handed back results. A run gets
// one: a second call is a model that lost track of what it did, and the task is
// better off with one clear answer than two. It also means nothing can append to a
// running task twice at once.
//
// The map lasts exactly as long as the runs it tracks, so a restart, which leaves
// nothing in flight to submit, starts clean.
type submissions struct {
	mu   sync.Mutex
	seen map[string]bool
}

func newSubmissions() *submissions {
	return &submissions{seen: map[string]bool{}}
}

// take reports whether this is the run's first submission, and claims it if so.
func (s *submissions) take(run string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.seen[run] {
		return false
	}
	s.seen[run] = true
	return true
}

// release gives a run its submission back when the write failed and lets go of a
// run that is over, so the map does not grow for ever.
func (s *submissions) release(run string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.seen, run)
}

// recordHistory appends one attempt to a task file's header, in place. One run at
// a time can hold a file, because the .wip suffix keeps anyone else from claiming
// it, so reading, appending and writing back needs no lock. A file that arrived as
// plain markdown gains the frontmatter it was missing: from the first run on, the
// server owns these fields.
func recordHistory(path string, entry task.HistoryEntry) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	header, body, err := task.Parse(data)
	if err != nil {
		return err
	}

	header.History = append(header.History, entry)

	out, err := task.Encode(header, body)
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o644)
}

// freeze takes a task file out of circulation by renaming it to
// <task id>[.<run id>].md.frozen in dir, the editing name: the watcher ignores it,
// so nothing can claim the file, and anyone else looking sees contents being worked
// on rather than a task to pick up. Whatever is changed, is changed here, so a
// half-written file never sits under a name anyone acts on. Unfreeze is the other
// half.
//
// run is the id this file is being prepared to run under, empty when the move has no
// run behind it. It is part of the name only while a run owns the file, and Stem
// drops it again, so a move back out of the pipeline loses it.
//
// The file keeps the extension it arrived with: a .task file freezes and unfreezes
// as a .task, so the name never claims an identity it does not have.
//
// .frozen never combines with .wip: the file is either being edited or being worked,
// and the publish below is what switches one off and the other on.
func freeze(from, dir, run string, exts []string) (string, error) {
	stem := task.Stem(from, exts)
	if run != "" {
		if !task.ValidRunID(run) {
			return "", fmt.Errorf("%q is not a run id", run)
		}
		stem += "." + run
	}

	frozen := filepath.Join(dir, stem+taskFileExt(from, exts)+task.FrozenSuffix)

	if _, err := os.Stat(frozen); err == nil {
		return "", fmt.Errorf("%s is already being edited", frozen)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}

	if err := os.Rename(from, frozen); err != nil {
		if !errors.Is(err, errCrossDevice) {
			return "", err
		}
		// Different filesystems: copy in under the frozen name, then remove the
		// original. Publishing below is still a local rename.
		if err := copyFile(from, frozen); err != nil {
			return "", err
		}
		if err := os.Remove(from); err != nil {
			return "", err
		}
	}
	return frozen, nil
}

// unfreeze publishes a frozen file under name, in the directory it is frozen in.
// That rename is the one moment a task becomes visible as something to act on, and
// within one directory it is atomic: a reader sees the file absent, then whole.
//
// name is a bare name rather than a path on purpose. Publishing into a different
// directory would be a copy, and a half-copied task under a live name is exactly
// what freezing exists to prevent.
func unfreeze(frozen, name string) (string, error) {
	if name == "" || filepath.Base(name) != name {
		return "", fmt.Errorf("%s: %q is not a name to publish under", frozen, name)
	}

	to := filepath.Join(filepath.Dir(frozen), name)
	if _, err := os.Stat(to); err == nil {
		return "", fmt.Errorf("%s already exists", to)
	}
	if err := os.Rename(frozen, to); err != nil {
		return "", err
	}
	return to, nil
}

// taskFileExt is the extension a task file has from the mailbox's list, .md when
// it has none. The none case only happens if a file outlived a config change that
// stopped accepting its extension, and renaming it to the default keeps the name
// well formed rather than stranding a <stem>.wip nobody would ever match.
func taskFileExt(path string, exts []string) string {
	if ext := task.ExtOf(path, exts); ext != "" {
		return ext
	}
	return task.MarkdownSuffix
}

// plainName is what a task file is called with nothing on it: .wip, .frozen and the
// run id are all gone, which is what it means for no agent to own the file.
func plainName(path string, exts []string) string {
	return task.Stem(path, exts) + taskFileExt(path, exts)
}

// moveTask moves a task file into dir under its plain name: frozen on the way in,
// unfrozen on the way out. Two renames and no way to see it half done. Any claim
// suffix and any run id on the source is gone from the name it arrives with.
func moveTask(from, dir string, exts []string) (string, error) {
	frozen, err := freeze(from, dir, "", exts)
	if err != nil {
		return "", err
	}
	return unfreeze(frozen, plainName(frozen, exts))
}

// copyFile copies src to dst for the cross-filesystem case in moveTask.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
