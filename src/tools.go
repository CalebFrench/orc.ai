package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// submitResultsIn is the whole of the tool: results, and nothing else. The run
// header says which run is calling, that run's <task id>.<run id>.md.wip file says
// which task it is, and that file's header says which agent it was routed to, so
// there is no identity left for a model to mistype and no argument left for it to
// be refused over.
//
// This is the only reason the header exists.
type submitResultsIn struct {
	Results string `json:"results" jsonschema:"the results of this task stage, in markdown. Write no line of three dashes: that separates submissions in the task file, and one submission is appended at a time."`
}

type submitResultsOut struct {
	Success bool   `json:"success"`
	Error   string `json:"error"`
}

// submitResultsHandler builds the SubmitResults handler for one run, whose id
// arrived on the request header. That header is the only identification the call
// carries, and it is enough: from the run id come the task and the agent.
//
// Appending is the whole contract. A submission can add to the log a task carries
// and nothing more.
func submitResultsHandler(cfg *OrcAiConfig, run string, submissions *submissions) func(context.Context, *mcp.CallToolRequest, submitResultsIn) (*mcp.CallToolResult, submitResultsOut, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, in submitResultsIn) (*mcp.CallToolResult, submitResultsOut, error) {
		path, err := submitResults(cfg, run, submissions, in)
		if err != nil {
			log.Printf("submit: %v", err)
			return nil, submitResultsOut{Success: false, Error: err.Error()}, nil
		}

		log.Printf("submit: %s appended %d bytes for run %s", path, len(in.Results), run)
		return nil, submitResultsOut{Success: true}, nil
	}
}

// submitResults appends one stage's results to the task the run belongs to.
func submitResults(cfg *OrcAiConfig, run string, submissions *submissions, in submitResultsIn) (string, error) {
	if strings.TrimSpace(run) == "" {
		return "", errors.New("submit: the request carries no run id, so it is not from an agent run")
	}

	path, header, err := taskForRun(cfg, run)
	if err != nil {
		return "", fmt.Errorf("submit: %w", err)
	}

	if strings.TrimSpace(in.Results) == "" {
		return "", fmt.Errorf("submit: %s results are empty; say what happened, even if it is that the work could not be done", run)
	}

	// One submission per run, which is also what keeps the open append in the
	// running phase from ever having two writers.
	if !submissions.take(run) {
		return "", fmt.Errorf("submit: %s already submitted results; a run gets one", run)
	}

	// The heading names the agent from the in-flight file, which is the one written
	// when the run claimed it. A task in flight that names no agent has been
	// rewritten under us, and a submission filed under a blank name is worse than no
	// submission at all.
	agent := strings.TrimSpace(header.Agent)
	if agent == "" {
		return "", fmt.Errorf("submit: %s is running %s, which names no agent; refusing to file results nobody owns", run, path)
	}

	if err := appendResults(path, agent, run, in.Results); err != nil {
		submissions.release(run) // the write failed, so let the run try again
		return "", fmt.Errorf("submit: %s %w", run, err)
	}
	return path, nil
}

// appendResults adds one submission to the end of a task file: a rule, a heading
// naming the agent and the run that wrote it, then the results as given. The file
// is opened for appending only, so there is no way for this to rewrite what is
// already there.
//
// The heading carries the run id because it is the only link between a paragraph in
// the body and the history entry, the log file and the container that produced it.
func appendResults(path, agent, run, results string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	// The newline goes first because "---" under a line of text is a setext
	// heading, and the file may or may not end with a newline of its own.
	text := fmt.Sprintf("\n---\n\n# %s - %s\n\n%s\n", agent, run, strings.TrimRight(results, "\n"))
	if _, err := io.WriteString(f, text); err != nil {
		return err
	}
	// This is the work product; don't leave it sitting in a page cache.
	return f.Sync()
}
