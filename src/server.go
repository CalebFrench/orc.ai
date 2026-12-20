package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// newMCPServer builds the MCP server for the live config's port, exposing the tools in
// tools.go. Every session gets an mcp.Server built from the run id in its request
// header, so a tool call reaches a handler that already knows which task the caller
// is working on. It does not start serving; see serve.
//
// One listener, however many projects the machine lists. The port and the bind address come
// from the config the process started on, since a socket is bound once, and every project's
// mcp.json points at it - which means a call arriving here does not say which project it is
// for, and the run id in its header is the only thing that can say so. That question goes to
// the server side, per request, which is why this takes the process rather than a config: a
// holder is one project's config and answers it trivially, a projectServer has a list to
// choose from. The same reasoning makes POST /reload reload the list rather than one file; it
// rides this listener for the address, and so checks for loopback itself rather than relying
// on where the server happens to be bound.
//
// So do the two solo endpoints, for the same two reasons: solo is decided across a server's
// projects rather than inside one config, and `orc.ai project solo` is a command run in a shell
// with no way to reach a process except through the one port that process is already listening
// on. They are mounted only for a server side that has projects to choose between - a listener
// pointed at a single config holder has no solo to set, and says 404 rather than pretending.
func newMCPServer(s serverSide, submissions *submissions) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return newAgentServer(s.configForRun, r.Header.Get(runHeader), submissions)
	}, nil))
	mux.HandleFunc("POST /reload", reloadHandler(s))
	if sw, ok := s.(soloSwitch); ok {
		mux.HandleFunc("POST /solo", soloHandler(sw))
		mux.HandleFunc("GET /solo", soloStateHandler(sw))
	}

	return &http.Server{Addr: fmt.Sprintf(":%d", s.current().Server.Port), Handler: mux}
}

// newAgentServer is the tool set one agent run sees, with that run bound into the
// handlers. Building it per session is what keeps concurrent runs from being able
// to submit to each other's tasks.
//
// It takes the run's project as a question rather than as a config, because nothing is known
// about the run at the point a session is built: the header may name no run at all, and the
// answer is the same one a submission needs later - which project, if any, has this run in
// flight. Refusing to place it is the handler's message to give, not this function's to guess.
func newAgentServer(resolve runConfig, run string, submissions *submissions) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "greeter", Version: "v1.0.0"}, nil)

	mcp.AddTool(server, &mcp.Tool{
		Name: "SubmitResults",
		Description: "Submit the results of this task stage. They are appended to the task " +
			"file; nothing already there is changed. Your run identifies you and the task, so " +
			"there is nothing to identify yourself with: the arguments are results, and " +
			"goal_completed - required, true only when the run completed what the ticket " +
			"asked for and false when it is handing in incomplete work.",
	}, submitResultsHandler(resolve, run, submissions))

	return server
}

// shutdownOnSignal closes srv down when ctx is cancelled, which is what lets Serve
// in serve return. It also releases the listener, so a restart can bind at once.
func shutdownOnSignal(ctx context.Context, srv *http.Server) {
	<-ctx.Done()
	log.Println("Shutting down MCP server")

	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdown); err != nil {
		log.Printf("MCP server shutdown: %v", err)
	}
}
