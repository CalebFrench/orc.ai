package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
)

// New tasks start life as drafts, which the watcher never picks up: a task only
// becomes work when `task send` moves it to the active directory, or
// `approve <ref> <agent>` undrafts and moves it in one step. `approve <ref>` with
// no agent is the state in between - undrafted, still blocked, running nothing -
// so that a person can agree to a ticket now and send it later.
const (
	defaultTaskAgent = "human"
	defaultTaskPrio  = 5
)

// The usage texts all say a task reference is "the task's full id, or a
// pattern with *" - the same sentence in each, on purpose: one resolver serves
// every command, so every command takes the same references.
const taskUsage = `Usage:
  orc.ai task new [-config file] [-agent name] [-priority n] <name>
  orc.ai task send [-config file] <ref> <agent>
  orc.ai task cancel [-config file] <ref>
  orc.ai task help

new        create <id><ext>.draft in the mailbox's blocked directory and print
           its path, where <id> is the name plus 8 random hex chars, <ext> the
           mailbox's first task extension (default .md), and the name is one
           word containing only [a-zA-Z0-9_-]
send       set the task's agent, then move it into the mailbox's active
           directory, which hands it to that agent. <ref> is the task's full
           id, or a pattern with *. A pattern that matches several tasks is
           refused, with the full id of each on its own line.
cancel     stop the run for <ref>, the way a timeout stops one: SIGTERM to the
           container, and, still running, killed after the grace. The run
           records itself as cancelled and the ticket comes back to the blocked
           directory. A task with no running container is reported as such and
           nothing is changed. <ref> is the task's full id, or a pattern with
           *.

Exit codes for cancel: 0 one or more containers were stopped, 1 nothing was
running for the task (said so, nothing changed), 2 usage.

Flags:
  -config path       config file, for the mailbox directories (default ./config.yaml)
  -agent string      first agent to run it (default "human")
  -priority int      priority, 1 is highest (default 5)
`

const approveUsage = `Usage:
  orc.ai approve [-config file] <ref> <agent>
  orc.ai approve [-config file] <ref>

Take a task out of draft. <ref> is the task's full id, or a pattern with *. Both
forms print the path the ticket ends up at, and nothing else.

With an agent - approved and sent: exactly a rename off .draft and task send one
after the other, with nothing in between. The ticket lands in the mailbox's
active directory, where that agent's watcher claims it. <agent> must be a
configured agent; the header is not consulted, and the agent it names is
overwritten with the one given.

With no agent - approved only: the .draft suffix comes off and the ticket stays
in the blocked directory it was found in, its header untouched, including the
agent it already names. Nothing runs. This is the half for a ticket that has been
read and agreed with and must not start yet: the queue is full, it waits on
another, or it should go out in the morning. Send it later with task send.

A ticket that is not a draft is refused in either form, naming the state it is
in.

Exit codes:
  0  the ticket is undrafted; the path it ends up at is printed
  1  refused: the ticket cannot be read or is not a draft, the agent is not
     configured, or the reference matches nothing or more than one task
  2  usage

Flags:
  -config path       config file, for the mailbox directories (default ./config.yaml)
`

// runTask is the "task" subcommand: file-level operations on tasks.
func runTask(args []string) {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, taskUsage)
		os.Exit(2)
	}

	cmd, rest := args[0], args[1:]
	switch cmd {
	case "help":
		fmt.Print(taskUsage)
	case "new":
		taskNew(rest)
	case "send":
		taskSend(rest)
	case "cancel":
		taskCancel(rest)
	default:
		fmt.Fprintf(os.Stderr, "orc.ai task: unknown command %q\n\n", cmd)
		fmt.Fprint(os.Stderr, taskUsage)
		os.Exit(2)
	}
}

// runApprove is the "approve" subcommand: the one deliberate step between a
// finished draft and an agent running it. It is a top-level verb rather than a
// task command because it is what a person does, not what a tool does to a
// ticket's contents.
//
// It returns the exit code instead of exiting - 0 the ticket is undrafted, and
// sent when an agent was named, 1 the approve was refused, 2 the command line was
// wrong - so the dispatch in main is testable end to end through this return, and
// a command that sent its ticket can no longer end by reporting that its own name
// was an unexpected argument.
func runApprove(args []string) int {
	fs := flag.NewFlagSet("orc.ai approve", flag.ContinueOnError)
	cfgPath := fs.String("config", "", "config file")
	fs.Usage = func() { fmt.Fprint(os.Stderr, approveUsage) }
	// ContinueOnError, not ExitOnError: the exit belongs to main, and a flag set
	// that exits takes the test process with it. The flag package has already
	// said which flag it refused and printed the usage by the time it returns, so
	// nothing here prints it again - and -h is a request for that usage, answered,
	// which is success and not a usage error.
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	// The agent is optional, and the difference between the two forms is the whole
	// point of the command: naming one says "start it now", leaving it off says no
	// more than "this is worth doing". An approve with no agent writes nothing and
	// sends nothing - the ticket keeps the header it arrived with, agent included,
	// and waits in blocked for task send or for an approve that names someone.
	// There is still no agent to default to: nothing here guesses at who runs a
	// ticket, which is why the second argument is a choice and never a fallback.
	if fs.NArg() < 1 || fs.NArg() > 2 {
		fmt.Fprintln(os.Stderr, "orc.ai approve: needs a task, and optionally the agent to send it to")
		fs.Usage()
		return 2
	}
	ref := fs.Arg(0)

	// A config that does not exist is a wrong command line, not a refused
	// ticket: the ticket never came into question.
	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai approve: %v\n", err)
		return 2
	}

	// Two arguments undraft and send; one undrafts and leaves the ticket blocked.
	// Either way the one thing printed is the path the ticket ends up at.
	var to string
	if fs.NArg() == 2 {
		to, err = approveTask(cfg, ref, fs.Arg(1))
	} else {
		to, err = undraftTask(cfg, ref)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai approve: %v\n", err)
		return 1
	}
	fmt.Println(to)
	return 0
}

// approveTask undrafts the ticket ref points at and hands it to agent: the
// same two things a rename and task send do, in the same order they would do
// them, with a step between them nothing is left half done.
//
// The order is load-bearing. The agent is checked before anything is renamed,
// and the id guard (setTaskAgent) runs before the rename as well, so a refused
// ticket is still the draft it arrived as. Only the publish can find a ticket
// already undrafted, and that one renames it back.
func approveTask(cfg *OrcAiConfig, ref, agent string) (string, error) {
	ext := cfg.Mailbox.TaskExt

	m, err := resolveOne([]string{cfg.Mailbox.Blocked}, ref, ext)
	if err != nil {
		return "", err
	}
	if err := notUndraftable(m.Path, ext); err != nil {
		return "", err
	}
	from := m.Path
	// A draft is the file approve exists for, so what is left is a plain ticket:
	// nothing to undraft, and the command that sends one without touching its name
	// is task send.
	if !strings.HasSuffix(from, task.DraftSuffix) {
		return "", fmt.Errorf("%s is not a draft; use task send to send a ticket that is already plain", filepath.Base(from))
	}

	if _, ok := cfg.Agents[agent]; !ok {
		if names := agentNames(cfg); len(names) == 0 {
			return "", fmt.Errorf("%q is not a configured agent, and no agents are configured", agent)
		} else {
			return "", fmt.Errorf("%q is not a configured agent; the configured agents are %s", agent, strings.Join(names, ", "))
		}
	}

	// The id in the frontmatter is filled or checked here, on the draft, by the
	// same guard task send uses: a file whose name and id disagree is refused
	// rather than renamed into an inconsistency.
	if err := setTaskAgent(from, agent, ext); err != nil {
		return "", err
	}

	frozen, err := freeze(from, cfg.Mailbox.Active, "", ext)
	if err != nil {
		return "", err
	}
	to, err := unfreeze(frozen, plainName(frozen, ext))
	if err != nil {
		// The publish refused: rename the ticket back to the draft it was rather
		// than leave it as an unsent plain ticket, or worse, under a frozen name.
		if rbErr := restoreDraft(frozen, from); rbErr != nil {
			return "", fmt.Errorf("%v; and the draft could not be restored: %w", err, rbErr)
		}
		return "", err
	}
	return to, nil
}

// undraftTask takes the ticket ref points at out of draft and leaves it where it
// was found: the one rename off .draft, in the blocked directory the resolver
// matched it in, with the header untouched. What it hands back is approved but
// not sent - a plain file, which nothing claims, since only the active directory
// is watched - waiting for task send or for an approve that names an agent.
//
// The rename goes through freeze and unfreeze like every other move, so the plain
// name it publishes under is checked rather than overwritten, and a publish that
// refuses renames the ticket back to the draft it arrived as, the way approveTask
// puts its ticket back when its own publish is refused.
//
// Nothing is written here, so the id guard setTaskAgent runs on the sending path
// never comes into it: the difference between approved and approved-and-sent is a
// name, and nothing else about the ticket moves.
func undraftTask(cfg *OrcAiConfig, ref string) (string, error) {
	ext := cfg.Mailbox.TaskExt

	m, err := resolveOne([]string{cfg.Mailbox.Blocked}, ref, ext)
	if err != nil {
		return "", err
	}
	from := m.Path
	if err := notUndraftable(from, ext); err != nil {
		return "", err
	}
	if !strings.HasSuffix(from, task.DraftSuffix) {
		return "", fmt.Errorf("%s is not a draft: it is approved already, plain in %s, waiting for task send",
			task.Stem(from, ext), m.Dir)
	}

	frozen, err := freeze(from, m.Dir, "", ext)
	if err != nil {
		return "", err
	}
	to, err := unfreeze(frozen, plainName(frozen, ext))
	if err != nil {
		// The publish refused: put the ticket back under its draft name rather than
		// leave it frozen, which is a name saying its contents are being edited when
		// nothing is.
		if rbErr := restoreDraft(frozen, from); rbErr != nil {
			return "", fmt.Errorf("%v; and the draft could not be restored: %w", err, rbErr)
		}
		return "", err
	}
	return to, nil
}

// notUndraftable is what both forms of approve refuse a ticket in: a wip is
// running in a container, and a frozen is being edited this very moment. Those
// two are refused in the same words whichever form was typed, because what to do
// about them has nothing to do with approve. A draft is the file approve exists
// for, and a plain ticket is refused by each form in its own words, since what to
// do next differs: the sending form points at task send, the undrafting one says
// the ticket is approved already.
func notUndraftable(path string, exts []string) error {
	switch {
	case strings.HasSuffix(path, task.WIPSuffix):
		return fmt.Errorf("%s is running; stop it first", task.Stem(path, exts))
	case strings.HasSuffix(path, task.FrozenSuffix):
		return fmt.Errorf("%s is being edited; try again", task.Stem(path, exts))
	}
	return nil
}

// restoreDraft puts a ticket back where it was undrafted from. A rename does it
// in the ordinary case; the copy covers the one freeze made for directories on
// different filesystems, where the original no longer exists to rename into.
func restoreDraft(frozen, draft string) error {
	if err := os.Rename(frozen, draft); err != nil {
		if !errors.Is(err, errCrossDevice) {
			return err
		}
		if err := copyFile(frozen, draft); err != nil {
			return err
		}
		return os.Remove(frozen)
	}
	return nil
}

// agentNames is the configured agents in sorted order, for the error that has
// to name all of them.
func agentNames(cfg *OrcAiConfig) []string {
	names := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// taskNew creates one task draft from a name.
func taskNew(args []string) {
	fs := flag.NewFlagSet("orc.ai task new", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config file")
	agent := fs.String("agent", defaultTaskAgent, "first agent to run it")
	priority := fs.Int("priority", defaultTaskPrio, "priority, 1 is highest")
	fs.Usage = func() { fmt.Fprint(os.Stderr, taskUsage) }
	fs.Parse(args)

	// The name is one argument, one word of [a-zA-Z0-9_-]: there is no
	// unquoted form of a longer name. Refusing the extra arguments here rather
	// than letting Slug complain about a space the caller never typed.
	if fs.NArg() > 1 {
		fmt.Fprintln(os.Stderr, "orc.ai task new: one name, one word, [a-zA-Z0-9_-]")
		fs.Usage()
		os.Exit(2)
	}
	name := fs.Arg(0)
	if name == "" {
		fmt.Fprintln(os.Stderr, "orc.ai task new: a name is required")
		fs.Usage()
		os.Exit(2)
	}

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}

	id, err := newTaskID(name)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task new: %v\n", err)
		os.Exit(2)
	}

	path, err := writeTaskDraft(cfg, id, name, *agent, *priority)
	if err != nil {
		log.Fatalf("orc.ai task new: %v", err)
	}
	fmt.Println(path) // stdout, so it can be used in a shell substitution
}

// taskSend hands a blocked task to an agent.
func taskSend(args []string) {
	fs := flag.NewFlagSet("orc.ai task send", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config file")
	fs.Usage = func() { fmt.Fprint(os.Stderr, taskUsage) }
	fs.Parse(args)

	if fs.NArg() != 2 {
		fmt.Fprintln(os.Stderr, "orc.ai task send: needs a task and an agent")
		fs.Usage()
		os.Exit(2)
	}
	ref, agent := fs.Arg(0), fs.Arg(1)

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}

	exts := cfg.Mailbox.TaskExt
	m, err := resolveOne([]string{cfg.Mailbox.Blocked}, ref, exts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task send: %v\n", err)
		os.Exit(2)
	}
	from := m.Path
	switch {
	case strings.HasSuffix(from, task.DraftSuffix):
		fmt.Fprintf(os.Stderr, "orc.ai task send: %s is still a draft; rename it to %s to send it\n",
			filepath.Base(from), task.Stem(from, exts)+taskFileExt(from, exts))
		os.Exit(2)
	case strings.HasSuffix(from, task.WIPSuffix):
		fmt.Fprintf(os.Stderr, "orc.ai task send: %s is running; stop it first\n", task.Stem(from, exts))
		os.Exit(2)
	case strings.HasSuffix(from, task.FrozenSuffix):
		fmt.Fprintf(os.Stderr, "orc.ai task send: %s is being edited; try again\n", task.Stem(from, exts))
		os.Exit(2)
	}

	// Freeze first: the header changes on the way in, already inside the watched
	// directory, and the unfreeze is the one event that starts the run. Nothing is
	// ever rewritten while it sits where a person is working.
	frozen, err := freeze(from, cfg.Mailbox.Active, "", exts)
	if err != nil {
		log.Fatalf("orc.ai task send: %v", err)
	}

	if err := setTaskAgent(frozen, agent, exts); err != nil {
		log.Fatalf("orc.ai task send: %v\n%s is frozen; fix it by hand, or move it back to %s",
			err, frozen, cfg.Mailbox.Blocked)
	}

	to, err := unfreeze(frozen, plainName(frozen, exts))
	if err != nil {
		log.Fatalf("orc.ai task send: %v\n%s is frozen; rename it to start the run", err, frozen)
	}
	fmt.Println(to)
}

// setTaskAgent rewrites a task file in place with a new agent. The body is
// copied verbatim, as is the rest of the header.
//
// It also settles the id. A task's id is minted once, by task new, and written to
// the frontmatter and the file name in the same moment; nothing is allowed to change
// it afterwards, so the two always say the same thing. This is where that is made
// true rather than assumed, because send is the first write a ticket gets after a
// person has had their hands on it:
//
//   - no id at all: a file written by hand, or one whose frontmatter was replaced.
//     Take it from the name, which is what the first save would have written.
//   - an id that is not the name: the file was renamed, or its frontmatter was, and
//     there is no safe guess about which is the real task. Stop, with the file frozen
//     and the reason said out loud, rather than run one task under another's name.
func setTaskAgent(path, agent string, exts []string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	header, body, err := task.Parse(data)
	if err != nil {
		return err
	}

	id := task.Stem(path, exts)
	switch have := strings.TrimSpace(header.ID); {
	case have == "":
		header.ID = id
	case have != id:
		return fmt.Errorf("%s: its frontmatter says task %q and its name says %q", filepath.Base(path), have, id)
	}

	header.Agent = agent

	out, err := task.Encode(header, body)
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o644)
}

// newTaskID is the name, as Slug checked it, plus 8 random hex chars. That
// string is both the task ID and the file's basename.
func newTaskID(name string) (string, error) {
	checked, err := task.Slug(name)
	if err != nil {
		return "", err
	}

	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return checked + "-" + hex.EncodeToString(b[:]), nil
}

// writeTaskDraft writes <id><ext>.draft in the configured blocked directory, <ext>
// the mailbox's first task extension - a draft has to be a task file the moment it
// is sent. It refuses to overwrite a file, which should only happen if the random
// suffix collides.
func writeTaskDraft(cfg *OrcAiConfig, id, name, agent string, priority int) (string, error) {
	dir := cfg.Mailbox.Blocked
	path := filepath.Join(dir, id+cfg.Mailbox.TaskExt[0]+task.DraftSuffix)

	body, err := task.NewTicketBody(task.TicketData{
		ID:       id,
		Name:     name,
		Agent:    agent,
		Priority: priority,
		Now:      time.Now(),
	})
	if err != nil {
		return "", err
	}

	data, err := task.Encode(task.Header{ID: id, Agent: agent, Priority: priority}, body)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("%s already exists", path)
		}
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return path, nil
}

// listTaskRuns is how a cancel finds a task's containers: docker.TaskRuns is
// the answer - every container carrying the task's ai.orc.task label - and a
// test supplies its own so no daemon is needed.
var listTaskRuns = docker.TaskRuns

// taskCancel is the "task cancel" subcommand: what a person does by hand -
// find the task's container by its label and stop it - from the command
// line. The stop is the one a run's own timeout uses, so a cancel and a
// timeout leave the same shape behind: the container is gone, the run
// records itself as cancelled in the history, and the ticket is back in the
// blocked directory. What a cancel adds is that a person asked for it, and
// the line it prints says who stopped what, with the signal.
func taskCancel(args []string) {
	fs := flag.NewFlagSet("orc.ai task cancel", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config file")
	fs.Usage = func() { fmt.Fprint(os.Stderr, taskUsage) }
	fs.Parse(args)

	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "orc.ai task cancel: needs a task reference")
		fs.Usage()
		os.Exit(2)
	}
	ref := fs.Arg(0)

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}

	// Ctrl-C ends the command the way it ends the watch. A stop already asked
	// for keeps running in the daemon that received it, so the container is
	// still stopped even when the command goes first.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	code, err := cancelTask(ctx, cfg, ref, os.Stdout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task cancel: %v\n", err)
	}
	os.Exit(code)
}

// cancelTask stops the run the ref points at. The container is found by its
// ai.orc.task label - the same query the second server and the watch use -
// and stopped with the stop the run's own timeout uses: SIGTERM, then a
// kill after the grace. It writes nothing itself: the run's own completion
// path records the attempt and hands the ticket back, so a cancel is not a
// second way a run ends, and the ticket cannot be left frozen behind it.
//
// The exit code is 0 when a container was stopped and 1 when none was found,
// with the answer said rather than a success implied: a task with no
// container is queued, or a run that has ended has already gone with its
// removal, and a script that branches on the cancel needs to tell the two
// apart from a stopped one.
func cancelTask(ctx context.Context, cfg *OrcAiConfig, ref string, out io.Writer) (int, error) {
	m, err := resolveOne([]string{cfg.Mailbox.Active, cfg.Mailbox.Blocked}, ref, cfg.Mailbox.TaskExt)
	if err != nil {
		return 1, err
	}
	id, path := m.ID, m.Path

	runs, err := listTaskRuns(ctx, id)
	if err != nil {
		return 1, fmt.Errorf("cannot ask the daemon for %s's containers: %v", id, err)
	}
	if len(runs) == 0 {
		// Nothing is running. Say what the file says the task is, the way the
		// watch says it, rather than a bare "no container".
		switch {
		case strings.HasSuffix(path, task.WIPSuffix):
			run := task.RunFromName(path, cfg.Mailbox.TaskExt)
			fmt.Fprintf(out, "%s: nothing to cancel: run %s has no container; it just ended, or its server died\n", id, run)
		case filepath.Dir(path) == cfg.Mailbox.Active:
			fmt.Fprintf(out, "%s: nothing to cancel: queued, no run yet\n", id)
		default:
			fmt.Fprintf(out, "%s: nothing to cancel: no container carries the task's label\n", id)
		}
		return 1, nil
	}

	// More than one match is a container that outlived the run that started
	// it: stop every one of them, the way the timeout's stop does for the
	// run it owns.
	stopped := 0
	for _, r := range runs {
		run := r.Labels[docker.LabelRun]
		if run == "" {
			fmt.Fprintf(out, "%s: container %s has no run label; skipping\n", id, shortID(r.ID))
			continue
		}
		stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*docker.StopGrace)
		code, stopErr := stopRun(stopCtx, run, docker.StopGrace)
		stopCancel()
		if stopErr != nil {
			fmt.Fprintf(os.Stderr, "orc.ai task cancel: %s: run %s: %v\n", id, run, stopErr)
			continue
		}
		stopped++
		fmt.Fprintf(out, "%s: run %s cancelled: SIGTERM, killed after %s if still running; exit %d\n", id, run, docker.StopGrace, code)
	}
	if stopped == 0 {
		return 1, fmt.Errorf("%s: no container was stopped", id)
	}
	return 0, nil
}
