// This file is the `project` subcommand: the three verbs that edit the list of
// projects a server watches - add one, drop one, print the list - and the usage that
// says what each of them does to the machine's config. All three work on that one file
// for their answer: no ticket moves, no container is started and no server is asked.
// Reading the list is not only reading the file, since a project can be listed and not
// served: `list` and `add` read every listed project's own config to say which of them
// this machine cannot serve, and mark those lines. Nothing outside the machine's config
// is written, and what a fault says is never written into that file. See project.go for
// the list itself and project_faults.go for what makes a project unservable.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
)

const projectUsage = `Usage:
  orc.ai project add <path>     watch a project
  orc.ai project remove <path>  stop watching it, and touch nothing else
  orc.ai project list           what the machine's config watches, one path per line
  orc.ai project help           this message

A server watches the projects named in server.projects in ~/.config/orc.ai/config.yaml,
or in $XDG_CONFIG_HOME/orc.ai/config.yaml when that is set. It is the machine's own
file - the one that names the port and the cap - and the list holds absolute paths. No
list at all is an empty one, and a server with an empty list says at startup that it
watches nothing.

add        make <path> absolute, and refuse it if it is not a directory or if it is
           already listed. A symlink whose target is listed is refused too, and so is a
           listed project reached through one: two spellings of one directory would be
           watched twice, which is two worktree roots cut over one repository. Then the
           project's three mailbox directories are created where they are missing - the
           ones its own config names, or ./tickets/blocked, ./tickets/active and
           ./tickets/complete when it names none - and the path is appended to the list.
           The path is printed, and each directory that had to be made.

           The list is then read again, every project of it, and every one this machine
           cannot serve is warned about on stderr - the project just added if it is one, and
           any other that has been listed and unservable all along. Listed and watched are
           two different things, and the exit code stays 0 either way: this command lists,
           and it did.

remove     drop <path> from the list and print the one it dropped. Nothing else: the
           mailbox, its tickets, its worktrees, its branches and its logs stay exactly
           as they are. A path that is no longer watched is not a path that is being
           deleted, so this command never opens any of them - a project whose directory
           has already been moved away can still be taken off the list. An entry written
           as a relative path means no directory, since the machine's file has none to
           measure it from, and it is dropped by naming it exactly as the file spells
           it. orc.ai task remove <ref> is the command that takes a task's pieces away.

list       print the paths the file holds, one per line, in the order the file lists
           them. A file that lists none says so.

           A project this machine cannot serve is printed with ! in front of its path and the
           fault beside it: its own config will not read, another listed project has its
           directory name, or two projects name one docker.agentDir or one agent.logDir. The
           file holds the plain path in every case - a fault is about the machine's whole
           list, not about a line somebody wrote - so the mark is put on the read, not on the
           file. A shell loop leaves the marked lines out by skipping the lines that start
           with a !.

The rewrite changes one key of that file. Every other setting, every comment and the
order of the keys are left exactly as they were written, and so are the file's opening
--- line and its permission bits; if the config is a symlink, it stays one and the file
it points at is what is written. Only two things give way: the blank lines between
blocks, which a yaml document does not hold, and a comment hanging off the projects list
being replaced - written on its entries or indented under them - which described the
entries that are no longer there.

Exit codes:
  0  add listed the path, remove dropped it, list printed what the file holds
  1  refused: not a directory, already listed, not listed, or the machine's config
     could not be read or written - which is named, along with the file
  2  usage
`

// runProject is the top-level "project" subcommand: the list of projects the server
// watches, edited one path at a time. It returns the exit code rather than exiting, so
// the dispatch in main stays testable and a refused add cannot end the test binary.
func runProject(args []string) int {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, projectUsage)
		return 2
	}

	cmd, rest := args[0], args[1:]
	switch cmd {
	case "help":
		fmt.Print(projectUsage)
		return 0
	case "add":
		return projectAddCommand(rest)
	case "remove":
		return projectRemoveCommand(rest)
	case "list":
		return projectListCommand(rest)
	default:
		fmt.Fprintf(os.Stderr, "orc.ai project: unknown command %q\n\n", cmd)
		fmt.Fprint(os.Stderr, projectUsage)
		return 2
	}
}

// projectFlagSet is one of the three commands' flag sets. None of them has a flag: the
// list lives in the machine's config, which is found by $XDG_CONFIG_HOME and not by a
// -config pointing somewhere else, and the project whose mailbox is being made is named
// by the path argument, not by the file the caller happens to be standing in.
func projectFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet("orc.ai project "+name, flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, projectUsage) }
	return fs
}

// parseProjectArgs parses one verb's arguments and checks how many paths came with them:
// one for add and remove, none for list. It answers the paths to work with and, when it
// answers false, the exit code the verb returns instead - 2 for a command line that is
// wrong, 0 for -h, which is the usage, answered.
//
// ContinueOnError, not ExitOnError: the exit belongs to main, and a flag set that exits
// takes the test process with it. The flag package has already said which flag it refused
// and printed the usage by the time it returns, so nothing here prints it again - and -h
// is a request for that usage, answered, which is success and not a usage error. See the
// same shape in runApprove.
func parseProjectArgs(verb string, args []string, want int) (paths []string, code int, ok bool) {
	fs := projectFlagSet(verb)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, 0, false
		}
		return nil, 2, false
	}

	switch {
	case want == 0 && fs.NArg() > 0:
		fmt.Fprintf(os.Stderr, "orc.ai project %s: takes no arguments, got %q\n", verb, fs.Arg(0))
	case fs.NArg() != want:
		fmt.Fprintf(os.Stderr, "orc.ai project %s: needs %s\n", verb, projectPathWording(want))
	case want == 1 && strings.TrimSpace(fs.Arg(0)) == "":
		fmt.Fprintf(os.Stderr, "orc.ai project %s: needs %s, and that one is blank\n", verb, projectPathWording(want))
	default:
		return fs.Args(), 0, true
	}
	fs.Usage()
	return nil, 2, false
}

// projectPathWording says how many paths a verb takes, in the refusal a person reading it
// has to be able to finish in their head.
func projectPathWording(want int) string {
	if want == 0 {
		return "no path"
	}
	return "one path"
}

// projectAddCommand is `project add <path>`.
func projectAddCommand(args []string) int {
	paths, code, ok := parseProjectArgs("add", args, 1)
	if !ok {
		return code
	}

	res, err := addProject(paths[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai project add: %v\n", err)
		return 1
	}
	// A project whose config will not load is listed anyway, with the refusal said:
	// the list is this command's business, and a broken config is the server's to
	// report once it is watching the project.
	if res.Mailbox.ConfigProblem != nil {
		fmt.Fprintf(os.Stderr, "orc.ai project add: %s: %v: using the default mailbox directories\n",
			res.Added, res.Mailbox.ConfigProblem)
	}
	// And the fault saying that the project this command just listed is not going to be
	// watched - or that something already on the list is not watched either, which is what
	// walking the whole list for the two faults that are about the set turns up. Listed and
	// watched are two different things and the one nobody wants to find out later; the exit
	// code stays 0, because the list is what this command was asked to do and it did it.
	for _, f := range res.Unservable {
		fmt.Fprintf(os.Stderr, "orc.ai project add: warning: %v\n", f)
	}

	fmt.Fprintf(os.Stdout, "orc.ai project add: watching %s\n", res.Added)
	for _, dir := range res.Mailbox.Created {
		fmt.Fprintf(os.Stdout, "orc.ai project add: created %s\n", dir)
	}
	if len(res.Mailbox.Created) == 0 {
		fmt.Fprintln(os.Stdout,
			"orc.ai project add: created nothing: its three mailbox directories were already there")
	}
	return 0
}

// projectRemoveCommand is `project remove <path>`.
func projectRemoveCommand(args []string) int {
	paths, code, ok := parseProjectArgs("remove", args, 1)
	if !ok {
		return code
	}

	dropped, err := removeProject(paths[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai project remove: %v\n", err)
		return 1
	}
	fmt.Fprintf(os.Stdout, "orc.ai project remove: no longer watching %s\n", dropped)
	fmt.Fprintln(os.Stdout,
		"orc.ai project remove: nothing else was touched: its mailbox, tickets, worktrees, branches and logs are where they were")
	return 0
}

// projectListCommand is `project list`: the paths as the file holds them.
func projectListCommand(args []string) int {
	if _, code, ok := parseProjectArgs("list", args, 0); !ok {
		return code
	}
	return listProjectsTo(os.Stdout, os.Stderr)
}

// listProjectsTo prints the list, one path per line, in the order the file lists them
// and with no other column to them, so a list that has paths in it is something a shell
// can read a line at a time. A machine that lists none says so in one line rather than
// the silence of a command that broke, which is what `status` does with an empty mailbox
// too - so a script reading this output has to expect that one line, which is not a path.
// It goes to stdout with the paths, because it is the answer and not a complaint.
//
// A project this machine cannot serve carries `!` in front of its path and the fault beside
// it. The file holds the plain path either way - the fault is a fact about the machine's whole
// list, not about the line somebody wrote - so the mark is put back on every read, which is the
// only way this command can answer "is the server watching X" with better than a path.
func listProjectsTo(w, errW io.Writer) int {
	// The file is opened once, and the path it opened is the path every project below is read
	// against: the machine a person is asking about is this one, and a listing that read the
	// paths out of one file and each project's config over another could answer two questions.
	machine, err := openMachineConfig()
	if err != nil {
		fmt.Fprintf(errW, "orc.ai project list: %v\n", err)
		return 1
	}
	paths, err := machine.projects()
	if err != nil {
		fmt.Fprintf(errW, "orc.ai project list: %v\n", err)
		return 1
	}
	if len(paths) == 0 {
		// One line saying there is nothing, rather than the silence of a command that
		// broke; every other line of this output is a bare path, so it stays readable
		// in a shell loop.
		fmt.Fprintln(w, "no projects are listed: orc.ai project add <path> watches one")
		return 0
	}
	for _, r := range readListedProjects(machine.path, paths) {
		fmt.Fprintln(w, projectListLine(r.entry, r.fault))
	}
	return 0
}
