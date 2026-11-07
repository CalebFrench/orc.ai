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

// defaultSubmitInstructions is the end of every prompt: how an agent hands its
// work back. agent.submitInstructions replaces it.
const defaultSubmitInstructions = `## Submitting results

When you are done, call the SubmitResults tool exactly once:

  agent:   your own agent name
  taskId:  the id attribute of the <task> tag above
  results: what you did, what you found, and what the next agent needs to know

Write results as markdown, and never write a line of three dashes yourself: the
orchestrator uses --- to separate one submission from the next, and it adds the
heading naming you and this run. A run gets one submission, so make it the whole
answer; calling the tool a second time is refused.

Your results are appended to the task file, which is how the next stage reads
them. Do not edit that file yourself, and do not put your work in a file of your
own. If you cannot finish, still call SubmitResults and say why in results.

The orchestrator knows which task you are running and checks taskId against it, so a
submission aimed at another task is refused rather than filed somewhere else.`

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
		id = task.Stem(path)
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
