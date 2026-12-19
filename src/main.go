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
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

const usage = `orc.ai - an MCP server driving a pi agent in a container

Usage:
  orc.ai serve [flags]        serve the MCP server
  orc.ai task new <name>      create a task draft
  orc.ai task send <ref> <who> hand a task to an agent
  orc.ai task cancel <ref>    stop the run for a task
  orc.ai task remove <ref>    take a task and its worktree, branch and logs away
  orc.ai task rename <ref> <name> rename a task
  orc.ai approve <ref> [<who>] undraft a task; with <who>, send it to that agent
  orc.ai complete <id>        merge a finished task's branch and move the ticket on
  orc.ai project add <path>   watch a project: put it in server.projects
  orc.ai project remove <path> stop watching it; nothing else is touched
  orc.ai project list         the projects the machine's config watches
  orc.ai watch <ref>          follow one task until it is no longer in flight
  orc.ai status [bucket]      what is in the mailbox, one line per non-empty bucket
  orc.ai status -all [bucket] every project the machine's config lists, each with its path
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

serve, and project add, remove and list, are about the machine rather than about one
project, so none of them takes -C and none of them cares what directory it was run in.
Which projects a server watches is server.projects in the machine's file, which serve
names with -config; it reads no project's config to start, since each project it watches
is read from its own directory. project edits that same list, and takes no flag at all -
the machine's file is the one at $XDG_CONFIG_HOME.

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
// There is no -C here and no project this command is about, which is the point. A server
// watches server.projects in the machine's file as a list of paths and nothing more: it
// reads none of those projects' own config.yaml yet, which is the ticket after this one
// (projectMailboxDirs is where a project's three directories are worked out for the
// commands that do read one), so a ./config.yaml under the
// directory the server happened to be started in would be one project's settings quietly
// becoming the defaults for every other project on the machine, which is the confusion
// the rest of this change does away with. A directory holding no config.yaml is therefore
// not a reason a server cannot start: it comes up, says it is watching nothing, and
// answers the MCP port for the projects the machine's list does hold. Pointing one server
// at one project of the list is the ticket after this one.
func serveConfig(machineFile string) (*OrcAiConfig, error) {
	return loadLayers(machineFile, "", "", projectConfigNone)
}

// serve runs the MCP server as the main loop, with the mailbox feeding agent
// containers in the background. Containers never stop the server; only a
// signal does.
func serve(cfgPath string) {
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
	// just happens to be empty. Nothing watches the list yet - the command that edits
	// it is `orc.ai project`, and serving the list is the ticket after this one.
	log.Printf("Watching %s", watchedProjects(cfg))

	// pi finds us through this file; agents have no other way to submit.
	if err := writeMCPConfig(cfg); err != nil {
		log.Fatal(err)
	}
	if cfg.Docker.AgentDir != "" {
		log.Printf("Wrote the agent MCP config to %s", filepath.Join(cfg.Docker.AgentDir, "mcp.json"))
	}

	// ...and the model provider through the catalog, which is also why the router is
	// asked before any task can be claimed.
	if err := writeModelsConfig(cfg); err != nil {
		log.Fatal(err)
	}
	if cfg.Docker.ModelBaseURL != "" && cfg.Docker.AgentDir != "" {
		log.Printf("Wrote the agent model catalog to %s from %s",
			filepath.Join(cfg.Docker.AgentDir, "models.json"), cfg.Docker.ModelBaseURL)
	}

	// Every declared mount source has to exist before a task is claimed. The writes
	// above just made the agentDir one, and a source that is missing is a
	// misconfiguration to name now, not a container creation to fail later with
	// Docker's reason.
	if err := cfg.checkMountSources(); err != nil {
		log.Fatal(err)
	}

	// Ctrl-C (or SIGTERM) is the only thing that stops the program.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	submissions := newSubmissions()

	// Everything after this point reads the config through the holder, so SIGHUP or
	// POST /reload can publish a new one while the server runs. The two writes above
	// and the bind below are the startup-only parts: they belong to the config the
	// process started on, and a reload that moves one of their settings is refused.
	// The server's own holder, because -config named the machine's file: a reload re-reads
	// that one file and nothing else, which is exactly what serveConfig started the process
	// on. There is no ./config.yaml in either half - see serveConfig.
	holder := newServerConfigHolder(cfgPath, cfg)
	srv := newMCPServer(holder, submissions)

	// Bind before the mailbox starts. A task lifted out of the backlog becomes a
	// container, and the first thing that container wants is this endpoint, so a port
	// already in use should fail here, with nothing claimed and nothing running,
	// rather than a moment later with a claimed file and a doomed agent.
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("MCP server listening @%s/mcp", srv.Addr)

	go shutdownOnSignal(ctx, srv)

	// SIGHUP re-reads the same layers and publishes, which is the reload a person at a
	// terminal has; POST /reload on the listener below does the same thing and answers
	// with what changed. Neither restarts anything: the runs in flight finish on the
	// config they claimed with.
	go reloadOnSIGHUP(ctx, holder)
	log.Print("Reload the config with SIGHUP or POST /reload")

	// The active directory holds every queued and in-flight task: a bare <task
	// id>.<ext> there is queued - waiting for its agent's slot, or still inside
	// the two intervals a save takes to settle - <task id>.<run id>.<ext>.wip
	// means a container is working on it now, and anything that is not a task
	// file at all is left where it landed.
	go serveMailbox(ctx, holder, cfg.Mailbox.Active, submissions)

	// The directory that line names is the machine's own: mailbox.active out of the file
	// -config named, or the ./tickets default beside it, since a server reads no project's
	// config.yaml. A log that prints `Watching alpha, beta` and then `Polling
	// /srv/machine/tickets/active` with nothing between them reads as though the second were
	// the first's, so it says otherwise. Polling that list is the ticket after this one.
	log.Printf("Polling %s every %s (max runs at once per agent: %s; %s)",
		cfg.Mailbox.Active, cfg.Mailbox.Poll, agentSlots(cfg), machineCapWord(cfg))
	if len(cfg.Server.Projects) > 0 {
		log.Print("That mailbox is this machine's own: none of the projects named above is polled, " +
			"and no project's config.yaml is read here")
	}

	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

// machineCapWord is agent.max for the startup line: the number when the machine has one,
// and the words for its not having one. A bare 0 would be read as nothing being allowed
// to run, which is the opposite of what no cap means.
func machineCapWord(cfg *OrcAiConfig) string {
	if max := machineMax(cfg); max > 0 {
		return fmt.Sprintf("agent.max %d across the machine", max)
	}
	return "no agent.max, so no machine-wide cap"
}

// agentSlots is the startup log's one statement of concurrency: what each agent
// may run at once, spelled from the config the process started on. These are the
// per-agent limits, agents.<name>.max, which the gates enforce and a reload can move;
// the machine's own agent.max rides along in the line that calls this, since it is
// counted from the containers rather than from any one server's gates.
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
