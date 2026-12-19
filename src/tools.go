package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// submitResultsIn is the whole of the tool: the results, and what the run makes of
// them. The run header says which run is calling, that run's <task id>.<run id>.md.wip
// file says which task it is, and that file's header says which agent it was routed
// to, so there is no identity left for a model to mistype.
//
// This is the only reason the header exists.
//
// goal_completed is required, and it is a *bool rather than a bool because absent has
// to mean absent: false is the run claiming its work is incomplete, and silence is not
// that claim. A pointer with no omitempty is required by the schema, so a call that
// leaves it out is refused by the schema before the handler runs, and the handler
// refuses the null a pointer does allow. Both answer with an error naming the argument,
// as a tool result the run can reply to, and neither writes anything.
type submitResultsIn struct {
	Results string `json:"results" jsonschema:"the results of this task stage, in markdown. Write no line of three dashes: that separates submissions in the task file, and one submission is appended at a time."`

	GoalCompleted *bool `json:"goal_completed" jsonschema:"true when the run completed what the ticket asked for; false when it is handing in incomplete work - out of time, blocked, or a piece deliberately left out. Required: send true or false, and when false say in results what is missing."`
}

type submitResultsOut struct {
	Success bool   `json:"success"`
	Error   string `json:"error"`
}

// runConfig is the listener's question - "which project is this run in?" - asked once per
// call. A submission carries a run id and nothing else, and one listener takes the calls of
// every project the machine lists, so the project is not something the caller can say and is
// something the server has to answer. projectServer answers it from the record a claim leaves,
// and from the projects' active directories when it has no record; a holder pointed at one
// project answers with its own.
type runConfig func(run string) (*OrcAiConfig, error)

// errNoRunID is a call that arrived without the run header at all, which is not a run whose
// project is hard to find: it is nobody's run, and almost always something on this machine
// talking to the port without being an agent container.
var errNoRunID = errors.New("the request carries no run id, so it is not from an agent run")

// submitResultsHandler builds the SubmitResults handler for one run, whose id
// arrived on the request header. That header is the only identification the call
// carries, and it is enough: from the run id come the project, the task and the agent.
//
// Appending is the whole contract. A submission can add to the log a task carries
// and nothing more - and it appends to the ticket of the project the run was claimed under,
// which is the half of the contract a single-project server never had to say.
func submitResultsHandler(resolve runConfig, run string, submissions *submissions) func(context.Context, *mcp.CallToolRequest, submitResultsIn) (*mcp.CallToolResult, submitResultsOut, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, in submitResultsIn) (*mcp.CallToolResult, submitResultsOut, error) {
		// The project first, because everything else the submission needs is a path inside
		// it. A run this server cannot place is refused with the question it could not
		// answer, in the same words as every other refusal here, rather than written to
		// whichever ticket it happened to look at last.
		cfg, err := resolve(run)
		if err != nil {
			// The same shape as every other refusal here: the log gets the reason with
			// `submit:` on the front of it, and the caller gets that line as its error.
			log.Printf("submit: %v", err)
			err = fmt.Errorf("submit: %w", err)
			return nil, submitResultsOut{Success: false, Error: err.Error()}, nil
		}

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
		return "", fmt.Errorf("submit: %w", errNoRunID)
	}

	path, header, err := taskForRun(cfg, run)
	if err != nil {
		return "", fmt.Errorf("submit: %w", err)
	}

	if strings.TrimSpace(in.Results) == "" {
		return "", fmt.Errorf("submit: %s results are empty; say what happened, even if it is that the work could not be done", run)
	}

	// The schema asks for goal_completed on every call, so reaching here without one
	// means a null got through it. Both are refused the same way, with the argument
	// named, and nothing is written.
	if in.GoalCompleted == nil {
		return "", fmt.Errorf("submit: %s goal_completed is required; send true when the ticket's work is done and false when you are handing in less", run)
	}

	goalCompleted := *in.GoalCompleted

	// One submission per run, which is also what keeps the open append in the
	// running phase from ever having two writers. The run's claim about its own work is
	// recorded here, with the claim: the ticket's history entry is written when the run
	// ends, not now, and asks this tracker for it then.
	if !submissions.take(run, goalCompleted) {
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

	// The heading carries the claim on its own, without waiting for the history entry:
	// it is written now, so a server that stops between this submission and the run's
	// end loses the frontmatter copy and never the one a person reads.
	if err := appendResults(path, agent, run, in.Results, !goalCompleted); err != nil {
		submissions.release(run) // the write failed, so let the run try again
		return "", fmt.Errorf("submit: %s %w", run, err)
	}
	return path, nil
}
