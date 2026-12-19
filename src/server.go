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
// The config is read per request from the holder, which is what lets a reload change
// what the next request sees; the port and the bind address come from the config the
// server started on, since a socket is bound once. POST /reload rides the same
// listener for that reason, and inherits the address - so it checks for loopback
// itself rather than relying on where the server happens to be bound.
func newMCPServer(holder *configHolder, submissions *submissions) *http.Server {
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return newAgentServer(holder.current(), r.Header.Get(runHeader), submissions)
	}, nil))
	mux.HandleFunc("POST /reload", reloadHandler(holder))

	return &http.Server{Addr: fmt.Sprintf(":%d", holder.current().Server.Port), Handler: mux}
}

// newAgentServer is the tool set one agent run sees, with that run bound into the
// handlers. Building it per session is what keeps concurrent runs from being able
// to submit to each other's tasks.
func newAgentServer(cfg *OrcAiConfig, run string, submissions *submissions) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "greeter", Version: "v1.0.0"}, nil)

	mcp.AddTool(server, &mcp.Tool{
		Name: "SubmitResults",
		Description: "Submit the results of this task stage. They are appended to the task " +
			"file; nothing already there is changed. Your run identifies you and the task, so " +
			"there is nothing to identify yourself with: the arguments are results, and " +
			"goal_completed - required, true only when the run completed what the ticket " +
			"asked for and false when it is handing in incomplete work.",
	}, submitResultsHandler(cfg, run, submissions))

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
