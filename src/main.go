package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
)

const usage = `orc.ai - an MCP server driving a pi agent in a container

Usage:
  orc.ai serve [flags]        serve every project the machine's config lists
  orc.ai task new <name>      create a task draft
  orc.ai task send <ref> <who> hand a task to an agent
  orc.ai task cancel <ref>    stop the run for a task
  orc.ai task remove <ref>    take a task and its worktree, branch and logs away
  orc.ai task rename <ref> <name> rename a task
  orc.ai task show <ref>      print a ticket and every submission its runs made
  orc.ai approve <ref> [<who>] undraft a task; with <who>, send it to that agent
  orc.ai complete <id>        merge a finished task's branch and move the ticket on
  orc.ai project add <path>   watch a project: put it in server.projects
  orc.ai project remove <path> stop watching it; nothing else is touched
  orc.ai project list         the projects the machine's config watches
  orc.ai watch <ref>          follow one task until it is no longer in flight
  orc.ai status [bucket]      what is in the mailbox, one line per non-empty bucket
  orc.ai status -all [bucket] every project the machine's config lists, each with its path
  orc.ai version              which build this binary is: the commit it was stamped with
  orc.ai help                 print this message

Every <ref> is the task's full id, or a pattern with *, in the project the command is
about. Spell it <project>:<ref> - the name of another project's directory, one of the
ones the machine's config lists - to reach that project's ticket without a cd.

The project a command works on is the directory it was run in, or the one -C names: its
config.yaml is the project's config, read over the machine's, and its tickets are the
mailbox these commands move things around in.

A directory with no config.yaml is no project. Pointing -C at one is refused, because
naming a project is a promise; a command run in one works on the tickets under that
directory, which is what a mailbox with no project's config over it has always been.

Flags, after the command word:
  -C path              the project directory (default: the working directory)
  -config path         the machine's config file (default: ~/.config/orc.ai/config.yaml)

serve, and project add, remove, list and solo, are about the machine rather than about
one project, so none of them takes -C and none of them cares what directory it was run in.
Which projects a server watches is server.projects in the machine's file, which serve
names with -config. Each project on that list is read from its own directory, over the
machine's, and one server watches them all on the one port; the directory serve was run in
is read for nothing. project edits that same list, and takes no flag at all -
the machine's file is the one at $XDG_CONFIG_HOME.

project solo <name>, and project solo off, are about the server watching that list rather
than about the file: one project's queue is claimed from alone until a scan of it can start
nothing, and that is the server's memory - nothing is written, a restart ends it, and a server
that is not running cannot be told. See "orc.ai project help" for what ends it.

See "orc.ai task help" for the task commands, and "orc.ai project help" for the list of
projects one server watches.
`

func main() {
	os.Exit(run(os.Args[1:]))
}

// run is the dispatch of one command line: the leading word is the subcommand -
// serving, the file-level task commands, the approve and the watch - and the
// words behind it are that command's own flags, which flag.Parse reads once the
// word is stripped. It returns the exit code the line ended with, so a test can
// run it end to end the way a shell would, and assert the exit status, without
// ending the test process. main is the one line that makes it an exit.
//
// A server is started only by a line that says `serve`. A line that names no
// command - nothing at all, or flags with nothing behind them - answers with the
// help and ends 0; a line that cannot be read as a command line ends 2, the code
// an unknown command ends with. Flags belong after their command word:
// flag.Parse stops at the first non-flag word, so `orc.ai -config x serve` is not
// a way of spelling `orc.ai serve -config x`, and it is refused rather than read.
func run(args []string) int {
	// Silence is not a request to serve. It is a person at a terminal finding out
	// what the program does, and the answer is the help below, with one line on
	// stderr saying what the run found. That is decided before the flag set
	// exists, so a line with no command word in it reads no config, binds no port
	// and never reaches the mailbox.
	if len(args) == 0 {
		return noCommandWasGiven()
	}
	// A line that opens with a flag names no command either, but the words behind
	// that flag get a say: one of them may be a command in the wrong place, or the
	// flag may not be one this program has, and neither is a person asking what the
	// program does.
	if strings.HasPrefix(args[0], "-") {
		return flagsBeforeACommand(args)
	}

	// The leading non-flag word is the subcommand; strip it and let flag.Parse
	// handle the rest of the line.
	switch cmd, rest := args[0], args[1:]; cmd {
	case "help":
		fmt.Print(usage)
		return 0
	case "version":
		fmt.Println(versionLine())
		return 0
	case "serve":
		// The one command that falls through, and so the only way to the server.
		args = rest
	case "task":
		runTask(rest)
		return 0
	case "approve":
		return runApprove(rest)
	case "complete":
		runComplete(rest)
		return 0
	case "watch":
		watchCommand(rest)
		return 0
	case "status":
		return runStatus(rest)
	case "project":
		return runProject(rest)
	default:
		fmt.Fprintf(os.Stderr, "orc.ai: unknown command %q\n\n", cmd)
		fmt.Fprint(os.Stderr, usage)
		return 2
	}

	// The server's own flags, and the server. Reached by `serve` alone.
	fs, cfgPath := serveFlagSet(os.Stderr, flag.ExitOnError)
	fs.Parse(args)
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "orc.ai: unexpected argument %q\n\n", fs.Arg(0))
		fs.Usage()
		return 2
	}

	serve(*cfgPath)
	return 0
}

// serveFlagSet is the flag set a server's command line is read with: one flag,
// -config, and the usage that answers its help and follows its refusals. It is
// built in one place because two places read a line with it and they want
// different handling: the `serve` path above, where a refusal is the flag
// package's own words on stderr and its ExitOnError is what ends the process;
// and flagsBeforeACommand below, which only wants to know whether the words up to
// the first non-flag one are real flags, and so takes a buffer for the output and
// ContinueOnError, to keep the exit in that function and the words its own.
func serveFlagSet(out io.Writer, handling flag.ErrorHandling) (*flag.FlagSet, *string) {
	fs := flag.NewFlagSet("orc.ai", handling)
	// The machine's file, never a project's: the server takes its project list from
	// there, and the project it watches is not this flag's to say. See projectFlags
	// for the commands that work on one project.
	cfgPath := fs.String("config", "", "the machine's config file")
	fs.SetOutput(out)
	fs.Usage = func() { fmt.Fprint(out, usage) }
	return fs, cfgPath
}

// noCommandWasGiven is the answer to a line that named nothing: one short line on
// stderr saying what the run found, then exactly what `orc.ai help` prints, on
// stdout, ending 0 - the code of a run that did what the line asked, which for
// "what does this program do?" is the help itself.
func noCommandWasGiven() int {
	fmt.Fprintln(os.Stderr, "orc.ai: no command given")
	fmt.Print(usage)
	return 0
}

// flagsBeforeACommand answers the line that opens with a flag, which is three
// different lines asking three different questions.
//
// Flags all the way down name no command, and get what the bare run gets; so does
// -h, which is the same question asked out loud, and whose answer the flag
// package would otherwise print on stderr and exit the process for.
//
// A word behind the flags that is not a flag is a command put in the wrong place:
// `orc.ai -config x serve`. This dispatch does not read such a line - the command
// comes first, because flag.Parse stops at it - and it must not end 0, because
// whatever retried on the status could not tell it from a server that came up and
// then exited. It is a line that started nothing, and ends like one.
//
// A flag this program does not have, and one that lost its value, are a broken
// line rather than a person asking, so they keep the refusal the flag package
// makes of them, word for word, with the usage, at 2.
//
// None of the three loads a config, binds a port or reads the mailbox. The parse
// is of a set whose output is a buffer, so what the flag package says reaches the
// terminal only as this function passes it on.
func flagsBeforeACommand(args []string) int {
	var refused bytes.Buffer
	fs, _ := serveFlagSet(&refused, flag.ContinueOnError)
	// -C is a flag of this program - every project-scoped command takes it - so a line that
	// opens with it is a command put behind its flags, and it deserves the same answer
	// `-config` gets there rather than "flag provided but not defined". It is added to this
	// throwaway set alone: `serve` takes -config and nothing else, and a `-C` on a serve
	// line is still refused, by serve's own set, from `run`.
	fs.String("C", "", "the project directory")
	err := fs.Parse(args)

	switch {
	case errors.Is(err, flag.ErrHelp):
		return noCommandWasGiven()
	case err != nil:
		// The flag package's message and the usage, which it wrote to the buffer
		// on its way to returning the error.
		fmt.Fprint(os.Stderr, refused.String())
		return 2
	case fs.NArg() > 0:
		fmt.Fprintf(os.Stderr, "orc.ai: %q is not a flag, and the command comes before its flags\n\n", fs.Arg(0))
		fmt.Fprint(os.Stderr, usage)
		return 2
	default:
		return noCommandWasGiven()
	}
}

// serveConfig is the server's own load: defaults, then the machine's file -config named,
// and nothing else. The working directory is not one of its inputs.
//
// There is no -C here and no project this command is about, which is the point. What comes
// back is the layer every project is read onto: the port the one listener was built on, the
// agent.max every project's containers count against, and server.projects - the list of
// directories whose own config.yaml each project is then read over this one. The machine's
// own ./config.yaml is deliberately absent: it is one project's settings at best, and a
// server that read it would be making one project the defaults for every other project on
// the machine, and disagreeing with `status` about which project it is.
func serveConfig(machineFile string) (*OrcAiConfig, error) {
	return loadLayers(machineFile, "", "", projectConfigNone)
}

// serve runs the MCP server as the main loop, with the mailbox feeding agent
// containers in the background. Containers never stop the server; only a
// signal does.
func serve(cfgPath string) {
	// Which build is answering, said before anything else. It is the first line because a
	// log that opens with a config leaves the reader to infer the binary from the date on
	// the file beside it, and a date is not a commit.
	log.Print(versionLine())
	cfg, err := serveConfig(cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	if files := cfg.loadedFrom; len(files) > 0 {
		log.Printf("Loaded config from %s", strings.Join(files, " then "))
	} else {
		log.Print("Loaded config: built-in defaults only")
	}

	// The projects this process watches are server.projects in the machine's config,
	// and the absence of any is worth a line of its own: a server watching nothing is
	// one nobody's tickets are reaching, and it should not read as one whose mailbox
	// just happens to be empty.
	log.Printf("Watching %s", watchedProjects(cfg))

	// Ctrl-C (or SIGTERM) is the only thing that stops the program.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	submissions := newSubmissions()

	// Everything after this point reads a config through a holder, so SIGHUP or POST
	// /reload can publish a new one while the server runs: one holder for the machine's
	// file, because -config named it and a reload re-reads that one file, and one per
	// project on its list. The bind below is the startup-only part left over: it belongs
	// to the port the process started on, and a reload that moves it is refused.
	projects := newProjectServer(cfgPath, newServerConfigHolder(cfgPath, cfg), ctx, submissions)

	// Every project is read, and has its own mcp.json and models.json written into its own
	// agent directory, before a single queue is polled. The order is the point twice over:
	// a project that will not load is written off, by name, before anything is running that
	// its absence changes; and no project's agent is started against a directory whose
	// mcp.json is not there yet, which is the one way an agent can reach this process.
	//
	// Nothing here writes the machine's own agent files, and nothing here checks the
	// machine's own mounts: a machine-level mount is inherited by every project, so each
	// one is checked as part of the project that would run under it, after that project has
	// made its agent directory exist. A missing source is a misconfiguration to name now,
	// not a container creation to fail later with Docker's reason.
	projects.load()
	log.Printf("Machine cap: %s", machineCapWord(cfg))

	srv := newMCPServer(projects, submissions)

	// The second listener, for the people rather than for the runs: one process, a second
	// port, a second set of tools and a second way of proving who is calling - a bearer token
	// where a run carries the id this process minted for it. It is nil when the machine has
	// not asked for one, which is every machine that has not written server.operatorPort.
	//
	// An unreadable token file is fatal here and nowhere else. Here, the endpoint would open
	// and refuse everything - the person who is about to wonder why it will not answer
	// included - and the reason is a file mode or a missing path that the message says. Later
	// than here the server is running other people's tickets, and a secret rotated into a bad
	// file is a refusal of the next request, not a server that stops.
	opSrv, err := newOperatorServer(projects, cfgPath)
	if err != nil {
		log.Fatalf("operator endpoint: %v", err)
	}

	// Bind before the mailbox starts. A task lifted out of the backlog becomes a
	// container, and the first thing that container wants is this endpoint, so a port
	// already in use should fail here, with nothing claimed and nothing running,
	// rather than a moment later with a claimed file and a doomed agent.
	//
	// One listener, whatever the number of projects: the port is the machine's, and each
	// project's mcp.json points at it. Which project a call means is the run id's, and the
	// record the claim leaves is what answers it - see projectServer.configForRun.
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("MCP server for runs listening @%s/mcp", srv.Addr)

	// Both ports, named at startup, on adjacent lines. They answer two different callers, and
	// whoever is wiring an agent app onto one of them has to be able to see from the log which
	// one this process thinks it is serving - and whether it is serving the operator one at
	// all, which is the question a machine that only wrote server.port answers in the negative.
	var opLn net.Listener
	if opSrv != nil {
		if opLn, err = net.Listen("tcp", opSrv.Addr); err != nil {
			log.Fatal(err)
		}
		log.Printf("MCP server for operators listening @%s/mcp, opened by the bearer token in %s",
			opSrv.Addr, operatorTokenWord(projects))
	} else {
		log.Print("no MCP server for operators: server.operatorPort is unset, so the command line stays the only way in")
	}

	go shutdownOnSignal(ctx, srv)
	if opSrv != nil {
		go shutdownOnSignal(ctx, opSrv)
		go func() {
			if err := opSrv.Serve(opLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("operator endpoint: %v", err)
			}
		}()
	}

	// SIGHUP re-reads the machine's file, the list, and every project's config over the
	// machine's, which is the reload a person at a terminal has; POST /reload on the
	// listener below does the same thing and answers with what changed, project by project.
	// Neither restarts anything: the runs in flight finish on the config they claimed with,
	// in the project that claimed them, and a project whose file will not read is one of
	// those configs rather than a hole in the server.
	go reloadOnSIGHUP(ctx, projects)
	log.Print("Reload the config with SIGHUP or POST /reload")

	// One mailbox loop per project, each on its own goroutine: the active directory holds
	// every queued and in-flight task of that project - a bare <task id>.<ext> is queued,
	// <task id>.<run id>.<ext>.wip means a container is working on it now, and anything
	// that is not a task file at all is left where it landed.
	//
	// The machine's own ./tickets is not among them. It was the queue this process polled
	// when it was one project's server, and it is still where a command run in this
	// directory without -C looks; a server that polled it as well would be running the work
	// of a project nobody listed, from a config it deliberately does not read.
	projects.watch()

	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}

	// The queues are waited for on the way out. Their contexts are the process's own, so they are
	// already ending, and what the wait buys is that this returns with no poll halfway through a
	// claim: a ticket renamed to a `.wip` whose container nobody starts is found that way by the
	// next server and is only explained by its mtime.
	projects.stop()
}

// operatorTokenWord is the operator endpoint's key file for the startup line, as the live
// config names it. The path is printed and the token never is: the path is where to look when
// the door will not open, and the value is the thing that must never reach a log.
func operatorTokenWord(s serverSide) string {
	if file := strings.TrimSpace(s.current().Server.OperatorTokenFile); file != "" {
		return file
	}
	return defaultOperatorTokenDir + "/" + operatorTokenFileName
}

// machineCapWord is agent.max for the startup line: the number when the machine has one,
// and the words for its not having one. A bare 0 would be read as nothing being allowed
// to run, which is the opposite of what no cap means.
//
// It is one number for the whole process, printed once at startup rather than once per
// project: the cap is counted from the containers of every server on this machine, so it is
// not any project's to have its own, and it is the reason one project's queue can sit still
// while another's runs.
func machineCapWord(cfg *OrcAiConfig) string {
	if max := machineMax(cfg); max > 0 {
		return fmt.Sprintf("agent.max %d across the machine", max)
	}
	return "no agent.max, so no machine-wide cap"
}

// agentSlots is the startup log's statement of concurrency: what each agent
// may run at once, spelled from the config it was read from - which on a server that watches a
// list is one project's config rather than the machine's, since the gates that hold the slots are
// the project's own and one project's runs no longer wait behind another's.
//
// The number itself is not the project's to keep: agents.<name>.max is also counted from that
// agent's containers machine-wide, at the reservation (see capacity.reserve), and a container
// carries no label saying which project started it. Two projects saying `coder: 2` therefore get
// two coder containers between them. The machine's agent.max is the other half and is likewise
// counted from the containers rather than from any project's gates; see machineCapWord.
func agentSlots(cfg *OrcAiConfig) string {
	if len(cfg.Agents) == 0 {
		return "none configured"
	}

	names := make([]string, 0, len(cfg.Agents))
	for name := range cfg.Agents {
		names = append(names, name)
	}
	sort.Strings(names)

	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, fmt.Sprintf("%s: %d", name, cfg.Agents[name].Max))
	}
	return strings.Join(parts, ", ")
}
