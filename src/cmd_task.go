package main

import (
	"bufio"
	"bytes"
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
	"regexp"
	"slices"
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

// The usage texts all say a task reference is "the task's full id, or a pattern with *,
// in the project the command is about" - the same sentence in each, on purpose: one
// resolver serves every command, so every command takes the same references, and one
// project picker decides where each of them is looked for. The prefix form is spelled out
// once per usage rather than in every bullet: it is the same rule everywhere, and a
// reference typed with a project on the front means that project's ticket in whichever
// command it was typed into.
const taskUsage = `Usage:
  orc.ai task new [-C dir] [-config file] [-agent name] [-priority n] [-body file] <name>
  orc.ai task send [-C dir] [-config file] <ref> <agent>
  orc.ai task cancel [-C dir] [-config file] <ref>
  orc.ai task remove [-C dir] [-config file] [-f] <ref>
  orc.ai task rename [-C dir] [-config file] <ref> <new name>
  orc.ai task show [-C dir] [-config file] [-json] <ref>
  orc.ai task help

The project these commands work on is the directory they were run in, or the one -C
names: its config.yaml is the project's config, its tickets are the mailbox. -config
names the machine's own config file, never a project's. See "orc.ai help".

Every <ref> is looked for in that project alone. Spell it <project>:<ref> - the name of
another project's directory, one of the ones the machine's config lists - to work on that
project's ticket from here; a bare reference that matches nothing locally is refused with
the directories it searched, and never goes looking in another project.

new        create <id><ext>.draft in the mailbox's blocked directory and print
           its path, where <id> is the name plus 8 random hex chars, <ext> the
           mailbox's first task extension (default .md), and the name is one
           word containing only [a-zA-Z0-9_-]

           The ticket's text is the optional part: -body <file> takes it from a
           file, and standard input holds it when standard input is not a
           terminal - which is how a ticket is written from somewhere with no
           editor of its own, over a connection, from a script, from a pipe.
           Neither is required, and a line with neither writes today's template
           with its two _TBD sections exactly as it always did: the two sources
           are there for the caller that has the text, not to change what a
           person at a keyboard gets.

           Text from -body and from a pipe at once is refused - two sources is a
           command line that cannot be read - while -body with nothing on stdin
           is one source and writes. Text that is empty, or whitespace only, is
           no text and gets the template.

           What the text says is what the file says: the frontmatter above it,
           the ## Plan section below it, and nothing changed in between. A text
           whose first line is --- is refused: that line is the frontmatter
           delimiter and the header is written for you above your text, so the
           draft would carry a second one. The reader here closes the header at
           its own line, so such a ticket is still claimed by the agent this
           command was given - but a file holding two delimiter lines leaves
           every other reader of the draft to guess which pair the header sits
           between, and a draft should not depend on that guess. Start the text
           with the ticket's title instead. A text longer than 65536 bytes is
           written in full with a warning on stderr: something is wrong with the
           ticket, and dropping the end of it quietly is wrong with it twice.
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

remove     take the task and everything that belongs to it away: the ticket
           file, its log directory <agent.logDir>/<id>, its worktree
           <git.worktreeDir>/<id> and its branch <id>. <ref> is the task's full
           id, or a pattern with *, and it resolves across the mailbox's
           blocked, active and complete directories. A task in flight, a ticket
           in complete/ and a worktree with uncommitted changes are refused;
           -f is the only way past a refusal, and it never stops a run. Without
           -f the command asks once, naming the ticket, the worktree, the
           branch and the logs it is about to take. The reasons, in full:
           orc.ai task remove -h.

rename     change a task's name where it stands: the file, and the id: in its
           frontmatter. The -<8 hex> tail is kept, being the identity minted
           once, so the new file is <new name>-<the same hex><the extension it
           had> and a draft stays a draft; an id with no such tail, a ticket
           never sent through task new, has nothing to keep and is named from
           the new name alone. The body and every submission in it move
           untouched. A ticket that has run takes its branch and its worktree
           directory with it, and no commit is rewritten. <ref> is the task's
           full id, or a pattern with *, resolved across the mailbox's blocked
           and active directories. The reasons, in full: orc.ai task rename -h.

show       print the ticket the reference names: the frontmatter that matters
           - id, agent, priority, and every depends-on reference with whether
           it is met - the body, and every submission its runs appended, in
           the order they were appended, each attributed to the stage and the
           run that wrote it and timed by that run's end when the ticket's
           history records one. A ticket with no submissions says so; the
           absence of a report is news, not silence.

           It reads the ticket in every state it can be in: a .draft in
           blocked/, a plain file in blocked/, active/ or complete/, and the
           <id>.<run>.md.wip a run in flight holds - the state a person most
           asks about and the name nobody would type. It writes nothing: not a
           byte of the file, not its mtime.

           Prose is the default, because a person at a terminal reads prose.
           -json prints the same content as one machine-readable object - id,
           state, run, file, agent, priority, depends_on, body, and each
           submission with its stage, run, time, goal_not_completed and text -
           which is what a caller over a network wants.

           <ref> is the task's full id, or a pattern with *, resolved across
           the mailbox's blocked, active and complete directories; a pattern
           that matches several tasks is refused with the full id of each, and
           a reference that matches nothing names the directories it searched.

Exit codes for cancel: 0 one or more containers were stopped, 1 nothing was
running for the task (said so, nothing changed), 2 usage.

Exit codes for remove: 0 the task is gone and what went with it is listed, 1
refused or something could not be removed (named), 2 usage.

Exit codes for rename: 0 renamed, and the new path printed, 1 refused or a step
failed and what it had done was put back (the reason is named), 2 usage - which
is also what a new name that task new would refuse gets.

Exit codes for show: 0 the ticket was printed, 1 the reference matched nothing
or more than one task, the ticket could not be read, or the print could not be
written out (the reason is named), 2 usage.

A depends-on: line in a ticket's frontmatter holds it until the tasks its references
reach complete/, and a reference there names a ticket in this project's mailbox: no
<project>: prefix makes another project's ticket waitable. A reference with one on the
front of it matches nothing here, so the watcher refuses the ticket and hands it back to
blocked rather than start it as though it waited on nobody. The gate says which references
it is waiting on - see "orc.ai status waiting".

Flags:
  -C path            the project directory (default: the working directory)
  -config path       the machine's config file - the server's port, cap and list of
                     projects (default ~/.config/orc.ai/config.yaml)
  -agent string      first agent to run it (default "human")
  -priority int      priority, 1 is highest (default 5)
  -body path         the file holding the ticket's text, for task new only
  -f                 task remove only: past every refusal, and ask nothing
  -json              task show only: one machine-readable JSON object in place
                     of the prose
`

// taskRemoveUsage is the long form of the one task command with refusals of its
// own: the reasons are worth reading before someone reaches for -f, so they are
// all in one place rather than a paragraph compressed into taskUsage.
const taskRemoveUsage = `Usage:
  orc.ai task remove [-C dir] [-config file] [-f] <ref>

Take a task and what belongs to it away: the ticket file, its log directory
<agent.logDir>/<id>, its worktree <git.worktreeDir>/<id> and its branch <id>.
A log directory that was never made is not an error and is not mentioned.

<ref> is the task's full id, or a pattern with *, resolved across one project's
mailbox - the project the command was run in, or the one -C names - and its
blocked, active and complete directories. Spell it <project>:<ref> to reach another
project's ticket without a cd; a bare reference is never looked for outside the
project the command is about, so a bare prefix or a bare hex tail matches nothing. A
reference that matches more than one task is refused with
every id it matched, one per line: a remove is not a place to guess. A
reference that matches nothing is an error naming the reference.

What is refused. -f is the only way past every refusal:

  - a task in flight. .wip, .frozen or a run id in the name means a container
    may be writing to it. Remove never stops a run, with -f or without: the
    refusal names the run and points at "orc.ai task cancel <ref>", which is
    the command that stops one.
  - a ticket in complete/, whose work is in main. Taking the ticket away loses
    the record of what was done and why.
  - a worktree with uncommitted changes, which is the one thing a task's
    directory is ever the only copy of. The files are named.

A draft is removable without -f and without a question about a run: a draft is
the ticket written by mistake, and there is nothing running behind it.

Without -f the command asks once, naming the task and everything that will go
with it, and reads the answer from its standard input: "y" or "yes" removes it,
anything else - including no answer at all - removes nothing.

Nothing is made writable and nothing is forced at the filesystem level: the
worktree goes through git worktree remove, the same removal orc.ai complete
uses, and a worktree that removal cannot take away stops the command with what
is left behind named. The ticket file goes last, after the worktree, the branch
and the logs, so a command that stops partway leaves the task findable, and the
same command run again after the obstruction is cleared finishes it.

One thing is left behind rather than waited for: a branch git will not delete,
because another worktree has it checked out. That refusal is git's, reported and
never overridden, with the git command that takes the branch once the other
checkout lets go. The ticket still goes, since a ticket this command can never
remove is worse than a branch a person can.

Exit codes:
  0  the task is gone, and what went with it is listed
  1  refused, or something could not be removed (which is named)
  2  usage

Flags:
  -C path            the project directory (default: the working directory), which is
                     where the mailbox, the worktree root and the logs are looked for
  -config path       the machine's config file - the server's port, cap and list of
                     projects (default ~/.config/orc.ai/config.yaml)
  -f                 past every refusal, and ask nothing
`

// taskRenameUsage is the long form of the one task command that changes a
// ticket's identity rather than its state. What a rename touches, what it
// refuses and the order it undoes itself in are worth reading before someone
// renames a ticket that has run, so they are here rather than compressed into
// taskUsage - the shape task remove chose for the same reason.
const taskRenameUsage = `Usage:
  orc.ai task rename [-C dir] [-config file] <ref> <new name>

Change a task's name where it stands. What changes is the file name, the id: in
its frontmatter, and for a ticket that has run the branch <id> and the worktree
directory <git.worktreeDir>/<id>. What never changes is a line of the body: the
"# <agent> - <run id>" submissions are the task's record, and carrying them into
a fresh ticket by hand is the thing this command replaces.

The -<8 hex> tail is kept, because that tail is the identity minted once by task
new and the name is the only part of the id a rename changes. The new file is
<new name>-<the same hex><the extension it had>, so a .task file stays a .task
file and a draft keeps its .draft and stays a draft.

An id with no such tail keeps nothing, because it was never minted: a ticket
dropped into the mailbox by hand named fix-login is renamed from the new name
alone, to sign-in.md rather than to sign-in-login.md. Eight hex characters after
the last dash is all that tells the two apart, so a hand-written id ending that
way is read as a minted one and keeps its tail.

<ref> is the task's full id, or a pattern with *, resolved across one project's
mailbox - the project the command was run in, or the one -C names - and its blocked
and active directories. Spell it <project>:<ref> to reach another project's ticket
without a cd; a bare reference is never looked for outside the project the command is
about, so a bare prefix or a bare hex tail matches nothing. A reference that matches
more than one task is refused with every id it matched, one per line: renaming the
wrong ticket is the one mistake this command cannot make for you.

<new name> follows the same rule as task new - one word containing only
[a-zA-Z0-9_-] - refused with the offending character named and never rewritten.

What is refused, every one of them before the first write:

  - a task in flight. .wip, .frozen or a run id in the name means a run has that
    path in hand, and renaming it out from under the server leaves it holding a
    path that no longer exists. The refusal names the run and points at
    "orc.ai task cancel <ref>", which is the command that ends one. A plain file
    waiting its slot in active/ is not in flight and renames like any other
    ticket.
  - a ticket in complete/, whose name is part of its history. rename resolves
    nothing there, and the branch and worktree of a finished ticket are remove's
    to take away, not a rename's to move.
  - a new name that could not be a directory name and a branch name at once: a
    leading dash, which git reads as an option, or HEAD. An id is both, and
    minting a ticket the pipeline then refuses to run is worse than refusing the
    rename.
  - a new name whose id already has a ticket in either live directory, and a
    target file standing there for any other reason. One id is one id for the
    whole mailbox: minting a duplicate would take that other ticket's branch and
    worktree under the new name. The two live directories are all it asks about:
    a name a ticket in complete/ holds is not caught, being outside what a
    rename resolves.
  - a ticket whose frontmatter id and file name disagree, which is the guard
    task send applies and the invariant a rename exists to keep true.
  - a ticket that is the whole of some other ticket's wait. depends-on is
    resolved live, by reference, so renaming the ticket a wait points at can end
    that wait and start work meant to wait. Only the whole of it refuses: a
    second unfinished dependency, or a pattern that still matches the new name,
    keeps a ticket held. The refusal names each waiting ticket and the
    references to repoint at the new id; no other ticket's frontmatter is
    edited.
  - a rename that would close a depends-on loop. A reference is a pattern, so a
    new name can land inside one held by a ticket the renamed ticket waits on,
    and the gate refuses every ticket a loop holds: each stops being claimable,
    with nothing in the ticket to say why. The refusal names the loop. A rename
    that only lets a pattern pick up one more ticket is allowed, since that is a
    longer wait and nothing more, and so is one onto a loop that is already
    there, which this rename did not close.
  - a worktree directory already standing at <git.worktreeDir>/<new id>, which
    git worktree move would walk inside of and leave git registered at a path
    nobody would guess.
  - for a ticket that has run, a branch already named <new id>, which is where
    git branch -m would have to put this one. A leftover branch is met as a
    mailbox problem, not as one of git's.

A ticket that has run takes its branch and its worktree with it: git branch -m
<old> <new>, then git worktree move. Neither rewrites a commit; one renames a ref
and the other moves a directory, with git's registration following it.

The steps run in the order that can be undone - the branch, the worktree, the id
line, the file last - and a step that fails undoes the ones before it and says
what it could not do, so the ticket a failed rename leaves is the ticket that
arrived: under its old name, with its frontmatter untouched. A worktree git
refuses to move, locked or on another filesystem, is such a failure, and git's
own reason is the reason given. The file is frozen while its frontmatter changes
and published to the new name by one rename within one directory, so no watcher
ever sees a ticket whose name and its id disagree.

The log directory keeps the old id: a rename moves the work, not the record of
the runs that made it. So status shows no logs for a renamed ticket that ran,
and task remove will not take the old directory away either - it resolves the
new id, and one it has never heard of is not an error to it. Clearing it is a
hand job.

Two things outside the file notice. A task watch follows the id it resolved when
it started, so it does not cross a rename: watching a queued ticket reports it
gone - left the queue without starting a run, exit 3 - while a watch that had
already seen a run waits out its own -timeout and then exits 4, or waits forever
when it was given none, since that is what -timeout 0 means. And the rewrite
leaves a fresh mtime, which puts a queued ticket at the back of its priority
band - the watcher claims oldest first within a band.

One thing inside the file changes besides the id line: the header is written by
the same encoder task send uses, so a comment inside the frontmatter, or a key
the header does not model, does not survive. A file with no frontmatter at all
gains the id, agent and priority lines it was missing - agent empty, which task
send fills in, and a priority the watcher reads as the default. The body does
survive: every line of it, and every "# <agent> - <run id>" submission, moves
verbatim.

Exit codes:
  0  renamed, and the new path printed
  1  refused, or a step failed and what had been done was put back (which is
     named)
  2  usage, which is also what a new name that task new would refuse gets, the
     same way that argument-shaped refusal is answered at creation

Flags:
  -C path            the project directory (default: the working directory), which is
                     where the mailbox, the worktree root and the logs are looked for
  -config path       the machine's config file - the server's port, cap and list of
                     projects (default ~/.config/orc.ai/config.yaml)
`

const approveUsage = `Usage:
  orc.ai approve [-C dir] [-config file] <ref> <agent>
  orc.ai approve [-C dir] [-config file] <ref>

Take a task out of draft. <ref> is the task's full id, or a pattern with *, in the
project the command was run in or the one -C names; <project>:<ref> names another
project's ticket. Both forms print the path the ticket ends up at, and nothing else.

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
  -C path            the project directory (default: the working directory)
  -config path       the machine's config file - the server's port, cap and list of
                     projects (default ~/.config/orc.ai/config.yaml)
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
	case "remove":
		taskRemove(rest)
	case "rename":
		taskRename(rest)
	case "show":
		taskShow(rest)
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
	machineFile, projectDir := projectFlags(fs)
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
	// The project first, then the reference within it: -C is resolved before any
	// setting is read, so nothing below can have been measured against the directory
	// the command happened to be typed in. A project that is not there and a config
	// that will not read are wrong command lines, not refused tickets: the ticket
	// never came into question.
	sel, err := selectProject(*machineFile, *projectDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai approve: %v\n", err)
		return 2
	}
	proj, ref, err := sel.refProject(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai approve: %v\n", err)
		return 2
	}
	cfg := proj.cfg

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

// taskNew creates one task draft from a name, and from the ticket's text when the
// command was handed any: the text is what a person composes, and a `task new`
// that could only ever write the template was a command no caller without an editor
// could use. See ticketBodyText for where the text comes from and what refuses it.
func taskNew(args []string) {
	fs := flag.NewFlagSet("orc.ai task new", flag.ExitOnError)
	machineFile, projectDir := projectFlags(fs)
	agent := fs.String("agent", defaultTaskAgent, "first agent to run it")
	priority := fs.Int("priority", defaultTaskPrio, "priority, 1 is highest")
	bodyPath := fs.String("body", "", "a file holding the ticket's text")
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

	// The text next, before a project is opened or an id minted: what is wrong with
	// the ticket's own words is answered first, and nothing has been written by the
	// time it is said. A refusal here leaves no draft, because a refusal here is
	// reached before the first open of the draft's file.
	text, err := ticketBodyText(*bodyPath, os.Stdin, stdinIsTerminal(os.Stdin), os.Stderr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task new: %v\n", err)
		os.Exit(2)
	}

	// The draft lands in the selected project's blocked directory, which is the whole
	// point of -C here: a ticket written from anywhere is written to one project.
	sel, err := selectProject(*machineFile, *projectDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task new: %v\n", err)
		os.Exit(2)
	}
	cfg := sel.cfg

	id, err := newTaskID(name)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task new: %v\n", err)
		os.Exit(2)
	}

	path, err := writeTaskDraftBody(cfg, id, name, *agent, *priority, text)
	if err != nil {
		log.Fatalf("orc.ai task new: %v", err)
	}
	fmt.Println(path) // stdout, so it can be used in a shell substitution
}

// maxSaneTicketBytes is the size a ticket's text may reach before `task new` says
// something about it. The number is a judgement, not a limit of any sort: 64 KiB is
// a ticket with room to argue, and a body past it is a log, a dataset or the wrong
// file pointed at by mistake.
//
// It warns and writes all of it. Truncating the ticket somebody composed is the
// quieter half of the same fault twice over - the ticket is wrong, and the file no
// longer says so - and the one remedy that works is the person reading the line and
// going to look at what they handed over.
const maxSaneTicketBytes = 64 << 10

// ticketBodyText is the text a `task new` was handed for the draft, from whichever
// of its two sources holds it, and nil when neither does - which is today's
// template, byte for byte, since a draft written at a keyboard must not have changed
// because a network caller needed a body.
//
// The sources are `-body path` and standard input, and stdin is read only when tty
// says it is not one (see stdinIsTerminal): reading a terminal waits for an EOF that
// comes only when the person gives up on the line.
//
// The rule for a command line holding both is refusal rather than precedence,
// because there is no reading of it that is not a guess about which file the caller
// meant - and the guess has to be made before the write, since the two are equally
// readable. What is counted is text rather than flags: a -body file with nothing in
// it says nothing, so a pipe beside it is one source and not two, and text that is
// empty or all whitespace is no text whichever source it came from. A caller that
// said nothing asked for the template, which is what it gets.
//
// Two things about the text itself are refused rather than fixed:
//
//   - a first line of ---, which is the frontmatter delimiter. The header is
//     written above this text, so the draft would carry a second delimiter line.
//     No reader in this program is fooled by that: ParseFrontmatter closes the
//     header at the header's own delimiter, so the ticket comes back with the
//     agent and priority this command was given and the text keeps its --- block
//     as body. What the second line costs is that the shape is then a fact only
//     about this reader - a person editing the draft, and anything outside this
//     repository that reads a leading --- block as metadata, has to settle which
//     of the two lines the header is between, and that is their convention and
//     not the file's. Escaping it would put characters in the ticket that nobody
//     typed, and a ticket is read by people as well as parsed, so the line is
//     refused with what to do about it said.
//   - nothing else. A body is markdown; only that one line can be read as anything
//     but the ticket's text.
//
// A body longer than maxSaneTicketBytes gets a line on warn - which is the caller's
// stderr, not the draft's - and is returned whole. A body of that size exactly is the
// last one said nothing about.
func ticketBodyText(bodyPath string, in io.Reader, tty bool, warn io.Writer) ([]byte, error) {
	var (
		text []byte
		from string
	)

	if bodyPath != "" {
		data, err := os.ReadFile(bodyPath)
		if err != nil {
			return nil, fmt.Errorf("-body: %w", err)
		}
		// A file holding nothing is a caller saying nothing through this flag,
		// which leaves the other flag as the one source rather than making two.
		if len(bytes.TrimSpace(data)) > 0 {
			text, from = data, "-body "+bodyPath
		}
	}

	if !tty && in != nil {
		piped, err := io.ReadAll(in)
		if err != nil {
			return nil, fmt.Errorf("standard input: %w", err)
		}
		if len(bytes.TrimSpace(piped)) > 0 {
			if from != "" {
				return nil, fmt.Errorf("-body %s and standard input both hold the ticket's text; give it one way, the file the flag names or the pipe", bodyPath)
			}
			text, from = piped, "standard input"
		}
	}

	if len(bytes.TrimSpace(text)) == 0 {
		return nil, nil
	}

	if opensOnFrontmatter(text) {
		return nil, fmt.Errorf("%s opens with ---, which is a task file's frontmatter delimiter: this command writes the ticket's own header above its text, so the draft would carry a second delimiter line and every reader after it would be left guessing which pair of them the header sits between. Start the text with the ticket's title or its description, not with ---.", from)
	}

	if len(text) > maxSaneTicketBytes {
		fmt.Fprintf(warn, "orc.ai task new: warning: %s holds %d bytes, past the %d a ticket sensibly runs to; all of it is written, nothing is dropped - check this is the text you meant\n",
			from, len(text), maxSaneTicketBytes)
	}
	return text, nil
}

// opensOnFrontmatter reports whether text's first line is the frontmatter delimiter:
// "---" with or without a CR before the newline, which is exactly the line
// ParseFrontmatter reads as one - a rule wider than that would refuse a horizontal
// rule, and one narrower would let the delimiter through on a body written under
// Windows. A text that is only --- and no newline is refused with the rest because it
// is the same first line: the Plan section goes under the text, so the file has a
// newline after it either way. See ticketBodyText for why the line is refused rather
// than escaped, and for what a draft carrying it would and would not be misread as.
func opensOnFrontmatter(text []byte) bool {
	line, _, _ := bytes.Cut(text, []byte("\n"))
	return strings.TrimSuffix(string(line), "\r") == "---"
}

// stdinIsTerminal answers whether a command's standard input is the keyboard behind
// the line, which is what tells `task new` whether reading it would wait for a
// person rather than for the end of a pipe.
//
// The check is the one the standard library offers without a dependency: a
// character device is the terminal, and a pipe, a file and a socket are not. It has
// one false positive worth naming - /dev/null is a character device, so a process
// started with no stdin at all reads as though it had a terminal - and that answers
// the right question anyway: /dev/null holds no text, and the draft a caller with no
// text asked for is the template. An input that cannot be asked about at all is
// treated the same way, as the answer that reads nothing.
func stdinIsTerminal(in *os.File) bool {
	fi, err := in.Stat()
	if err != nil {
		return true
	}
	// ModeCharDevice rather than a comparison against ModeType, because a character
	// device carries ModeDevice with it and the two together are not equal to either
	// one alone.
	return fi.Mode()&os.ModeCharDevice != 0
}

// taskSend hands a blocked task to an agent.
func taskSend(args []string) {
	fs := flag.NewFlagSet("orc.ai task send", flag.ExitOnError)
	machineFile, projectDir := projectFlags(fs)
	fs.Usage = func() { fmt.Fprint(os.Stderr, taskUsage) }
	fs.Parse(args)

	if fs.NArg() != 2 {
		fmt.Fprintln(os.Stderr, "orc.ai task send: needs a task and an agent")
		fs.Usage()
		os.Exit(2)
	}
	arg, agent := fs.Arg(0), fs.Arg(1)

	sel, err := selectProject(*machineFile, *projectDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task send: %v\n", err)
		os.Exit(2)
	}
	proj, ref, err := sel.refProject(arg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task send: %v\n", err)
		os.Exit(2)
	}
	cfg := proj.cfg

	to, err := sendTask(cfg, ref, agent)
	if err != nil {
		// A reference that matches nothing is a mistyped argument, and a mistyped argument
		// has always cost 2 rather than the 1 a refused ticket costs; every other refusal is
		// the state of a real file, and the frozen ones leave that file in active/ with the
		// way out written in the error, which is the whole of what a person needs.
		var unresolved *refUnresolved
		if errors.As(err, &unresolved) {
			fmt.Fprintf(os.Stderr, "orc.ai task send: %v\n", err)
			os.Exit(2)
		}
		log.Fatalf("orc.ai task send: %v", err)
	}
	fmt.Println(to)
}

// sendTask hands the plain ticket ref points at to agent: the same three steps
// taskSend runs, in the same order, with the same refusal for a ticket in a state
// that cannot be sent. It is the command minus the terminal, so the operator
// surface can send a ticket and get the answer as text instead of as a process
// that exited.
//
// Freeze first: the header changes on the way in, already inside the watched
// directory, and the unfreeze is the one event that starts the run. Nothing is
// ever rewritten while it sits where a person is working. A step that fails after
// the freeze leaves the ticket frozen and says so, naming the file and the way out;
// nothing here silently moves it back, because a half-sent ticket is a thing a
// person has to be able to see.
func sendTask(cfg *OrcAiConfig, ref, agent string) (string, error) {
	exts := cfg.Mailbox.TaskExt

	m, err := resolveOne([]string{cfg.Mailbox.Blocked}, ref, exts)
	if err != nil {
		return "", &refUnresolved{err}
	}
	from := m.Path
	switch {
	case strings.HasSuffix(from, task.DraftSuffix):
		return "", fmt.Errorf("%s is still a draft; rename it to %s to send it, or approve it with an agent, which sends it as it approves",
			filepath.Base(from), task.Stem(from, exts)+taskFileExt(from, exts))
	case strings.HasSuffix(from, task.WIPSuffix):
		return "", fmt.Errorf("%s is running; stop it first", task.Stem(from, exts))
	case strings.HasSuffix(from, task.FrozenSuffix):
		return "", fmt.Errorf("%s is being edited; try again", task.Stem(from, exts))
	}

	frozen, err := freeze(from, cfg.Mailbox.Active, "", exts)
	if err != nil {
		return "", err
	}
	if err := setTaskAgent(frozen, agent, exts); err != nil {
		return "", fmt.Errorf("%v; %s is frozen; fix it by hand, or move it back to %s", err, frozen, cfg.Mailbox.Blocked)
	}
	to, err := unfreeze(frozen, plainName(frozen, exts))
	if err != nil {
		return "", fmt.Errorf("%v; %s is frozen; rename it to start the run", err, frozen)
	}
	return to, nil
}

// refUnresolved marks the refusal that is about the reference and not about a ticket: no
// file matched, so nothing was read and nothing moved. The CLI costs 2 for that, because a
// reference that matches nothing is a mistyped argument, and the two codes mean different
// things to whoever is reading a script's exit status. The operator surface has no exit
// status, so it reads the flag off the error instead of the code behind it.
type refUnresolved struct{ err error }

func (e *refUnresolved) Error() string { return e.err.Error() }
func (e *refUnresolved) Unwrap() error { return e.err }

// setTaskAgent rewrites a task file in place with a new agent, which is all `task
// send` writes: the body and the rest of the header are copied verbatim, and the id is
// settled as setTaskHeader settles it for every rewrite of a ticket a person has had
// their hands on.
func setTaskAgent(path, agent string, exts []string) error {
	return setTaskHeader(path, exts, func(h *task.Header) { h.Agent = agent })
}

// setTaskHandoff is the hand-off's rewrite: the agent the workflow sent the ticket to
// and the ticket's decision count as that hand-off leaves it, in the one pass over a
// file that is already frozen.
//
// The count travels here because it is the cap on the next hand-off, and the next
// hand-off may be decided by a server that has never seen this ticket: the number has
// to be in the file before the ticket is published for the run that follows.
func setTaskHandoff(path, agent string, decisions int, exts []string) error {
	return setTaskHeader(path, exts, func(h *task.Header) {
		h.Agent = agent
		h.Decisions = decisions
	})
}

// setTaskDecisions writes a ticket's decision count and nothing else, for the decided
// hand-off that left the ticket where it was and so had no move to carry the number
// with. See recordDecisions in workflow.go.
func setTaskDecisions(path string, decisions int, exts []string) error {
	return setTaskHeader(path, exts, func(h *task.Header) { h.Decisions = decisions })
}

// setTaskHeader rewrites a task file in place with whatever edit says of the header.
// The body is copied verbatim, as is every field the edit does not touch.
//
// It also settles the id. A task's id is minted once, by task new, and written to
// the frontmatter and the file name in the same moment; nothing is allowed to change
// it afterwards, so the two always say the same thing. This is where that is made
// true rather than assumed, because these rewrites are the first write a ticket gets
// after a person has had their hands on it:
//
//   - no id at all: a file written by hand, or one whose frontmatter was replaced.
//     Take it from the name, which is what the first save would have written.
//   - an id that is not the name: the file was renamed, or its frontmatter was, and
//     there is no safe guess about which is the real task. Stop, with the file frozen
//     and the reason said out loud, rather than run one task under another's name.
func setTaskHeader(path string, exts []string, edit func(*task.Header)) error {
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

	edit(&header)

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

// writeTaskDraft writes a draft holding today's template: the form every caller
// that has no ticket text to give wants, and the one a person at a keyboard gets.
func writeTaskDraft(cfg *OrcAiConfig, id, name, agent string, priority int) (string, error) {
	return writeTaskDraftBody(cfg, id, name, agent, priority, nil)
}

// writeTaskDraftBody writes <id><ext>.draft in the configured blocked directory,
// <ext> the mailbox's first task extension - a draft has to be a task file the moment
// it is sent - holding text as the ticket's words: the frontmatter above them, the
// ## Plan section below them, and nothing of them changed. An empty text is the
// template rather than an empty ticket, which is what makes a caller that handed over
// nothing indistinguishable from a draft written by hand.
//
// It refuses to overwrite a file, which should only happen if the random suffix
// collides, and it is all of it or none of it by the route the other task commands
// already use for a partial publish: the bytes go to <id><ext>.frozen - the editing
// name, which no watcher acts on - and unfreeze renames it to the draft, one rename
// within one directory, which is the moment the draft exists. A command that dies
// halfway therefore leaves a frozen file and never a half-written draft, and every
// path out of here takes that frozen file with it, so what a failed `task new` leaves
// is the mailbox that had no draft in it.
//
// freeze itself is not the way in: it renames a file that already exists, and a new
// draft has no file yet to take out of circulation. What is borrowed is the name and
// the publish, which is the half that makes the write atomic.
func writeTaskDraftBody(cfg *OrcAiConfig, id, name, agent string, priority int, text []byte) (string, error) {
	dir := cfg.Mailbox.Blocked
	ext := cfg.Mailbox.TaskExt[0]
	path := filepath.Join(dir, id+ext+task.DraftSuffix)
	frozen := filepath.Join(dir, id+ext+task.FrozenSuffix)

	body := text
	if len(bytes.TrimSpace(body)) == 0 {
		var err error
		body, err = task.NewTicketBody(task.TicketData{
			ID:       id,
			Name:     name,
			Agent:    agent,
			Priority: priority,
			Now:      time.Now(),
		})
		if err != nil {
			return "", err
		}
	} else {
		body = task.WithPlan(body)
	}

	data, err := task.Encode(task.Header{ID: id, Agent: agent, Priority: priority}, body)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}

	f, err := os.OpenFile(frozen, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("%s is already being edited", frozen)
		}
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(frozen)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(frozen)
		return "", err
	}

	to, err := unfreeze(frozen, filepath.Base(path))
	if err != nil {
		// The publish refused - a draft is standing at the name, which is the one
		// thing O_EXCL on the frozen name could not see. Nothing of this command is
		// left to be found: the draft that could not be published whole is a draft
		// that was never made.
		os.Remove(frozen)
		return "", err
	}
	return to, nil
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
	machineFile, projectDir := projectFlags(fs)
	fs.Usage = func() { fmt.Fprint(os.Stderr, taskUsage) }
	fs.Parse(args)

	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "orc.ai task cancel: needs a task reference")
		fs.Usage()
		os.Exit(2)
	}
	arg := fs.Arg(0)

	sel, err := selectProject(*machineFile, *projectDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task cancel: %v\n", err)
		os.Exit(2)
	}
	// A run belongs to the project its ticket is in, so `<project>:<ref>` stops the run
	// over there - the container, the daemon and the mailbox all come from that
	// project's config.
	proj, ref, err := sel.refProject(arg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task cancel: %v\n", err)
		os.Exit(2)
	}
	cfg := proj.cfg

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

// taskRemove is the "task remove" subcommand: the way to get rid of a ticket
// that is not wanted - written by mistake, superseded, finished and no longer
// worth keeping - without leaving its log directory, its worktree and its
// branch behind. It is the other end of approve: one verb turns a draft into
// work, this one takes work away.
//
// Unlike complete it never merges, never checks a tree and never moves a
// ticket: it deletes, which is why the refusals below are the command and why
// -f is the only thing that gets past them.
func taskRemove(args []string) {
	fs := flag.NewFlagSet("orc.ai task remove", flag.ExitOnError)
	machineFile, projectDir := projectFlags(fs)
	force := fs.Bool("f", false, "past every refusal, and ask nothing")
	fs.Usage = func() { fmt.Fprint(os.Stderr, taskRemoveUsage) }
	fs.Parse(args)

	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "orc.ai task remove: needs a task reference")
		fs.Usage()
		os.Exit(2)
	}

	sel, err := selectProject(*machineFile, *projectDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task remove: %v\n", err)
		os.Exit(2)
	}
	// The worktree, the branch and the log directory are the ones that project's
	// config names, so a prefixed reference takes the pieces of the project it names.
	proj, ref, err := sel.refProject(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task remove: %v\n", err)
		os.Exit(2)
	}
	cfg := proj.cfg

	code, err := removeTask(cfg, ref, *force, os.Stdin, os.Stdout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task remove: %v\n", err)
	}
	os.Exit(code)
}

// removal is the plan one `task remove` carries out: the ticket and everything
// that belongs to it, worked out in full before anything is deleted, so the
// question can name the whole of it and the deletion can run in one order. An
// empty field is a thing that is not there - a draft has no worktree, a mailbox
// with agent.logDir unset has no log directory - and says so in the question
// and in the report alike.
type removal struct {
	id       string
	file     string // the ticket, in whichever of the three mailbox directories it resolved
	dir      string // that directory, for the complete/ refusal
	worktree string // <git.worktreeDir>/<id>, when that directory is there
	branch   bool   // git has a branch named <id>
	logs     string // <agent.logDir>/<id>, when that directory is there
	repo     string // the repository the worktree and the branch live in; "" when there is no git here at all
}

// removeTask removes the task ref points at and everything that belongs to it.
//
// The order is the whole design, so it is stated once, here: resolve, refuse
// what must not be touched, collect what will go, ask, then take the worktree,
// the branch, the log directory and the ticket - in that order, the file last.
// Everything that can be refused is refused before a thing is deleted, and
// every step that can fail afterwards fails with the ticket still in place, so
// the task is either gone or findable and the same command finishes it.
func removeTask(cfg *OrcAiConfig, ref string, force bool, in io.Reader, out io.Writer) (int, error) {
	return removeTaskAsking(cfg, ref, force, in, out)
}

// removeTaskNoAsk is the removal without the question: every refusal removeTask makes
// before it asks still happens, and what would have been asked is simply not asked.
//
// It exists for the operator endpoint, where there is nobody to answer a prompt and an
// answer typed into a chat window a minute later is not consent to a deletion the tool
// already made. The caller that means to delete says so with force; the caller that does
// not gets the plan back, which names the ticket, its worktree and its branch, and says
// what force would take with it.
func removeTaskNoAsk(cfg *OrcAiConfig, ref string, force bool, out io.Writer) (int, error) {
	return removeTaskAsking(cfg, ref, force, nil, out)
}

// removeTaskAsking is removeTask with the question's reader as an argument, so the two
// ways a removal is asked for - a terminal, and a message - are one implementation. A nil
// in is the one difference: no question, and no answer to wait for.
func removeTaskAsking(cfg *OrcAiConfig, ref string, force bool, in io.Reader, out io.Writer) (int, error) {
	exts := cfg.Mailbox.TaskExt

	// The one resolver every task command uses, over the three directories a
	// ticket can sit in: a remove is asked for by a person who has the id, or a
	// pattern, and no idea which end of the mailbox the ticket is at.
	match, err := resolveOne([]string{cfg.Mailbox.Blocked, cfg.Mailbox.Active, cfg.Mailbox.Complete}, ref, exts)
	if err != nil {
		return 1, err
	}

	// In flight, and -f changes nothing here: this command never stops a run.
	if err := inFlightRefusal(match.Path, exts); err != nil {
		return 1, err
	}

	plan, err := planRemoval(cfg, match)
	if err != nil {
		return 1, err
	}

	// The worktree is the only copy of whatever is in it, so its uncommitted
	// files are named - and the removal refused - before anything is asked.
	if plan.worktree != "" && !force {
		files, err := dirtyFiles(plan.worktree)
		if err != nil {
			return 1, err
		}
		if len(files) > 0 {
			return 1, fmt.Errorf("the worktree at %s has uncommitted changes: %s; commit them, discard them, or pass -f to remove %s with them still in it",
				plan.worktree, strings.Join(files, ", "), plan.id)
		}
	}

	// A completed ticket is the record of work that is in main. The work
	// survives its removal; the reason for the work does not, which is why this
	// one needs -f and a draft does not.
	if plan.dir == cfg.Mailbox.Complete && !force {
		return 1, fmt.Errorf("%s is in %s: its work is in main, and the ticket is the record of what was done and why; pass -f to remove it anyway",
			plan.id, cfg.Mailbox.Complete)
	}

	if !force && in != nil {
		yes, err := confirmRemove(in, out, plan)
		if err != nil {
			return 1, err
		}
		if !yes {
			return 1, fmt.Errorf("%s was not removed: the answer was no", plan.id)
		}
	}
	if !force && in == nil {
		// The question nobody is there to answer. The plan is the answer: the same list
		// the terminal would have been shown, and the one word that says it may go.
		fmt.Fprintf(out, "%s was not removed: nothing was there to answer whether it should go. It would take:\n", plan.id)
		writeRemovalPlan(out, plan)
		fmt.Fprintf(out, "Send the removal again with force to take them.\n")
		return 1, nil
	}

	return carryOut(plan, force, out)
}

// planRemoval collects what belongs to the task, touching nothing.
//
// The two git questions are separate because their answers do not always come
// from the same place: git.worktreeDir names the worktree's home whether or not
// a repository can be found, and the repository is what removing anything of
// git's needs. A mailbox with no repository and no worktree directory has
// nothing of git's at all - a draft, most often - and removing it is a file.
// What is not survivable is a worktree directory whose repository is gone: the
// tree is there, and nothing but git can take it away.
func planRemoval(cfg *OrcAiConfig, match task.Match) (removal, error) {
	plan := removal{id: match.ID, file: match.Path, dir: match.Dir}
	if dir := taskLogDir(cfg, match.ID); dir != "" && isDir(dir) {
		plan.logs = dir
	}

	// The tree is looked for first, and on its own: git.worktreeDir names its home
	// with no help from a repository, so a tree sitting on disk belongs in the plan
	// whatever the config says about where the code lives. Skipping the lookup
	// because the repository is unknown would report the ticket gone and leave
	// that tree standing behind it.
	root, rootErr := worktreeRoot(cfg)
	if rootErr == nil && isDir(filepath.Join(root, match.ID)) {
		plan.worktree = filepath.Join(root, match.ID)
	}

	repo, repoErr := taskRepo(cfg)
	if repoErr != nil {
		if plan.worktree != "" {
			return removal{}, fmt.Errorf("the worktree at %s belongs to a repository that cannot be found: %v", plan.worktree, repoErr)
		}
		return plan, nil
	}
	plan.repo = repo

	exists, err := branchExists(repo, match.ID)
	if err != nil {
		return removal{}, err
	}
	plan.branch = exists
	return plan, nil
}

// taskRepo is the repository a task command takes git's things - a worktree, a
// branch - from, and the reason there is none to take them from. A removal
// deletes those things and a rename moves them; both ask the same question
// first. An empty docker.workDir means no repository was ever configured, and
// the question is not put to git: git with an empty -C directory answers for the
// current one, which is whatever repository the command happened to be run from.
// Everything of git's in a task command is gated on this answer, so an unset
// workDir asks git nothing at all rather than pruning, renaming or deleting
// somewhere it has no business.
func taskRepo(cfg *OrcAiConfig) (string, error) {
	if strings.TrimSpace(cfg.Docker.WorkDir) == "" {
		return "", errors.New("docker.workDir is unset")
	}
	return repoRoot(cfg.Docker.WorkDir)
}

// carryOut takes the planned things away in the order that leaves the task
// findable: the worktree, the branch, the logs, and the ticket last.
//
// A worktree that git will not remove stops the command outright - the tree is
// what everything else here was collected for, and half a removal with the tree
// still standing is no removal. A branch git will not delete is a different
// shape of failure: the task is off the tree and out of the mailbox either
// way, so it is named on the way out and the exit code says the command did not
// finish cleanly. That is git's own refusal, the branch checked out in another
// worktree, reported rather than overridden: this command does not reach into
// someone else's checkout.
//
// Which is why the ticket still goes when the branch stays. Stopping there
// would leave a ticket that can never be removed by this command for as long as
// someone else holds the branch, and the branch is the one leftover that has a
// git command of its own, so the message says what survived and names it.
//
// Every message that follows a step which did its work says what is left, never
// "nothing else was removed": the line above it has just said otherwise.
func carryOut(plan removal, force bool, out io.Writer) (int, error) {
	code := 0
	if plan.worktree != "" {
		if err := removeTaskWorktree(plan.repo, plan.worktree, force); err != nil {
			return 1, fmt.Errorf("the worktree at %s was not removed: %v; nothing else was removed and the ticket is still at %s - clear what git is refusing and run this again",
				plan.worktree, err, plan.file)
		}
		fmt.Fprintf(out, "orc.ai task remove: worktree %s removed\n", plan.worktree)
	}

	if plan.repo != "" {
		// Forget registrations whose directories are gone - a hand-deleted tree -
		// so the branch deletion below is not refused for a tree that is not
		// there, the way complete's cleanup does it.
		if err := pruneTaskWorktrees(plan.repo); err != nil {
			if plan.worktree != "" {
				// The tree went above, and was reported going, so what is left is
				// named rather than counted as nothing.
				return 1, fmt.Errorf("git worktree prune: %v; the worktree is gone and the branch, the logs and the ticket are still there - the ticket is at %s, so clearing what git is refusing and running this again finishes the removal",
					err, plan.file)
			}
			return 1, fmt.Errorf("git worktree prune: %v; nothing else was removed and the ticket is still at %s - clear what git is refusing and run this again",
				err, plan.file)
		}
		if plan.branch {
			if err := deleteTaskBranch(plan.repo, plan.id, true); err != nil {
				// Git's refusal, with the only handle left named: once the ticket is
				// gone this command cannot be pointed at the branch again, so the
				// git command that finishes the job is said out loud.
				fmt.Fprintf(out, "orc.ai task remove: branch %s was not deleted: %v; the ticket still goes, so this command cannot be pointed at the branch again - take it with `git -C %s branch -D %s` once whatever has it checked out lets go\n",
					plan.id, err, plan.repo, plan.id)
				code = 1
			} else {
				fmt.Fprintf(out, "orc.ai task remove: branch %s deleted\n", plan.id)
			}
		}
	}

	if plan.logs != "" {
		if err := os.RemoveAll(plan.logs); err != nil {
			return 1, fmt.Errorf("the log directory %s was not removed: %v; the ticket is still at %s and everything already taken is gone - clear what is refusing the directory and run this again to finish",
				plan.logs, err, plan.file)
		}
		fmt.Fprintf(out, "orc.ai task remove: logs %s removed\n", plan.logs)
	}

	// The file last: until this moment the task resolves to the same reference
	// it did before, so every failure above left it findable, and a rerun finds
	// the work still to do.
	if err := os.Remove(plan.file); err != nil {
		return 1, fmt.Errorf("the ticket %s was not removed: %v", plan.file, err)
	}
	fmt.Fprintf(out, "orc.ai task remove: ticket %s removed\n", plan.file)
	return code, nil
}

// inFlightRefusal is remove's answer to a task a container may be writing to.
// Three shapes say so, the same three the watcher and the cancel read out of a
// name: .wip, .frozen, and a run id carried between the task id and the
// extension.
//
// It is a refusal and never a stop, with -f or without. Stopping a run is task
// cancel's one job; a remove that acquired a second way to do it would be a
// second way to leave a frozen ticket behind a container, and the removal path
// is one thing that only ever deletes what nothing is writing to. So the
// refusal names the run when the name carries one, and points at the command
// that ends it.
func inFlightRefusal(path string, exts []string) error {
	run := task.RunFromName(path, exts)
	frozen := strings.HasSuffix(path, task.FrozenSuffix)
	if !strings.HasSuffix(path, task.WIPSuffix) && !frozen && run == "" {
		return nil
	}

	id := task.Stem(path, exts)
	what := "a run may still be writing to it"
	extra := ""
	switch {
	case run != "":
		what = "run " + run + " may still be writing to it"
	case frozen:
		// A claim freezes the name the run is in, so a frozen file with no run id
		// in it is frozen by an edit, not by a claim - and cancel answers that one
		// with "nothing to cancel". The command is still the pointer, because a
		// freeze can be a claim that had its run id taken off it; the aside says
		// what to do when it is not, and is parenthesised so the shared tail - the
		// ticket comes off once that is done - reads as belonging to the command.
		what = "it is frozen, mid-claim or mid-edit"
		extra = " (or let the edit finish, if nothing claimed it)"
	}
	return fmt.Errorf("%s is in flight: %s; task remove never stops a run, not even with -f; run `orc.ai task cancel %s`%s and remove the ticket once that has finished",
		id, what, id, extra)
}

// confirmRemove asks once, naming the task and everything that will go with it,
// and reads the answer from in. -f skips it entirely, so this is the one place
// a remove ever asks, and the only non-interactive form of the command is -f.
//
// The answer is yes or no: "y" and "yes", in either case, mean yes, and anything
// else means no. An input that gives no answer at all - a pipe with nothing on
// it, a command run from a script with no terminal behind it - is a no with the
// reason said out loud, because a remove that got no answer is a remove that did
// not happen, not a success.
func confirmRemove(in io.Reader, out io.Writer, plan removal) (bool, error) {
	fmt.Fprintf(out, "remove task %s?\n", plan.id)
	writeRemovalPlan(out, plan)
	fmt.Fprint(out, "[y/N] ")

	line, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && line == "" {
		if errors.Is(err, io.EOF) {
			return false, fmt.Errorf("no answer was given; %s was not removed - pass -f to remove without asking", plan.id)
		}
		return false, err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true, nil
	}
	return false, nil
}

// writeRemovalPlan is the list behind the removal question: the ticket and everything
// of the task's that would go with it, one column-aligned line each, with the rows for
// things that are not there left out.
//
// It is its own function because two callers show the same list: the question at a
// terminal, and the answer that says nobody was there to ask it - where the list is not a
// prelude to a deletion but the whole of what the caller gets back.
func writeRemovalPlan(out io.Writer, plan removal) {
	fmt.Fprintf(out, "  ticket   %s\n", plan.file)
	if plan.worktree != "" {
		fmt.Fprintf(out, "  worktree %s\n", plan.worktree)
	}
	if plan.branch {
		fmt.Fprintf(out, "  branch   %s\n", plan.id)
	}
	if plan.logs != "" {
		fmt.Fprintf(out, "  logs     %s\n", plan.logs)
	}
}

// taskLogDir is the log directory a task's runs write to: <agent.logDir>/<id>,
// one directory per task, the way runLogPath lays it out and from the same
// root. The empty string is agent.logDir unset, which is a mailbox whose runs
// save nothing - and so, a task with no log directory to remove, which is not an
// error.
func taskLogDir(cfg *OrcAiConfig, id string) string {
	root := taskLogRoot(cfg)
	if root == "" {
		return ""
	}
	return filepath.Join(root, id)
}

// taskRename is the "task rename" subcommand. A task's name is fixed at creation
// and names are what people get wrong: a typo, a task that turned out to be about
// something else, two drafts whose names are indistinguishable. The only remedy
// before this was a new ticket with the content carried across by hand, which
// loses the submissions - and the submissions are the task's record. This changes
// the name and moves the record with it.
//
// What it changes is the file and the id: in its frontmatter, plus the branch and
// the worktree directory of a ticket that has run. What it never changes is a
// line of the body, a commit, or the -<8 hex> tail that makes the id unique.
//
// It is refused, nothing written, for a task in flight, for a ticket in
// complete/, for a new name that could not be a branch and a directory name, for
// an id another ticket already answers to, and for either of the two things a
// rename does to a depends-on reference - the waits that name the retired id, and
// the loops a new name can close. Both because a reference is resolved live, by
// pattern, at every look the watcher takes: renaming a task changes what every
// reference in the mailbox can find. See taskRenameUsage for the whole of it.
func taskRename(args []string) {
	fs := flag.NewFlagSet("orc.ai task rename", flag.ExitOnError)
	machineFile, projectDir := projectFlags(fs)
	fs.Usage = func() { fmt.Fprint(os.Stderr, taskRenameUsage) }
	fs.Parse(args)

	if fs.NArg() != 2 {
		fmt.Fprintln(os.Stderr, "orc.ai task rename: needs a task and a new name")
		fs.Usage()
		os.Exit(2)
	}

	// A name task new would refuse is a wrong command line rather than a refused
	// ticket, and task new answers it with the usage code. This is the same check
	// renameTask applies to the name it builds the new id from - nothing is
	// written either way - made here as well so the exit code matches the command
	// that minted the name in the first place.
	if _, err := task.Slug(fs.Arg(1)); err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task rename: %v\n", err)
		os.Exit(2)
	}

	sel, err := selectProject(*machineFile, *projectDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task rename: %v\n", err)
		os.Exit(2)
	}
	// A rename changes what every depends-on reference in that project can find, which
	// is why it resolves in one project and no other.
	proj, ref, err := sel.refProject(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task rename: %v\n", err)
		os.Exit(2)
	}
	cfg := proj.cfg

	to, err := renameTask(cfg, ref, fs.Arg(1))
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task rename: %v\n", err)
		os.Exit(1)
	}
	fmt.Println(to) // stdout, so it can be used in a shell substitution
}

// mintedTail is the uniqueness tail task new sticks on a slug - four random bytes
// in hex, preceded by the dash - and it is the whole of a task's identity: minted
// once, never reissued, and the one part of the id a rename does not change.
//
// It is matched at the end of the old id rather than taken from the last dash, so
// that a ticket which never went through task new keeps nothing it was never
// minted. `fix-login` renamed to `sign-in` is `sign-in.md`, not `sign-in-login.md`;
// `ran-once-1a2b3c4d` renamed to `ran-twice` is `ran-twice-1a2b3c4d.md`, the tail
// it answers to in the mailbox, in git and in the log directory coming along.
//
// A hand-written id ending in eight hex characters is indistinguishable from a
// minted one, and is kept on that reading: the tail is what it looks like, and a
// rename that silently dropped it would be renaming the identity, which is the one
// thing this command promises not to do.
var mintedTail = regexp.MustCompile(`-[0-9a-f]{8}$`)

// renameTask renames the task ref points at and hands back the path it ends up at.
//
// Everything is worked out before a thing is written - the new id, the new file
// name, whether there is a branch and a worktree to move - and the steps are then
// taken in the order that can be undone, each one pushed as the thing that undoes
// it. A step that fails unwinds the ones behind it and reports what it could not
// do, so the ticket a failed rename leaves is the ticket that arrived: under its
// old name, with its frontmatter untouched.
//
// The file goes last, and frozen while its frontmatter changes. That is the order
// freeze and unfreeze exist for - nothing is ever rewritten under a name a watcher
// acts on - and it means the rename is one publish: the frozen file either becomes
// the new name or goes back to the old one.
func renameTask(cfg *OrcAiConfig, ref, name string) (string, error) {
	exts := cfg.Mailbox.TaskExt
	dirs := []string{cfg.Mailbox.Blocked, cfg.Mailbox.Active}

	m, err := resolveOne(dirs, ref, exts)
	if err != nil {
		// The one case in which "no task matches" is not the whole answer: finished
		// tickets are there, and this command declines them on purpose. The reference
		// is resolved against complete/ only after blocked and active came up empty,
		// so a reference that matched two live tickets is still refused with the two
		// ids, and not with someone else's reason.
		//
		// One match or several, the answer is the same. Several used to fall through
		// to that "no task matches", which sent a person looking for a ticket sitting
		// in the mailbox with nothing the wrong name about it.
		if live, rerr := task.Resolve(dirs, ref, exts); rerr == nil && len(live) == 0 {
			if done, _ := task.Resolve([]string{cfg.Mailbox.Complete}, ref, exts); len(done) > 0 {
				ids := make([]string, 0, len(done))
				for _, m := range done {
					ids = append(ids, m.ID)
				}
				if len(done) == 1 {
					return "", fmt.Errorf("%s is in %s: a finished ticket's name is part of its history, and rename does not touch it",
						ids[0], cfg.Mailbox.Complete)
				}
				return "", fmt.Errorf("%s are each in %s: a finished ticket's name is part of its history, and rename does not touch any of them",
					strings.Join(ids, ", "), cfg.Mailbox.Complete)
			}
		}
		return "", err
	}
	from, oldID, dir := m.Path, m.ID, m.Dir

	// A name that belongs to a run is not this command's to change.
	if err := notRenameable(from, exts); err != nil {
		return "", err
	}

	// The same rule task new applies, and the same treatment: checked, never
	// rewritten, so what a rejected name gets back is the character that was wrong.
	checked, err := task.Slug(name)
	if err != nil {
		return "", err
	}

	// The uniqueness tail comes off the name being renamed, which is where it was
	// minted: the tail is the identity and the name is the only part of the id
	// this changes. It is kept when it is the tail task new mints and for nothing
	// else, because a ticket that never went through task new has no tail to keep -
	// the second half of `fix-login` is the second half of its name, and gluing it
	// onto the new name would hand back `sign-in-login` to someone who asked for
	// `sign-in`. Whatever follows the id in the file's name - its extension, and
	// .draft for a draft - follows the new id either way, so a draft stays a draft
	// and a .task file stays a .task file. (A run id cannot be among them: a name
	// wearing one was refused above.)
	newID := checked + mintedTail.FindString(oldID)

	tail, ok := strings.CutPrefix(filepath.Base(from), oldID)
	if !ok {
		// Cannot happen for anything the resolver matched - a name is its id plus
		// the extension and the state suffixes - but a name this command cannot
		// read is not a name to build another one out of.
		return "", fmt.Errorf("%s does not begin with the task id %q, so there is no new name to build from it",
			filepath.Base(from), oldID)
	}
	if newID == oldID {
		return "", fmt.Errorf("%s is already named %s: rename needs a name that is not the one it has", oldID, checked)
	}

	// The new id is a directory name and a branch name before it is anything
	// else, so it goes through the check every run puts an id through before
	// joining it onto the worktree root or handing it to git as a branch. task
	// new cannot reach an id this helper refuses - its name is one argument and
	// the flag package stops parsing at the first positional - but a rename's new
	// name always follows the reference, so a leading dash arrives here as a name
	// rather than as an option, and Slug lets it through. Minting such a ticket is
	// worse than refusing it: the next run turns it away, and `task remove` on it
	// reads the id as a flag.
	if _, err := safeTaskID(newID); err != nil {
		return "", err
	}

	// A target that exists is refused here, before a branch is renamed. Two
	// questions, because two things can be in the way: the resolver answers for
	// every name the id can wear - the plain ticket, a draft, a name a run wears -
	// and the stat covers a file of that name that is no task at all, which the
	// rename onto it would have to fail on anyway.
	//
	// The resolver is asked about both live directories rather than only the one
	// this ticket stands in, because the id is what collides and it is one id for
	// the whole mailbox: a draft renamed to the name of queued work would mint the
	// duplicate and then move that other ticket's branch and worktree under it.
	target := filepath.Join(dir, newID+tail)
	if taken, err := task.Resolve(dirs, newID, exts); err != nil {
		return "", err
	} else if len(taken) > 0 {
		return "", fmt.Errorf("%s is taken: %s already answers to that id", newID, taken[0].Path)
	}
	if _, err := os.Stat(target); err == nil {
		return "", fmt.Errorf("%s already exists", target)
	}

	// The guard task send relies on - the id in the frontmatter and the id in the
	// name say the same thing - is what this has to keep true. Asked before the
	// first write, so a ticket whose two ids disagree is refused rather than
	// renamed into a third.
	if err := taskIDMismatch(from, oldID); err != nil {
		return "", err
	}

	// The last two refusals, and the ones with consequences beyond this ticket. A rename
	// changes what a task is called, and depends-on points at tasks by name, by pattern,
	// resolved at every look the watcher takes. So the new name both retires a name
	// other tickets wait on and mints one their patterns can pick up, and each of those
	// has a refusal of its own.
	if waiters, err := freedDependents(cfg, from, oldID, newID); err != nil {
		return "", err
	} else if len(waiters) > 0 {
		who := make([]string, 0, len(waiters))
		for _, w := range waiters {
			// A draft is named as one because it cannot be claimed: its wait ends at
			// the approve rather than at the next tick, and a message that said the
			// watcher would start it would be describing a different ticket.
			state := "depends-on"
			if w.draft {
				state = "draft, depends-on"
			}
			who = append(who, fmt.Sprintf("%s (%s: %s)", w.ticket, state, strings.Join(w.refs, ", ")))
		}
		return "", fmt.Errorf("renaming %s to %s would end the wait of %s: that id is the whole of what each one waits on, and every reference named would then name nothing, which holds a ticket to no one - so a ticket in active/ becomes claimable on the spot, and a draft as soon as somebody approves it. This command renames one ticket and never edits another's frontmatter: repoint the references named at %s first, or leave the name alone",
			oldID, newID, strings.Join(who, ", "), newID)
	}

	// And the other direction, which closes a loop rather than opening a wait: the
	// gate refuses every ticket in a depends-on loop, so a rename that lands a new
	// name inside a pattern held by something the renamed ticket waits on leaves each
	// ticket in that loop unclaimable.
	if loop, err := renameClosesLoop(cfg, from, oldID, newID); err != nil {
		return "", err
	} else if len(loop) > 0 {
		return "", fmt.Errorf("renaming %s to %s would leave the mailbox with a loop in its depends-on (%v), and the gate refuses every ticket a loop holds: each one in it would stop being claimable, and nothing in the ticket would say why. This command renames one ticket and never edits another's frontmatter: pick a new name no reference reaches, or change the references the loop names first",
			oldID, newID, loopError(loop))
	}

	// Whether the ticket has run is a question about the filesystem, and both
	// halves of the answer are the calls the rest of the codebase asks with: the
	// tree at <git.worktreeDir>/<id>, and a branch named <id>.
	root, rootErr := worktreeRoot(cfg)
	worktree := ""
	if rootErr == nil && isDir(filepath.Join(root, oldID)) {
		worktree = filepath.Join(root, oldID)
	}

	repo, repoErr := taskRepo(cfg)
	if repoErr != nil && worktree != "" {
		return "", fmt.Errorf("the worktree at %s belongs to a repository that cannot be found: %v", worktree, repoErr)
	}
	// With no repository there is no branch to ask about either: what is being
	// renamed is a file, and git is asked nothing at all.

	branch := false
	if repo != "" {
		exists, err := branchExists(repo, oldID)
		if err != nil {
			return "", err
		}
		branch = exists

		// And the destination, asked the same way and at the same moment. A branch
		// standing at the new id - left by a run, or by a rename that failed after
		// its first step - would otherwise be met by `git branch -m` as the first
		// thing this command did, which makes a mailbox leftover look like a git
		// problem. Asked only when there is a branch to move: with none, no ref is
		// renamed onto that name and a branch somebody else owns is none of this
		// command's business.
		if branch {
			taken, err := branchExists(repo, newID)
			if err != nil {
				return "", err
			}
			if taken {
				return "", fmt.Errorf("a branch named %s already exists in %s, so %s's branch has nowhere to be renamed to - delete the branch, or pick a name git has not already got", newID, repo, oldID)
			}
		}
	}

	// git worktree move puts a tree inside a directory that is already there, the
	// way mv does, so the destination it would use has to be empty ground.
	newWorktree := ""
	if worktree != "" {
		newWorktree = filepath.Join(root, newID)
		if _, err := os.Stat(newWorktree); err == nil {
			return "", fmt.Errorf("the worktree directory %s already exists to receive %s", newWorktree, worktree)
		}
	}

	// Each step that has been taken is kept as the thing that undoes it, and a
	// failure walks them back newest first. A step that cannot be undone is the
	// worst thing that can happen here, so it says so with the id the task may now
	// be halfway to.
	var done []renameUndo
	undo := func(what string, fn func() error) { done = append(done, renameUndo{what: what, fn: fn}) }
	rewind := func(cause error) error {
		for i := len(done) - 1; i >= 0; i-- {
			if err := done[i].fn(); err != nil {
				return fmt.Errorf("%v; and %s could not be undone: %v - the task may be partway from %s to %s, so check both names",
					cause, done[i].what, err, oldID, newID)
			}
		}
		return cause
	}

	// The branch first: renaming a ref is the step with nothing else depending on
	// it, and it is the step with the least to undo. Both of the reasons git could
	// refuse it are gone by now - the new id went through safeTaskID, so git cannot
	// read it as an option, and the branch standing at the new id was refused above
	// rather than discovered here.
	if branch {
		if _, err := git(repo, "branch", "-m", oldID, newID); err != nil {
			return "", fmt.Errorf("the branch %s was not renamed to %s: %v; nothing else was renamed", oldID, newID, err)
		}
		undo("the branch rename", func() error {
			_, err := git(repo, "branch", "-m", newID, oldID)
			return err
		})
	}

	// Then the worktree, which is git's own move: it takes the directory and fixes
	// up the registration that points at it. A locked tree, or one on another
	// filesystem, is git's refusal and this command's failure, with the branch put
	// back on the way out.
	if worktree != "" {
		if _, err := git(repo, "worktree", "move", worktree, newWorktree); err != nil {
			return "", rewind(fmt.Errorf("the worktree at %s was not moved to %s: %v", worktree, newWorktree, err))
		}
		undo("the worktree move", func() error {
			_, err := git(repo, "worktree", "move", newWorktree, worktree)
			return err
		})
	}

	// The file last, and out of circulation while it changes: the id line goes into
	// the frozen name, so no watcher ever sees a plain ticket whose name and id
	// disagree, and the publish to the new name is one rename within one directory.
	frozen, err := freeze(from, dir, "", exts)
	if err != nil {
		return "", rewind(fmt.Errorf("%s could not be taken out of circulation: %v", from, err))
	}
	// Undoing the freeze puts the file back under the name it was taken from, with
	// the bytes it came with - the id rewrite below is undone first, newest step
	// first, so what goes back is the original file rather than the renamed one.
	//
	// Nothing after the freeze fails for an arranged reason short of a ticket
	// nobody may write (see the id rewrite below), and every check the publish
	// needs is made before the first write, so reaching this closure in ordinary
	// use means something moved in the mailbox between the check and the publish.
	undo("the freeze", func() error { return os.Rename(frozen, from) })

	was, err := setTaskID(frozen, newID)
	if err != nil {
		return "", rewind(fmt.Errorf("the id of %s was not rewritten: %v", from, err))
	}
	// The id goes back as the bytes that were there, not as a header re-encoded
	// from the old id: a file whose frontmatter carried a comment, or a key the
	// header struct does not model, would come back with a header it never had,
	// which is the frontmatter the criterion says a failure leaves untouched.
	//
	// This closure needs the publish to fail to run, and the publish is a rename
	// within one directory onto a name checked empty before the first write, so
	// the only way to it is that name appearing in between. The restore it
	// performs is not left untested for that reason: the byte-for-byte hand-back
	// it writes from is tested on the helper, in TestSetTaskIDHandsBackWhatItReplaced.
	undo("the id rewrite", func() error { return os.WriteFile(frozen, was, 0o644) })

	to, err := unfreeze(frozen, newID+tail)
	if err != nil {
		return "", rewind(fmt.Errorf("%s was not renamed to %s: %v", filepath.Base(from), newID+tail, err))
	}
	return to, nil
}

// renameUndo is one step a rename has taken, with the words to name it by when
// the step cannot be given back.
type renameUndo struct {
	what string
	fn   func() error
}

// notRenameable is rename's answer to a name that belongs to a run: .wip,
// .frozen, or a run id carried between the task id and the extension - the same
// three the watcher, the cancel and the remove read out of a name.
//
// What makes this refusal rename's own is the reason. A remove can leave a run
// alone and still be a command that deletes; a rename takes the path out from
// under whoever is holding it, and a server working on <id>.<run>.md.wip that
// finds a <new id>.<run>.md.wip - or nothing - on its next write is a server that
// loses a ticket. So the refusal names the run when the name carries one, and
// points at the command that ends it.
//
// A plain file in active/ is not in flight: it is a ticket waiting its slot, and
// nothing holds its path but the poll that has not lifted it yet.
func notRenameable(path string, exts []string) error {
	run := task.RunFromName(path, exts)
	frozen := strings.HasSuffix(path, task.FrozenSuffix)
	if !strings.HasSuffix(path, task.WIPSuffix) && !frozen && run == "" {
		return nil
	}

	id := task.Stem(path, exts)
	what := "a run has it in hand"
	how := "cancel the run with `orc.ai task cancel " + id + "`"
	switch {
	case run != "":
		what = "run " + run + " is working on it"
	case frozen:
		// A frozen file carrying no run id is frozen by an edit rather than by a
		// claim, and cancel answers that one with "nothing to cancel", so both
		// ways out are named - the way remove's refusal names them.
		what = "it is frozen, mid-claim or mid-edit"
		how = "cancel the run if one claimed it, or let the edit finish"
	}
	return fmt.Errorf("%s is in flight: %s, and renaming it would leave the server holding a path that no longer exists; %s first, and rename the ticket once that has finished",
		id, what, how)
}

// taskIDMismatch is the guard setTaskAgent applies: the id a file's frontmatter
// carries and the id its name stands for are the same string, because a task's id
// is minted once and written to both in the same moment. A file with no id yet is
// not a mismatch - the name is where the first write takes it from - and a file
// whose id is another task's is refused in the same words send refuses it.
func taskIDMismatch(path, id string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	header, _, err := task.Parse(data)
	if err != nil {
		return err
	}
	if have := strings.TrimSpace(header.ID); have != "" && have != id {
		return fmt.Errorf("%s: its frontmatter says task %q and its name says %q", filepath.Base(path), have, id)
	}
	return nil
}

// renameWaiter is one live ticket a rename would stop holding. The id being
// retired is the whole of what it waits on, and none of its depends-on references
// would reach the ticket afterwards.
//
// The references are carried because they are what a person has to edit, and a
// freed waiter's unmet set was this one id - which is why repointing exactly those
// lines is the complete cure, and why nothing else in the mailbox is named.
//
// The state is carried for the same reason: a draft whose wait this rename ends
// cannot be claimed until somebody approves it, so the refusal says which of the
// waiters it is naming rather than sending a person to look.
type renameWaiter struct {
	ticket string
	refs   []string
	draft  bool
}

// freedDependents names the live tickets a rename would set free: those whose
// whole wait is the id being retired, and whose depends-on references would then
// name nothing.
//
// Why rename asks. depends-on is not a link recorded once and kept true; it is a
// reference resolved live, every time the watcher looks at a ticket, by
// dependencyGate. A reference that matches nothing holds its ticket to no one -
// that is what lets a ticket name work nobody has written yet - so renaming a task
// others wait on can end their wait: a ticket that was holding becomes queued and
// the next tick starts work that was being held for a reason. Renaming the
// dependents too is a different command, one that edits everybody's ticket to fix
// somebody's typo, and the task this one carries says the file and the id: and
// nothing else. What is left is to refuse, before the first write, naming each
// waiter and the references it holds.
//
// What it asks, per ticket rather than per reference. The watcher's question is
// the ticket's whole unmet set - the ids its references resolve to that are not
// finished - and its wait ends only when that set is empty, so that set is what is
// compared here, before and after, over the real mailbox. A ticket holding on
// something besides the retired id keeps waiting; a ticket whose reference still
// reaches the renamed ticket keeps waiting on it under its new id. Only the
// after-set that comes back empty is a release. Asking one reference at a time
// instead refuses renames that release nothing - a ticket waiting on two unfinished
// dependencies, one of them renamed, is held by the other one - and says the wait
// would end when it plainly would not.
//
// A ticket in complete/ is not asked. It has finished, nothing will claim it
// again, and its depends-on is a line of history rather than a gate; renaming past
// it changes nothing the mailbox does. The ticket being renamed is not asked about its
// own wait - a rename retires the name it holds on, which is nobody's release but its
// own - but its own references are asked about, loop included, by renameClosesLoop.
func freedDependents(cfg *OrcAiConfig, from, oldID, newID string) ([]renameWaiter, error) {
	exts := cfg.Mailbox.TaskExt
	live := []string{cfg.Mailbox.Blocked, cfg.Mailbox.Active}

	tickets, err := task.Resolve(live, "*", exts)
	if err != nil {
		return nil, err
	}

	// First the tickets this rename can reach at all: the live ones holding on to
	// oldID right now, asked with the watcher's own question so the answer here and
	// the answer at claim time cannot disagree. Everything else keeps waiting
	// whoever this ticket is called, and so the probe below exists only when there
	// is a question left to put to it.
	type waiting struct {
		ticket string
		deps   []string
		draft  bool
	}
	var held []waiting
	for _, tk := range tickets {
		if tk.Path == from || tk.ID == oldID {
			continue
		}
		data, err := os.ReadFile(tk.Path)
		if err != nil {
			continue // gone, or unreadable: it says nothing about this rename
		}
		header, _, err := task.Parse(data)
		if err != nil {
			continue // a ticket whose frontmatter will not parse gates nothing
		}
		if len(header.DependsOn) == 0 {
			continue
		}
		if !slices.Contains(unmetIDs(dependencyMatches(cfg, header.DependsOn)), oldID) {
			continue // whatever this ticket waits on, it is not the id being retired
		}
		held = append(held, waiting{ticket: tk.ID, deps: header.DependsOn, draft: strings.HasSuffix(tk.Path, task.DraftSuffix)})
	}
	if len(held) == 0 {
		return nil, nil
	}

	// The mailbox after the rename, as one reference can see it: the single file
	// the rename would leave behind, in a directory of its own. The resolver owns
	// the rules that decide whether a reference matches a name, and it answers
	// about files that exist, so "would this reference still find the ticket under
	// its new name?" is put to it there rather than to a second spelling of those
	// rules.
	probe, _, err := prospectiveFile(newID, from, exts)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(probe)

	var freed []renameWaiter
	for _, w := range held {
		after, naming := dependenciesAfterRename(cfg, w.deps, from, newID, probe)
		if len(unmetIDs(after)) > 0 {
			continue // still held: by the rest of its wait, or by this ticket under its new id
		}
		freed = append(freed, renameWaiter{ticket: w.ticket, refs: naming, draft: w.draft})
	}
	return freed, nil
}

// dependenciesAfterRename is dependencyMatches for the mailbox as it would stand
// after this rename, and it reports on the way which of the references name the
// ticket today - the lines a person has to edit, and the only difference between
// the two mailboxes is that ticket's name.
//
// One reference, then, answers three ways. It still reaches the ticket, because
// its pattern covers the new name or it is the new id itself: the ticket keeps
// holding on, under newID, unfinished as it is now. It named the ticket and reaches
// nothing afterwards: it contributes no id, which is what ends a wait. And it
// reaches only the new name - a pattern matching nothing today and the new name
// once this rename lands - which adds a wait rather than ending one, so it counts
// in the after-set and is never a reason to refuse.
func dependenciesAfterRename(cfg *OrcAiConfig, refs []string, from, newID, probeDir string) (after map[string]bool, naming []string) {
	exts := cfg.Mailbox.TaskExt
	after = map[string]bool{}

	for _, ref := range refs {
		// Whether the reference would still find the ticket once it answers to newID.
		// Unfinished there as here: the rename changes a name and leaves the file in
		// the same directory, and a rename never touches one in complete/.
		if reaches, err := task.Resolve([]string{probeDir}, ref, exts); err == nil && len(reaches) > 0 {
			if _, seen := after[newID]; !seen {
				after[newID] = false
			}
		}

		matches, err := task.Resolve(mailboxDirs(cfg), ref, exts)
		if err != nil {
			continue // as dependencyMatches: a ref the resolver refuses holds nothing
		}
		for _, m := range matches {
			if m.Path == from {
				naming = append(naming, ref) // this reference names the retired id
				continue                     // counted above, under the name it will have
			}
			after[m.ID] = after[m.ID] || finished(m, cfg.Mailbox.Complete)
		}
	}
	return after, naming
}

// renameClosesLoop reports the depends-on loop this rename would close, named the
// way the gate names one, and nil when the graph the mailbox would hold afterwards
// lets the ticket run.
//
// Why rename asks. A depends-on reference is a pattern resolved at every look, so a
// rename does not only move one name: it changes what every pattern in the mailbox
// can find. A new name can land inside a pattern held by a ticket that the renamed
// ticket itself waits on, and the loop that closes there is one the mailbox never
// lets run: dependencyGate refuses a ticket that depends on itself or on a cycle, the
// watcher logs that and hands the ticket back to blocked, and status shows the pair
// waiting on each other with nothing about either ticket to say why. Closing a loop is
// exactly the mistake a command makes while looking at one file, so it is refused
// before the first write, like the waits that would end.
//
// What it asks. A loop that was not there before has to run through the new id: every
// other ticket's edges are unchanged or lost, because the only reference that gains a
// match is one that reaches the new name, and that points at it. So the walk starts at
// the new id, over the mailbox as this rename would leave it - see afterRenameMatcher.
//
// What it skips, and the one case that gets through: a loop that is already in the
// graph is not this rename's to refuse. Those tickets are unclaimable whichever name
// this one carries, and refusing would blame the rename for somebody else's
// frontmatter - so the same walk over the mailbox as it stands answers first, and a
// loop found there ends the question.
func renameClosesLoop(cfg *OrcAiConfig, from, oldID, newID string) ([]string, error) {
	// A ticket with no dependencies of its own has no edge leaving the new id, and a
	// loop needs one. That is the common case, so it is the one asked first: nothing
	// else here runs for a ticket that waits on nothing.
	data, err := os.ReadFile(from)
	if err != nil {
		return nil, err
	}
	header, _, err := task.Parse(data)
	if err != nil || len(header.DependsOn) == 0 {
		return nil, nil // a frontmatter that will not parse gates nothing, as the graph's own walk agrees
	}
	if dependencyLoop(cfg, oldID) != nil {
		return nil, nil // the loop is already there, rename or no rename
	}

	probe, _, err := prospectiveFile(newID, from, cfg.Mailbox.TaskExt)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(probe)

	g := &depGraph{
		cfg:   cfg,
		edges: map[string][]string{},
		match: afterRenameMatcher(cfg, from, oldID, newID, probe),
	}
	return g.loopFrom(newID), nil
}

// afterRenameMatcher is the graph's answer to "what does this reference name once
// this rename has landed?" - the whole mailbox plus a directory holding the one file
// the rename would leave behind, and two substitutions that are the rename:
//
//   - the ticket standing at from is gone afterwards, so a reference matching it
//     today names nothing unless it also reaches the new name. The probe answers
//     that, because the resolver answers about names that exist and owns the rules
//     for what a pattern matches; putting it to anything else would be a second
//     spelling of those rules.
//   - the prospective file is that same ticket, so the frontmatter the graph reads
//     next is the one it has today. A rename changes the name a ticket is found
//     under and leaves the depends-on behind it alone.
//
// The retired id is dropped rather than followed, then: afterwards no file wears it,
// which is what a wait that names it comes down to - and that question is
// freedDependents' to answer, with the references a person has to edit named.
func afterRenameMatcher(cfg *OrcAiConfig, from, oldID, newID, probeDir string) func(string) []task.Match {
	exts := cfg.Mailbox.TaskExt

	// The mailbox after, as one reference can see it: the prospective file's
	// directory first, so the resolver's own order puts the new name where the
	// retired one stood.
	dirs := append([]string{probeDir}, mailboxDirs(cfg)...)

	return func(ref string) []task.Match {
		matches, err := task.Resolve(dirs, ref, exts)
		if err != nil {
			return nil // as dependencyMatches: a reference the resolver refuses names no ticket
		}
		after := make([]task.Match, 0, len(matches))
		for _, m := range matches {
			switch {
			case m.Dir == probeDir:
				after = append(after, task.Match{ID: newID, Path: from, Dir: filepath.Dir(from)})
			case m.ID == oldID:
				// No file wears the retired id afterwards.
			default:
				after = append(after, m)
			}
		}
		return after
	}
}

// prospectiveFile puts the one file this rename would leave behind - the new id
// wearing the extension the ticket has - into a directory of its own, and hands back
// that directory and the file in it. Both of the rename's depends-on questions are
// about the mailbox afterwards, the resolver answers about files that exist, and it
// owns the rules for what a reference matches, so the questions are put to it here
// rather than to a second spelling of those rules. The file holds nothing: only its
// name is asked about.
func prospectiveFile(newID, from string, exts []string) (dir, file string, err error) {
	dir, err = os.MkdirTemp("", "orc.ai-rename-")
	if err != nil {
		return "", "", err
	}
	file = filepath.Join(dir, newID+taskFileExt(from, exts))
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		os.RemoveAll(dir)
		return "", "", err
	}
	return dir, file, nil
}

// setTaskID rewrites a task file in place with a new id and hands back the bytes
// it replaced. The body is copied verbatim, as is every other field of the header:
// a rename changes the one line, and the submissions a task has collected are the
// record it exists to keep.
//
// The bytes back are what the rename puts in place when a later step fails, so a
// ticket that survives a failed rename is the ticket that arrived, frontmatter
// comments and any key the header struct does not model included. Re-encoding the
// header from the old id instead would write a header the file never had.
func setTaskID(path, id string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	header, body, err := task.Parse(data)
	if err != nil {
		return nil, err
	}
	header.ID = id

	out, err := task.Encode(header, body)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		return nil, err
	}
	return data, nil
}
