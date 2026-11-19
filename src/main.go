package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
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
  orc.ai [flags]              serve the MCP server (default)
  orc.ai task new <name>      create a task draft
  orc.ai task send <ref> <who> hand a task to an agent
  orc.ai task cancel <ref>    stop the run for a task
  orc.ai task remove <ref>    take a task and its worktree, branch and logs away
  orc.ai task rename <ref> <name> rename a task
  orc.ai approve <ref> [<who>] undraft a task; with <who>, send it to that agent
  orc.ai complete <id>        merge a finished task's branch and move the ticket on
  orc.ai watch <ref>          follow one task until it is no longer in flight
  orc.ai status [bucket]      what is in the mailbox, one line per non-empty bucket
  orc.ai help                 print this message

Every <ref> is the task's full id, or a pattern with *.

Flags:
  -config path           config file (default: ./config.yaml)

See "orc.ai task help" for the task commands.
`

func main() {
	os.Exit(run(os.Args[1:]))
}

// run is the dispatch of one command line: the leading word is the subcommand
// - serving (the default, no subcommand), the file-level task commands, the
// approve and the watch - and it returns the exit code the line ended with,
// so a test can run it end to end the way a shell would, and assert the exit
// status, without ending the test process. main is the one line that makes it
// an exit.
func run(args []string) int {
	// A leading non-flag word is the subcommand; flags may come before or after
	// it, so strip the subcommand first and let flag.Parse handle the rest.
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, rest := args[0], args[1:]
		switch cmd {
		case "help":
			fmt.Print(usage)
			return 0
		case "serve":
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
			runStatus(rest)
			return 0
		default:
			fmt.Fprintf(os.Stderr, "orc.ai: unknown command %q\n\n", cmd)
			fmt.Fprint(os.Stderr, usage)
			return 2
		}
	}

	fs := flag.NewFlagSet("orc.ai", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config file")
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	fs.Parse(args)
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "orc.ai: unexpected argument %q\n\n", fs.Arg(0))
		fs.Usage()
		return 2
	}

	serve(*cfgPath)
	return 0
}

// serve runs the MCP server as the main loop, with the mailbox feeding agent
// containers in the background. Containers never stop the server; only a
// signal does.
func serve(cfgPath string) {
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		log.Fatal(err)
	}
	if files := cfg.loadedFrom; len(files) > 0 {
		log.Printf("Loaded config from %s", strings.Join(files, " then "))
	} else {
		log.Print("Loaded config: built-in defaults only")
	}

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
	holder := newConfigHolder(cfgPath, cfg)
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

	log.Printf("Polling %s every %s (max runs at once per agent: %s; %s)",
		cfg.Mailbox.Active, cfg.Mailbox.Poll, agentSlots(cfg), machineCapWord(cfg))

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
