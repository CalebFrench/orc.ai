package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stubModelRouter is the router's catalog endpoint - the models a start-up check
// reads, and nothing else.
func stubModelRouter(t *testing.T, catalog string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"nothing here"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, catalog)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// The config half of the workflow: the shapes a `next` map and a decision block may
// take, refused at load rather than at the first hand-off that needed them. A
// workflow that is wrong about its stages fails here, before a ticket has moved.

// loadWorkflowConfig loads one project config on its own, with no global file behind
// it, so what a test writes is the whole of what the loader sees.
func loadWorkflowConfig(t *testing.T, text string) (*OrcAiConfig, error) {
	t.Helper()
	writeGlobal(t, "server:\n  port: 0\n")
	writeLocal(t, text)
	return loadConfig("")
}

// TestWorkflowConfigLoadsTheExample is the config from the ticket, taken as written,
// with the defaults the server fills in behind it.
func TestWorkflowConfigLoadsTheExample(t *testing.T) {
	cfg, err := loadWorkflowConfig(t, `
agents:
  coder:
    provider: p
    model: m
    next: {review: ""}
  review:
    provider: p
    model: m
    next:
      commit: the work stands as it is
      coder: there are defects to fix
  commit:
    provider: p
    model: m
    next: {complete: ""}
`)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if got := cfg.Agents["coder"].Next; len(got) != 1 || got["review"] != "" {
		t.Errorf("coder.next = %v, want the one stage it names", got)
	}
	if got := cfg.Agents["review"].Next; len(got) != 2 ||
		got["commit"] != "the work stands as it is" || got["coder"] != "there are defects to fix" {
		t.Errorf("review.next = %v, want both stages with their questions", got)
	}
	if got := cfg.Agents["commit"].Next; len(got) != 1 || got[stageComplete] != "" {
		t.Errorf("commit.next = %v, want the reserved complete stage", got)
	}
	// The settings a workflow runs on, which no stage is asked to choose.
	if got := cfg.Agent.HopLimit(); got != DefaultMaxHops {
		t.Errorf("agent.maxHops = %d, want the default %d", got, DefaultMaxHops)
	}
	if got := cfg.Agent.Decision.ChoiceThreshold(); got != DefaultDecisionThreshold {
		t.Errorf("the threshold = %v, want the default %v", got, DefaultDecisionThreshold)
	}
	if ticket, result := cfg.Agent.Decision.DecisionBudget(); ticket != DefaultDecisionTicket || result != DefaultDecisionResult {
		t.Errorf("the state budget = %d/%d, want the defaults %d/%d", ticket, result, DefaultDecisionTicket, DefaultDecisionResult)
	}
}

// TestWorkflowConfigRefusesAStageThatIsNobody is the name check: a `next` may name a
// configured agent or one of the two reserved stages, and nothing else. A typo would
// otherwise read as a stage nobody runs, with the ticket handed to it and left.
func TestWorkflowConfigRefusesAStageThatIsNobody(t *testing.T) {
	_, err := loadWorkflowConfig(t, `
agents:
  coder:
    provider: p
    model: m
    next: {reviw: is this ticket right}
`)
	if err == nil {
		t.Fatal("a next stage naming no agent was loaded")
	}
	if !strings.Contains(err.Error(), "reviw") {
		t.Errorf("the refusal does not name the stage: %v", err)
	}
}

// TestWorkflowConfigRefusesAnEmptyNext: `next: {}` says the agent has nowhere to go,
// which is what leaving the key out says as well - and two ways of saying the same
// thing, one of them refused, is worth the refusal.
func TestWorkflowConfigRefusesAnEmptyNext(t *testing.T) {
	_, err := loadWorkflowConfig(t, `
agents:
  coder:
    provider: p
    model: m
    next: {}
`)
	if err == nil {
		t.Fatal("an empty next map was loaded")
	}
	if !strings.Contains(err.Error(), "coder") {
		t.Errorf("the refusal does not name the agent: %v", err)
	}
}

// TestWorkflowConfigRefusesANextThatIsNotAMap: the map is from stage to question, and
// a list of stages or a bare word is a shape the workflow cannot read.
func TestWorkflowConfigRefusesANextThatIsNotAMap(t *testing.T) {
	for name, text := range map[string]string{
		"a list": `
agents:
  coder:
    provider: p
    model: m
    next:
      - review
`,
		"a word": `
agents:
  coder:
    provider: p
    model: m
    next: review
`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadWorkflowConfig(t, text); err == nil {
				t.Error("a next that is not a map of stages to questions was loaded")
			}
		})
	}
}

// TestWorkflowConfigRefusesAQuestionlessChoice: with more than one candidate the
// question is what the decision is told, so an entry without one is a candidate the
// model is asked to weigh with nothing to weigh. One candidate needs no question,
// because nothing is asked of anybody.
func TestWorkflowConfigRefusesAQuestionlessChoice(t *testing.T) {
	_, err := loadWorkflowConfig(t, `
agents:
  coder:
    provider: p
    model: m
    next:
      review: is this ticket right
      commit:
  review:
    provider: p
    model: m
  commit:
    provider: p
    model: m
`)
	if err == nil {
		t.Fatal("a candidate with no question was loaded")
	}
	for _, want := range []string{"commit", "question"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}

	// The same entry on its own is the ordinary hand-off, and reads.
	if _, err := loadWorkflowConfig(t, `
agents:
  coder:
    provider: p
    model: m
    next:
      commit:
  commit:
    provider: p
    model: m
`); err != nil {
		t.Errorf("a single candidate with no question should load: %v", err)
	}
}

// TestWorkflowConfigRefusesAnAgentNamedForAReservedStage: blocked and complete are
// stages the workflow acts on itself, so they cannot also be names of agents, and
// the `next` map's check would not be able to tell a hand-off from an action.
func TestWorkflowConfigRefusesAnAgentNamedForAReservedStage(t *testing.T) {
	for _, name := range []string{stageBlocked, stageComplete} {
		t.Run(name, func(t *testing.T) {
			_, err := loadWorkflowConfig(t, `
agents:
  coder:
    provider: p
    model: m
  `+name+`:
    provider: p
    model: m
`)
			if err == nil {
				t.Fatalf("an agent named %s was loaded", name)
			}
			if !strings.Contains(err.Error(), name) {
				t.Errorf("the refusal does not name %q: %v", name, err)
			}
		})
	}

	// Both of them, in a next map, with questions: that is what they are for.
	if _, err := loadWorkflowConfig(t, `
agents:
  review:
    provider: p
    model: m
    next:
      blocked: a person should read this
      complete: the work is finished
`); err != nil {
		t.Errorf("the reserved stages should be usable as next stages: %v", err)
	}
}

// TestWorkflowConfigRefusesADecisionBlockThatCannotDecide: the threshold is a
// probability, so it lives between 0 and 1 and not on either edge - a threshold of 1
// would refuse every answer a model can give, and one of 0 would accept one made on
// nothing. The budget halves are bytes of the state, and a non-positive one would
// leave nothing to decide on.
func TestWorkflowConfigRefusesADecisionBlockThatCannotDecide(t *testing.T) {
	const head = `
agents:
  review:
    provider: p
    model: m
    next:
      commit: the work stands as it is
      coder: there are defects to fix
  commit:
    provider: p
    model: m
  coder:
    provider: p
    model: m
agent:
  decision:
    model: decider
`
	for name, tail := range map[string]string{
		"a threshold of nothing":    "    threshold: 0\n",
		"a threshold of everything": "    threshold: 1\n",
		"a negative threshold":      "    threshold: -0.2\n",
		"a threshold above one":     "    threshold: 1.4\n",
		"a negative ticket budget":  "    ticket: -100\n",
		"a negative result budget":  "    result: -1\n",
		"a negative ceiling":        "    limit: -1\n",
		// A state that fills the whole context leaves nothing to ask the question in.
		"a ceiling under the budget":         "    ticket: 5000\n    result: 4000\n    limit: 8192\n",
		"a ceiling under the default halves": "    limit: 4000\n",
		"two credentials at once":            "    keyFile: /run/secrets/key\n    keyEnv: ROUTER_KEY\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadWorkflowConfig(t, head+tail); err == nil {
				t.Errorf("loaded a decision block with %s", name)
			}
		})
	}

	for name, tail := range map[string]string{
		"a low threshold":  "    threshold: 0.05\n",
		"a high threshold": "    threshold: 0.99\n",
		"a small budget":   "    ticket: 1\n    result: 1\n",
		// Zero is a setting, not an omission: it drops that half of the state.
		"a ticket budget of none": "    ticket: 0\n",
		"a result budget of none": "    result: 0\n",
		"no budget at all":        "    ticket: 0\n    result: 0\n",
		// A ceiling is the model's context, so it has to be at least what the halves
		// already take; the rest is the room the question is asked in.
		"a ceiling over the budget":       "    limit: 8192\n",
		"a ceiling exactly the budget":    "    ticket: 3000\n    result: 3000\n    limit: 6000\n",
		"a ceiling with the halves unset": "    limit: 8000\n",
		// A hop limit of zero is the limit left out, which is what the plain int means.
		"a hop limit of none":  "  maxHops: 0\n",
		"a hop limit of five":  "  maxHops: 5\n",
		"a hop limit left out": "",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := loadWorkflowConfig(t, head+tail); err != nil {
				t.Errorf("%s should load: %v", name, err)
			}
		})
	}
}

// TestDecisionModelMustBeOneTheRouterServes is the last of the refused shapes, and
// the only one the file alone cannot answer: the name has to be one
// docker.modelBaseURL serves, which is what startup already asks of every agent's
// model.
func TestDecisionModelMustBeOneTheRouterServes(t *testing.T) {
	router := stubModelRouter(t, `{"data":[{"id":"m"},{"id":"decider"}]}`)

	cfg, err := loadWorkflowConfig(t, `
agents:
  coder:
    provider: p
    model: m
    next:
      review: is this right
      commit: is it finished
  review:
    provider: p
    model: m
  commit:
    provider: p
    model: m
`)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.Docker.ModelBaseURL = router
	cfg.Docker.AgentDir = filepath.Join(t.TempDir(), "pi")

	// The name the router does not serve is refused, and the name it does is not.
	cfg.Agent.Decision.Model = "daydream"
	err = writeModelsConfig(cfg)
	if err == nil {
		t.Fatal("a decision model nothing serves was accepted")
	}
	if !strings.Contains(err.Error(), "agent.decision.model") || !strings.Contains(err.Error(), "daydream") {
		t.Errorf("the refusal should name the setting and the model: %v", err)
	}

	cfg.Agent.Decision.Model = "decider"
	if err := writeModelsConfig(cfg); err != nil {
		t.Fatalf("a decision model the router serves was refused: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Docker.AgentDir, "models.json")); err != nil {
		t.Errorf("the models file was not written: %v", err)
	}
}
