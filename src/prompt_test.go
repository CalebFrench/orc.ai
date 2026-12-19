package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// promptFixture builds a config with one agent and a task file to run.
func promptFixture(t *testing.T) (*OrcAiConfig, AgentSpec, string) {
	t.Helper()
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.Agents = map[string]AgentSpec{
		"planner": {Provider: "llama.cpp", Model: "Qwen3.8-27B", Prompt: "Plan the work.", Max: 1},
	}

	if err := os.MkdirAll(cfg.Mailbox.Active, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	path := filepath.Join(cfg.Mailbox.Active, "login-crash-aaaaaaaa.md")
	file := "---\nid: login-crash-aaaaaaaa\nagent: planner\npriority: 2\n---\n" +
		"## Plan\n\n- restart the auth service\n"
	if err := os.WriteFile(path, []byte(file), 0o644); err != nil {
		t.Fatalf("write task: %v", err)
	}

	agent, ok := cfg.resolveAgent("planner")
	if !ok {
		t.Fatal("planner should resolve")
	}
	return cfg, agent, path
}

func TestRenderPromptDefault(t *testing.T) {
	cfg, agent, path := promptFixture(t)
	cfg.Agent.Preamble = "You are one stage of a pipeline."

	out, err := renderPrompt(cfg, agent, path)
	if err != nil {
		t.Fatalf("renderPrompt: %v", err)
	}

	// The agent's own prompt leads, then the shared preamble, the whole task file
	// inside the tag, and the explanation of how to hand results back.
	wantOrder := []string{
		"Plan the work.",
		"You are one stage of a pipeline.",
		`<task id="login-crash-aaaaaaaa">`,
		"agent: planner", // frontmatter is part of Content
		"- restart the auth service",
		"</task>",
		"SubmitResults",
	}
	at := -1
	for _, want := range wantOrder {
		i := strings.Index(out, want)
		switch {
		case i < 0:
			t.Errorf("prompt is missing %q:\n%s", want, out)
		case i < at:
			t.Errorf("%q is out of order:\n%s", want, out)
		default:
			at = i
		}
	}

	if strings.Contains(out, "{{") {
		t.Errorf("template left unsubstituted:\n%s", out)
	}
	if !strings.HasSuffix(out, "\n") || strings.HasSuffix(out, "\n\n") {
		t.Errorf("prompt should end with exactly one newline: %q", out[len(out)-3:])
	}
}

// An empty preamble should not leave a gap in the middle of the prompt. loadConfig
// fills one in now, so this is the template's behaviour when something clears it.
func TestRenderPromptWithoutPreamble(t *testing.T) {
	cfg, agent, path := promptFixture(t)
	cfg.Agent.Preamble = ""

	out, err := renderPrompt(cfg, agent, path)
	if err != nil {
		t.Fatalf("renderPrompt: %v", err)
	}
	if want := "Plan the work.\n\n<task id="; !strings.Contains(out, want) {
		t.Errorf("want %q in:\n%s", want, out)
	}
}

// A config that says nothing about the preamble still sends one: every agent
// should learn where it is and what survives the run.
func TestRenderPromptDefaultPreamble(t *testing.T) {
	cfg, agent, path := promptFixture(t)

	out, err := renderPrompt(cfg, agent, path)
	if err != nil {
		t.Fatalf("renderPrompt: %v", err)
	}
	if !strings.Contains(out, defaultPreamble) {
		t.Errorf("want the default preamble in:\n%s", out)
	}
	if strings.Index(out, defaultPreamble) < strings.Index(out, "Plan the work.") {
		t.Error("the agent's own prompt should still lead, with the preamble after it")
	}
}

// goal_completed is required, so a run that was never told about it fails its first
// submission. The prompt is part of the same change as the schema for that reason: every
// agent is told the argument exists, that it is required, and when to send false.
func TestRenderPromptNamesTheGoalArgument(t *testing.T) {
	cfg, agent, path := promptFixture(t)

	out, err := renderPrompt(cfg, agent, path)
	if err != nil {
		t.Fatalf("renderPrompt: %v", err)
	}

	for _, want := range []string{
		"two arguments",
		"goal_completed",
		"required",
		"out of time",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the submit instructions should say %q:\n%s", want, out)
		}
	}
	// Both answers, not one of them: the point of requiring it is that a run states
	// which it means.
	if i := strings.Index(out, "goal_completed"); i < 0 || !strings.Contains(out[i:], "true") {
		t.Errorf("the instructions should name both answers:\n%s", out)
	}
}

// A template of the user's own can reach the config and either flavour of task
// text.
func TestRenderPromptOverride(t *testing.T) {
	cfg, agent, path := promptFixture(t)
	cfg.Agent.Preamble = "SHARED"
	cfg.Agent.SubmitInstructions = "SUBMIT"
	cfg.Agent.PromptTemplate = strings.Join([]string{
		`name={{.Agent.Instance.Name}}`,
		`provider={{.Agent.Instance.Provider}} model={{.Agent.Instance.Model}}`,
		`other={{.Agents.planner.Model}}`,
		`thinking={{.Agent.ShowThinking}} port={{.Server.Port}}`,
		`body={{.Task.Body}}`,
		`id={{.Task.ID}}`,
	}, "|")

	out, err := renderPrompt(cfg, agent, path)
	if err != nil {
		t.Fatalf("renderPrompt: %v", err)
	}

	want := "name=planner|provider=llama.cpp model=Qwen3.8-27B|other=Qwen3.8-27B|" +
		"thinking=true port=8765|" +
		"body=## Plan\n\n- restart the auth service\n|id=login-crash-aaaaaaaa"
	if got := strings.TrimSuffix(out, "\n"); got != want {
		t.Errorf("prompt =\n%q\nwant\n%q", got, want)
	}
}

// The instance of one run must not leak into the next: the config is shared.
func TestRenderPromptDoesNotMutateConfig(t *testing.T) {
	cfg, agent, path := promptFixture(t)

	if _, err := renderPrompt(cfg, agent, path); err != nil {
		t.Fatalf("renderPrompt: %v", err)
	}
	if cfg.Agent.Instance != nil {
		t.Errorf("config was written to: %+v", cfg.Agent.Instance)
	}
}

func TestRenderPromptBadTemplate(t *testing.T) {
	cfg, agent, path := promptFixture(t)
	cfg.Agent.PromptTemplate = "{{.Task.Nope.Deep}}"

	if _, err := renderPrompt(cfg, agent, path); err == nil {
		t.Error("a template reaching a field that isn't there should fail")
	}
}

func TestValidateAgents(t *testing.T) {
	t.Run("provider and model are required", func(t *testing.T) {
		for name, spec := range map[string]AgentSpec{
			"provider": {Model: "m"},
			"model":    {Provider: "p"},
		} {
			cfg := OrcAiConfig{Agents: map[string]AgentSpec{"planner": spec}}
			err := cfg.validateAgents()
			if err == nil {
				t.Fatalf("missing %s: want an error", name)
			}
			if want := "agents.planner." + name; !strings.Contains(err.Error(), want) {
				t.Errorf("error = %v, want it to name %s", err, want)
			}
		}
	})

	t.Run("names must be safe for a file path", func(t *testing.T) {
		cfg := OrcAiConfig{Agents: map[string]AgentSpec{
			"../evil": {Provider: "p", Model: "m"},
		}}
		if err := cfg.validateAgents(); err == nil {
			t.Error("a name with a slash should be rejected")
		}
	})

	t.Run("max defaults to one", func(t *testing.T) {
		cfg := OrcAiConfig{Agents: map[string]AgentSpec{
			"planner": {Provider: "p", Model: "m", Max: 0},
		}}
		if err := cfg.validateAgents(); err != nil {
			t.Fatalf("validateAgents: %v", err)
		}
		if got := cfg.Agents["planner"].Max; got != 1 {
			t.Errorf("max = %d, want 1", got)
		}
	})
}

func TestResolveAgent(t *testing.T) {
	cfg := OrcAiConfig{Agents: map[string]AgentSpec{
		"planner": {Provider: "p", Model: "m", Prompt: "plan"},
	}}

	agent, ok := cfg.resolveAgent("planner")
	if !ok {
		t.Fatal("planner should resolve")
	}
	if agent.Name != "planner" {
		t.Errorf("name = %q, want the map key planner", agent.Name)
	}
	if _, ok := cfg.resolveAgent(""); ok {
		t.Error("no agent named should not resolve")
	}
	if _, ok := cfg.resolveAgent("typo"); ok {
		t.Error("an unconfigured agent should not resolve")
	}
}
