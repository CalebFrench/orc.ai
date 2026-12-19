package main

import (
	_ "embed"
	"fmt"
	"os"
	"strings"
	"text/template"

	"github.com/CalebFrench/task"
)

// defaultPromptTemplate is sent to every agent unless agent.promptTemplate
// overrides it. A template sees the config as written ({{.Agent.Preamble}},
// {{.Agents.reviewer.Model}}), the task ({{.Task.Content}}, {{.Task.Body}}), and
// the agent instance doing this run ({{.Agent.Instance.Prompt}}).
//
//go:embed templates/prompt.md.tmpl
var defaultPromptTemplate string

// defaultPreamble is the shared text that follows each agent's own prompt: where
// it is, what survives the run, and how it reaches the user. agent.preamble
// replaces it.
//
// It stays deliberately agnostic about toolchains: whether a read-only mount stops
// a given command is the project's business, and its own AGENTS.md or README says.
const defaultPreamble = `You are running in a container. Your only channel to the user is the SubmitResults tool.
Nothing else reaches them - not anything you print, not any file you write. You may call
it once. Not once per stage and not once per attempt: once, ever, for the whole time you
are running. Save it until the end and put the whole answer in that one call, including
what you could not finish, because a second call is refused.

Your work is the project mounted at /work. If that mount is writable, that is where the
changes you were asked to make belong, and they survive outside the container; if it is
read-only, nothing you write there survives. Everything else - /tmp, your home directory, a copy of
the tree you made to work in - is deleted when the container exits, so treat it as scratch
and nothing more.`

// defaultSubmitInstructions is the end of every prompt: how an agent hands its
// work back. agent.submitInstructions replaces it.
const defaultSubmitInstructions = `## Submitting results

When you are done, call the SubmitResults tool exactly once, with two arguments:

  results: what you did, what you found, and what the next agent needs to know

  goal_completed: true when the run did what the ticket asked for; false when you are
      handing in incomplete work - you ran out of time, you were blocked, or you left
      a piece out on purpose. It is required, and there is no default: a call that
      leaves it out is refused with an error naming it, which you can answer in your
      next turn. Say in results what is missing and what it needs.

You do not say who you are or which task this is. The orchestrator knows both from
the run you were started with, and files your results under that task alone.

Write results as markdown, and never write a line of three dashes yourself: the
orchestrator uses --- to separate one submission from the next, and it adds the
heading naming you and this run. A run gets one submission, so make it the whole
answer; calling the tool a second time is refused.

Your results go to the user and to the next run of this task. Nothing you write
anywhere else will be read, and the file this task came from is the orchestrator's
to write, not yours.

Always finish with the call. A review written as a reply is not a submission: it
reaches nobody, and a run that ends without the call has delivered nothing at all,
however good the work was. That holds when there is little to say as much as when
there is a lot - "no issues found, and here is why" is a result. If you cannot
finish, or you are out of time, call it and say why in results instead of stopping.`

// PromptTask is the task as a prompt template sees it, under .Task.
type PromptTask struct {
	ID      string // the header's id, falling back to the file's name
	Path    string // where the file is right now, claim suffix and all
	Content string // the whole file, frontmatter included
	Body    string // everything after the frontmatter
}

// promptData is what a prompt template sees: the config itself, with this run's
// agent set on agent.instance, plus the task it is working on.
type promptData struct {
	*OrcAiConfig
	Task PromptTask
}

// renderPrompt builds the prompt for one run of agent over the task file at path.
// The config is copied rather than written to, because runs happen at the same
// time and share it.
func renderPrompt(cfg *OrcAiConfig, agent AgentSpec, path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}

	header, body, err := task.Parse(data)
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}

	id := header.ID
	if id == "" {
		id = task.Stem(path, cfg.Mailbox.TaskExt)
	}

	c := *cfg // shallow: the agents map is only ever read
	c.Agent.Instance = &agent

	tmpl, err := template.New("prompt").Parse(cfg.Agent.PromptTemplate)
	if err != nil {
		return "", fmt.Errorf("agent.promptTemplate: %w", err)
	}

	var out strings.Builder
	if err := tmpl.Execute(&out, promptData{
		OrcAiConfig: &c,
		Task:        PromptTask{ID: id, Path: path, Content: string(data), Body: string(body)},
	}); err != nil {
		return "", fmt.Errorf("agent.promptTemplate: %w", err)
	}

	// Templates are written with their own blank lines, so the result is tidied
	// rather than trusted to end neatly.
	return strings.TrimSpace(out.String()) + "\n", nil
}
