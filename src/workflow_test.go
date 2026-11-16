package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CalebFrench/task"
)

// The workflow's tests: what a finished run does next. The hand-off itself is driven
// through handOff with a ticket shaped like the one a finished run leaves behind, and
// the wiring into a real run is driven through runAgent, so a hook that went missing
// is caught as well as a rule that broke.

// workflowCfg is a mailbox of its own with the agents and the decision block a test
// names, set the way the example in config.yaml sets it. The router is whatever the
// test points docker.modelBaseURL at.
func workflowCfg(t *testing.T, agents map[string]AgentSpec) *OrcAiConfig {
	t.Helper()
	cfg, _, _, _ := newMailbox(t)
	cfg.Mailbox.TaskExt = []string{".md"}
	cfg.Agents = agents
	cfg.Agent.Decision.Model = "decide-1"
	return cfg
}

// workflowTicket writes a ticket with prose of its own and, when results is not
// empty, one submission under its heading: the shape a finished run leaves, which is
// what the state is built out of.
func workflowTicket(t *testing.T, dir string, h task.Header, prose, results string) string {
	t.Helper()
	path := writeTask(t, dir, h, prose)
	if results != "" {
		if err := appendResults(path, h.Agent, "run-1", results); err != nil {
			t.Fatalf("appendResults %s: %v", path, err)
		}
	}
	return path
}

// ticketAgent is who the ticket in dir says runs next: the header's agent, read with
// the one helper that reads it anywhere else.
func ticketAgent(t *testing.T, dir, id string) string {
	t.Helper()
	path := filepath.Join(dir, id+".md")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("reading the ticket %s in %s: %v", id, dir, err)
	}
	return headerAgent(path)
}

// headerOf is a ticket header with the two fields a workflow reads.
func headerOf(id, agent string) task.Header {
	return task.Header{ID: id, Agent: agent}
}

// mailboxHas reports whether dir holds a file called exactly name.
func mailboxHas(dir, name string) bool {
	_, err := os.Stat(filepath.Join(dir, name))
	return err == nil
}

// listing is what a mailbox directory holds, for a failure that should say so
// rather than leave a reader guessing which name the ticket took instead.
func listing(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Sprintf("reading %s: %v", dir, err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) == 0 {
		return "(empty)"
	}
	return strings.Join(names, " ")
}

// decisionRouter stands in for the router at docker.modelBaseURL. It answers the one
// question a multi-candidate hand-off asks, keeps what it was asked, and counts the
// times it was asked at all - which is how a test says a single candidate asked for
// nothing.
type decisionRouter struct {
	t      *testing.T
	status int
	answer string

	mu      sync.Mutex
	n       int
	gotPath string
	gotAuth string
	gotReq  decisionRequest
	gotRaw  string

	server *httptest.Server
}

func newDecisionRouter(t *testing.T, status int, answer string) *decisionRouter {
	t.Helper()
	r := &decisionRouter{t: t, status: status, answer: answer}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			r.t.Errorf("reading the decision request: %v", err)
		}
		var d decisionRequest
		if err := json.Unmarshal(raw, &d); err != nil {
			r.t.Errorf("the decision request is not the shape it promises: %v\n%s", err, raw)
		}
		r.mu.Lock()
		r.n++
		r.gotPath, r.gotAuth, r.gotReq, r.gotRaw = req.URL.Path, req.Header.Get("Authorization"), d, string(raw)
		r.mu.Unlock()

		w.WriteHeader(r.status)
		fmt.Fprint(w, r.answer)
	}))
	t.Cleanup(r.server.Close)
	return r
}

// url is what a test sets docker.modelBaseURL to.
func (r *decisionRouter) url() string { return r.server.URL }

// asked is how many requests it took, which a test that expects none reads.
func (r *decisionRouter) asked() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

// request is the last thing it was asked, path and body together.
func (r *decisionRouter) request(t *testing.T) (string, decisionRequest) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.n == 0 {
		t.Fatalf("the decision endpoint was never asked")
	}
	return r.gotPath, r.gotReq
}

// authorization is the Authorization header of the last request, which is how a
// test says the configured key was sent.
func (r *decisionRouter) authorization(t *testing.T) string {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.n == 0 {
		t.Fatalf("the decision endpoint was never asked")
	}
	return r.gotAuth
}

// choice is an answer body with one choice and the weights that stand behind it.
func choice(answer string, probabilities map[string]float64) string {
	a := map[string]any{"choice": answer}
	if probabilities != nil {
		a["probabilities"] = probabilities
	}
	body, err := json.Marshal(map[string]any{"answers": map[string]any{"next": a}})
	if err != nil {
		panic(err)
	}
	return string(body)
}

// logCapture holds the lines the server logged while a workflow decided. Half of
// what a hand-off is stays in the log: the decision, the model, the options, the
// answer with its weights, the tokens each half of the state took, and the reason a
// ticket stayed where it was.
type logCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
	old io.Writer
}

func captureLog(t *testing.T) *logCapture {
	t.Helper()
	c := &logCapture{old: log.Writer()}
	log.SetOutput(c)
	t.Cleanup(func() { log.SetOutput(c.old) })
	return c
}

// Write is where the log goes, under a mutex: a test of a running server reads what has
// been logged while that server's own goroutines are still writing it.
func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

// lines is what has been logged so far, one entry per line.
func (c *logCapture) lines() []string {
	c.mu.Lock()
	text := c.buf.String()
	c.mu.Unlock()

	out := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(out) == 1 && strings.TrimSpace(out[0]) == "" {
		return nil
	}
	return out
}

// has reports whether one line carries every one of wants.
func (c *logCapture) has(wants ...string) bool {
	for _, line := range c.lines() {
		all := true
		for _, want := range wants {
			if !strings.Contains(line, want) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

// TestHandOffWithNoNextLeavesTheTicketInBlocked is the default written out: an agent
// that declares nothing has one stage, blocked, and its ticket waits for a person
// exactly as it did before there were workflows. Nothing is asked of any model.
func TestHandOffWithNoNextLeavesTheTicketInBlocked(t *testing.T) {
	cfg := workflowCfg(t, map[string]AgentSpec{
		"coder":  {Provider: "p", Model: "m"},
		"review": {Provider: "p", Model: "m"},
	})
	router := newDecisionRouter(t, http.StatusOK, choice("review", map[string]float64{"review": 1}))
	cfg.Docker.ModelBaseURL = router.url()

	path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "coder"}, "## t-1\nwork", "the work stands")
	logs := captureLog(t)
	handOff(context.Background(), cfg, cfg.Agents["coder"], path)

	if !mailboxHas(cfg.Mailbox.Blocked, "t-1.md") {
		t.Errorf("the ticket is not in blocked/: %v", listing(cfg.Mailbox.Blocked))
	}
	if mailboxHas(cfg.Mailbox.Active, "t-1.md") {
		t.Errorf("the ticket was handed on to another agent: %v", listing(cfg.Mailbox.Active))
	}
	if got := ticketAgent(t, cfg.Mailbox.Blocked, "t-1"); got != "coder" {
		t.Errorf("the ticket still names %q as its agent, want the one that ran", got)
	}
	if n := router.asked(); n != 0 {
		t.Errorf("the decision endpoint was asked %d times, want not at all", n)
	}
	if !logs.has("declares no next stage") {
		t.Errorf("the log should say why nothing moved:\n%s", strings.Join(logs.lines(), "\n"))
	}
}

// TestHandOffOfASingleCandidateAsksNothing is the cheap case: one candidate is taken
// as it stands, with no model call, and the question it carries may be empty because
// nothing reads it.
func TestHandOffOfASingleCandidateAsksNothing(t *testing.T) {
	cfg := workflowCfg(t, map[string]AgentSpec{
		"coder":  {Provider: "p", Model: "m", Next: map[string]string{"review": ""}},
		"review": {Provider: "p", Model: "m"},
	})
	router := newDecisionRouter(t, http.StatusOK, choice("review", map[string]float64{"review": 1}))
	cfg.Docker.ModelBaseURL = router.url()

	path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "coder"}, "## t-1\nwork", "the work stands")
	handOff(context.Background(), cfg, cfg.Agents["coder"], path)

	if n := router.asked(); n != 0 {
		t.Errorf("the decision endpoint was asked %d times for one candidate, want not at all", n)
	}
	if !mailboxHas(cfg.Mailbox.Active, "t-1.md") {
		t.Fatalf("the ticket was not queued in active/: %v", listing(cfg.Mailbox.Active))
	}
	if mailboxHas(cfg.Mailbox.Blocked, "t-1.md") {
		t.Errorf("the ticket is still in blocked/ as well: %v", listing(cfg.Mailbox.Blocked))
	}
	if got := ticketAgent(t, cfg.Mailbox.Active, "t-1"); got != "review" {
		t.Errorf("the queued ticket names %q, want review", got)
	}
	for _, name := range []string{"t-1.md.wip", "t-1.md.frozen"} {
		if mailboxHas(cfg.Mailbox.Active, name) {
			t.Errorf("the ticket was left under %s, want the bare name the mailbox claims", name)
		}
	}
}

// TestHandOffOfSeveralCandidatesAsksOnce is the decided case, request and answer
// both: one POST to /v1/systemone, the model the server names, the ticket and the
// submission as the state, and the candidates with their questions as the criteria.
func TestHandOffOfSeveralCandidatesAsksOnce(t *testing.T) {
	cfg := workflowCfg(t, map[string]AgentSpec{
		"review": {Provider: "p", Model: "m", Next: map[string]string{
			"commit": "the work stands as it is",
			"coder":  "there are defects to fix",
		}},
		"coder":  {Provider: "p", Model: "m", Next: map[string]string{"review": ""}},
		"commit": {Provider: "p", Model: "m", Next: map[string]string{"complete": ""}},
	})
	router := newDecisionRouter(t, http.StatusOK, choice("commit", map[string]float64{"commit": 0.93, "coder": 0.07}))
	cfg.Docker.ModelBaseURL = router.url()

	path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "review"},
		"## t-1\nbuild the thing", "## Results\n\nEverything builds; two nits left.")
	logs := captureLog(t)
	handOff(context.Background(), cfg, cfg.Agents["review"], path)

	gotPath, got := router.request(t)
	if n := router.asked(); n != 1 {
		t.Errorf("the decision endpoint was asked %d times, want exactly one", n)
	}
	if gotPath != "/v1/systemone" {
		t.Errorf("the decision went to %s, want /v1/systemone", gotPath)
	}
	if got.Model != "decide-1" {
		t.Errorf("the request names model %q, want the one agent.decision.model sets", got.Model)
	}
	question, ok := got.Questions["next"]
	if !ok {
		t.Fatalf("the request carries no next question: %s", gotRaw(router))
	}
	if question.Type != "choice" {
		t.Errorf("the next question is of type %q, want choice", question.Type)
	}
	if question.Instructions != decisionInstructions {
		t.Errorf("the next question asks %q, want %q", question.Instructions, decisionInstructions)
	}
	// The candidates go out under letters, not under their stage names: what a
	// scorer reads is the description beside the label, and a stage name of ours is
	// a prior it cannot set aside. Sorted, so coder is a and commit is b.
	if len(question.Criteria) != 2 || question.Criteria["a"] != "there are defects to fix" ||
		question.Criteria["b"] != "the work stands as it is" {
		t.Errorf("the criteria are %v, want both candidates with their questions under labels", question.Criteria)
	}
	// The state is the ticket and the run's submission, in that order.
	if !strings.Contains(got.State, "build the thing") {
		t.Errorf("the state has none of the ticket:\n%s", got.State)
	}
	if !strings.Contains(got.State, "two nits left") {
		t.Errorf("the state has none of the submission:\n%s", got.State)
	}
	if strings.Index(got.State, "build the thing") > strings.Index(got.State, "two nits left") {
		t.Errorf("the submission comes before the ticket in the state:\n%s", got.State)
	}

	if !mailboxHas(cfg.Mailbox.Active, "t-1.md") {
		t.Fatalf("the ticket the decision chose was not queued: %v", listing(cfg.Mailbox.Active))
	}
	if got := ticketAgent(t, cfg.Mailbox.Active, "t-1"); got != "commit" {
		t.Errorf("the queued ticket names %q, want commit", got)
	}

	// The log holds the decision, the model, the options, the answer, its weights,
	// and what each half of the state took.
	for _, want := range []string{
		"decide-1 chose commit on 0.930",
		"commit=0.930", "coder=0.070",
		"ticket ", "submission ",
	} {
		if !logs.has(want) {
			t.Errorf("the log never says %q:\n%s", want, strings.Join(logs.lines(), "\n"))
		}
	}
}

// gotRaw is the last body the router was sent, for a failure message.
func gotRaw(r *decisionRouter) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.gotRaw
}

// TestHandOffTranslatesALabelledAnswerBackToItsStage is the other half of the
// renaming: a judge answers in the letters it was asked in, and the ticket that moves
// must be the stage the letter stood for - not the letter, which is no stage at all.
func TestHandOffTranslatesALabelledAnswerBackToItsStage(t *testing.T) {
	cfg := workflowCfg(t, map[string]AgentSpec{
		"review": {Provider: "p", Model: "m", Next: map[string]string{
			"commit": "the work stands as it is",
			"coder":  "there are defects to fix",
		}},
		"coder":  {Provider: "p", Model: "m", Next: map[string]string{"review": ""}},
		"commit": {Provider: "p", Model: "m", Next: map[string]string{"complete": ""}},
	})
	// a is coder, b is commit: the answer says a, so the ticket goes back to a coder.
	router := newDecisionRouter(t, http.StatusOK, choice("a", map[string]float64{"a": 0.93, "b": 0.07}))
	cfg.Docker.ModelBaseURL = router.url()

	path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "review"}, "## t-1\nwork", "the work stands")
	logs := captureLog(t)
	handOff(context.Background(), cfg, cfg.Agents["review"], path)

	if !mailboxHas(cfg.Mailbox.Active, "t-1.md") {
		t.Fatalf("the ticket was not queued in active/: %v", listing(cfg.Mailbox.Active))
	}
	if got := ticketAgent(t, cfg.Mailbox.Active, "t-1"); got != "coder" {
		t.Errorf("the queued ticket names %q, want coder: the letter a stood for it", got)
	}
	// The log speaks stages, so a person reading it does not have to know what a was.
	if !logs.has("chose coder on 0.930") || !logs.has("commit=0.070") {
		t.Errorf("the log should name the stages the letters stood for:\n%s", strings.Join(logs.lines(), "\n"))
	}
}

// TestHandOffReadsTheNextAnswerAmongTwo: the answer is answers.next, whatever else
// the response carries. An answer read out of the wrong key would send the ticket to
// a stage this workflow never offered or none at all.
func TestHandOffReadsTheNextAnswerAmongTwo(t *testing.T) {
	cfg := workflowCfg(t, map[string]AgentSpec{
		"review": {Provider: "p", Model: "m", Next: map[string]string{
			"commit": "the work stands as it is",
			"coder":  "there are defects to fix",
		}},
		"coder":  {Provider: "p", Model: "m"},
		"commit": {Provider: "p", Model: "m"},
	})
	body := `{"answers":{
		"next":{"choice":"coder","probabilities":{"coder":0.81,"commit":0.19}},
		"urgent":{"choice":"commit","probabilities":{"commit":0.99}}
	}}`
	router := newDecisionRouter(t, http.StatusOK, body)
	cfg.Docker.ModelBaseURL = router.url()

	path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "review"}, "## t-1\nwork", "defects")
	handOff(context.Background(), cfg, cfg.Agents["review"], path)

	if !mailboxHas(cfg.Mailbox.Active, "t-1.md") {
		t.Fatalf("the ticket was not queued: %v", listing(cfg.Mailbox.Active))
	}
	if got := ticketAgent(t, cfg.Mailbox.Active, "t-1"); got != "coder" {
		t.Errorf("the queued ticket names %q, want the coder answers.next chose", got)
	}
}

// TestHandOffWithAnAnswerThatNamesNothingStaysBlocked is the router that could not
// pick: the ticket is left for a person, since a workflow that guesses is worse than
// one that asks.
func TestHandOffWithAnAnswerThatNamesNothingStaysBlocked(t *testing.T) {
	for name, body := range map[string]string{
		"no choice":    `{"answers":{"next":{"probabilities":{"commit":0.5,"coder":0.5}}}}`,
		"an empty one": choice("", map[string]float64{"commit": 0.6, "coder": 0.4}),
		"no answer":    `{"answers":{}}`,
		"no answers":   `{"state":"read it myself"}`,
		"not json":     `<html>502 bad gateway</html>`,
	} {
		t.Run(name, func(t *testing.T) {
			cfg := workflowCfg(t, map[string]AgentSpec{
				"review": {Provider: "p", Model: "m", Next: map[string]string{
					"commit": "the work stands as it is",
					"coder":  "there are defects to fix",
				}},
				"coder":  {Provider: "p", Model: "m"},
				"commit": {Provider: "p", Model: "m"},
			})
			cfg.Docker.ModelBaseURL = newDecisionRouter(t, http.StatusOK, body).url()

			path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "review"}, "## t-1\nwork", "results")
			logs := captureLog(t)
			handOff(context.Background(), cfg, cfg.Agents["review"], path)

			if !mailboxHas(cfg.Mailbox.Blocked, "t-1.md") {
				t.Errorf("the ticket left blocked/ on an answer that named nothing: %v", listing(cfg.Mailbox.Blocked))
			}
			if mailboxHas(cfg.Mailbox.Active, "t-1.md") {
				t.Errorf("the ticket was queued on an answer that named nothing: %v", listing(cfg.Mailbox.Active))
			}
			if len(logs.lines()) == 0 {
				t.Errorf("nothing was logged about the answer that named nothing")
			}
		})
	}
}

// TestHandOffWithAnAnswerOutsideTheChoicesStaysBlocked: an answer is only a stage if
// the map offers it. A model that invents one is a model that should not move the
// ticket.
func TestHandOffWithAnAnswerOutsideTheChoicesStaysBlocked(t *testing.T) {
	cfg := workflowCfg(t, map[string]AgentSpec{
		"review": {Provider: "p", Model: "m", Next: map[string]string{
			"commit": "the work stands as it is",
			"coder":  "there are defects to fix",
		}},
		"coder":  {Provider: "p", Model: "m"},
		"commit": {Provider: "p", Model: "m"},
	})
	cfg.Docker.ModelBaseURL = newDecisionRouter(t, http.StatusOK, choice("planner", map[string]float64{"planner": 0.99})).url()

	path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "review"}, "## t-1\nwork", "results")
	logs := captureLog(t)
	handOff(context.Background(), cfg, cfg.Agents["review"], path)

	if !mailboxHas(cfg.Mailbox.Blocked, "t-1.md") {
		t.Errorf("a stage nobody offered moved the ticket: %v", listing(cfg.Mailbox.Blocked))
	}
	if !logs.has("planner") {
		t.Errorf("the log should name the answer it refused:\n%s", strings.Join(logs.lines(), "\n"))
	}
}

// TestHandOffBelowTheThresholdStaysBlocked is the reason the threshold exists: a
// choice made on 0.34 reads differently from one made on 0.98, and the probabilities
// are what the log carries to tell them apart.
func TestHandOffBelowTheThresholdStaysBlocked(t *testing.T) {
	cfg := workflowCfg(t, map[string]AgentSpec{
		"review": {Provider: "p", Model: "m", Next: map[string]string{
			"commit": "the work stands as it is",
			"coder":  "there are defects to fix",
		}},
		"coder":  {Provider: "p", Model: "m"},
		"commit": {Provider: "p", Model: "m"},
	})
	cfg.Docker.ModelBaseURL = newDecisionRouter(t, http.StatusOK,
		choice("commit", map[string]float64{"commit": 0.34, "coder": 0.33, "blocked": 0.33})).url()

	path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "review"}, "## t-1\nwork", "results")
	logs := captureLog(t)
	handOff(context.Background(), cfg, cfg.Agents["review"], path)

	if !mailboxHas(cfg.Mailbox.Blocked, "t-1.md") {
		t.Errorf("a choice under the threshold moved the ticket: %v", listing(cfg.Mailbox.Blocked))
	}
	for _, want := range []string{"0.340", "0.60", "commit=0.340"} {
		if !logs.has(want) {
			t.Errorf("the log should carry %q - the weight, the threshold, and the weights it chose between:\n%s",
				want, strings.Join(logs.lines(), "\n"))
		}
	}
}

// TestHandOffExactlyAtTheThresholdMoves: the threshold reads as "at least", so a
// decision sitting exactly on 0.6 is a decision, and a boundary that moved nothing
// would quietly park every ticket that came out even.
func TestHandOffExactlyAtTheThresholdMoves(t *testing.T) {
	cfg := workflowCfg(t, map[string]AgentSpec{
		"review": {Provider: "p", Model: "m", Next: map[string]string{
			"commit": "the work stands as it is",
			"coder":  "there are defects to fix",
		}},
		"coder":  {Provider: "p", Model: "m"},
		"commit": {Provider: "p", Model: "m"},
	})
	cfg.Docker.ModelBaseURL = newDecisionRouter(t, http.StatusOK, choice("commit", map[string]float64{"commit": 0.6, "coder": 0.4})).url()

	path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "review"}, "## t-1\nwork", "results")
	handOff(context.Background(), cfg, cfg.Agents["review"], path)

	if !mailboxHas(cfg.Mailbox.Active, "t-1.md") {
		t.Errorf("a decision exactly at the threshold parked the ticket: %v", listing(cfg.Mailbox.Active))
	}
}

// TestHandOffWithAnAnswerAndNoWeightsStaysBlocked: the choice is nothing to go on
// without the probability behind it, and the threshold has no default to fall back
// on that is not a guess.
func TestHandOffWithAnAnswerAndNoWeightsStaysBlocked(t *testing.T) {
	cfg := workflowCfg(t, map[string]AgentSpec{
		"review": {Provider: "p", Model: "m", Next: map[string]string{
			"commit": "the work stands as it is",
			"coder":  "there are defects to fix",
		}},
		"coder":  {Provider: "p", Model: "m"},
		"commit": {Provider: "p", Model: "m"},
	})
	cfg.Docker.ModelBaseURL = newDecisionRouter(t, http.StatusOK, choice("commit", nil)).url()

	path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "review"}, "## t-1\nwork", "results")
	logs := captureLog(t)
	handOff(context.Background(), cfg, cfg.Agents["review"], path)

	if !mailboxHas(cfg.Mailbox.Blocked, "t-1.md") {
		t.Errorf("an answer with no weights moved the ticket: %v", listing(cfg.Mailbox.Blocked))
	}
	if !logs.has("no probability") {
		t.Errorf("the log should say the answer came with no probability:\n%s", strings.Join(logs.lines(), "\n"))
	}
}

// TestHandOffWhenTheRouterWillNotAnswer is every transport failure at once: a status
// that is not 200, a router that hangs up, and a router that never was. The ticket
// stays in blocked with the reason - and, where there was a response, with it.
func TestHandOffWhenTheRouterWillNotAnswer(t *testing.T) {
	t.Run("a status that is not 200", func(t *testing.T) {
		cfg := workflowCfg(t, map[string]AgentSpec{
			"review": {Provider: "p", Model: "m", Next: map[string]string{
				"commit": "the work stands as it is",
				"coder":  "there are defects to fix",
			}},
			"coder":  {Provider: "p", Model: "m"},
			"commit": {Provider: "p", Model: "m"},
		})
		cfg.Docker.ModelBaseURL = newDecisionRouter(t, http.StatusInternalServerError, `{"error":"model is loading"}`).url()

		path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "review"}, "## t-1\nwork", "results")
		logs := captureLog(t)
		handOff(context.Background(), cfg, cfg.Agents["review"], path)

		if !mailboxHas(cfg.Mailbox.Blocked, "t-1.md") {
			t.Errorf("a failed decision moved the ticket: %v", listing(cfg.Mailbox.Blocked))
		}
		if !logs.has("500") {
			t.Errorf("the log should carry the status:\n%s", strings.Join(logs.lines(), "\n"))
		}
		if !logs.has("model is loading") {
			t.Errorf("the log should carry the response the router gave:\n%s", strings.Join(logs.lines(), "\n"))
		}
	})

	t.Run("a router that is not there", func(t *testing.T) {
		cfg := workflowCfg(t, map[string]AgentSpec{
			"review": {Provider: "p", Model: "m", Next: map[string]string{
				"commit": "the work stands as it is",
				"coder":  "there are defects to fix",
			}},
			"coder":  {Provider: "p", Model: "m"},
			"commit": {Provider: "p", Model: "m"},
		})
		gone := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		url := gone.URL
		gone.Close()
		cfg.Docker.ModelBaseURL = url

		path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "review"}, "## t-1\nwork", "results")
		logs := captureLog(t)
		handOff(context.Background(), cfg, cfg.Agents["review"], path)

		if !mailboxHas(cfg.Mailbox.Blocked, "t-1.md") {
			t.Errorf("a router that would not answer moved the ticket: %v", listing(cfg.Mailbox.Blocked))
		}
		if !logs.has(url) {
			t.Errorf("the log should name the endpoint that failed:\n%s", strings.Join(logs.lines(), "\n"))
		}
	})

	t.Run("no decision model to ask", func(t *testing.T) {
		cfg := workflowCfg(t, map[string]AgentSpec{
			"review": {Provider: "p", Model: "m", Next: map[string]string{
				"commit": "the work stands as it is",
				"coder":  "there are defects to fix",
			}},
			"coder":  {Provider: "p", Model: "m"},
			"commit": {Provider: "p", Model: "m"},
		})
		cfg.Agent.Decision.Model = ""
		router := newDecisionRouter(t, http.StatusOK, choice("commit", map[string]float64{"commit": 1}))
		cfg.Docker.ModelBaseURL = router.url()

		path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "review"}, "## t-1\nwork", "results")
		logs := captureLog(t)
		handOff(context.Background(), cfg, cfg.Agents["review"], path)

		if !mailboxHas(cfg.Mailbox.Blocked, "t-1.md") {
			t.Errorf("a workflow with no model to ask moved the ticket: %v", listing(cfg.Mailbox.Blocked))
		}
		if n := router.asked(); n != 0 {
			t.Errorf("with no model named, the endpoint was still asked %d times", n)
		}
		if !logs.has("agent.decision.model") {
			t.Errorf("the log should name the setting that is missing:\n%s", strings.Join(logs.lines(), "\n"))
		}
	})
}

// TestHandOffToTheReservedStages: blocked leaves the ticket where a finished run
// already left it, and complete runs the completion instead of handing to an agent.
// Neither is anybody's agent, and both may sit in a next map beside agent names.
func TestHandOffToTheReservedStages(t *testing.T) {
	t.Run("blocked", func(t *testing.T) {
		cfg := workflowCfg(t, map[string]AgentSpec{
			"review": {Provider: "p", Model: "m", Next: map[string]string{stageBlocked: "a person should look"}},
		})
		path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "review"}, "## t-1\nwork", "results")
		logs := captureLog(t)
		handOff(context.Background(), cfg, cfg.Agents["review"], path)

		if !mailboxHas(cfg.Mailbox.Blocked, "t-1.md") {
			t.Errorf("the blocked stage moved the ticket out of blocked/: %v", listing(cfg.Mailbox.Blocked))
		}
		if mailboxHas(cfg.Mailbox.Active, "t-1.md") {
			t.Errorf("the blocked stage queued the ticket: %v", listing(cfg.Mailbox.Active))
		}
		// Said as what it is: a stage the agent named, not the default it never
		// thought about.
		if !logs.has("names blocked as its only next stage") {
			t.Errorf("the log should say the agent chose blocked:\n%s", strings.Join(logs.lines(), "\n"))
		}
	})

	// complete is the completion the command runs, in process, with the command's
	// own refusal: a ticket whose branch has nothing on it is not finished, and the
	// workflow does not finish it any more gently than the CLI would.
	t.Run("complete refuses work that is not there", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git is not installed")
		}
		cfg := workflowCfg(t, map[string]AgentSpec{
			"commit": {Provider: "p", Model: "m", Next: map[string]string{stageComplete: ""}},
		})
		repo := t.TempDir()
		gitRepo(t, repo)
		cfg.Docker.WorkDir = repo
		cfg.Git.WorktreeDir = filepath.Join(t.TempDir(), "wt")

		path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "no-branch-1a1a1a1a", Agent: "commit"}, "## work", "done")
		logs := captureLog(t)
		handOff(context.Background(), cfg, cfg.Agents["commit"], path)

		if !logs.has("complete") {
			t.Errorf("the log should say the completion was attempted:\n%s", strings.Join(logs.lines(), "\n"))
		}
		if !logs.has("branch") {
			t.Errorf("the log should carry the command's reason:\n%s", strings.Join(logs.lines(), "\n"))
		}
		if !mailboxHas(cfg.Mailbox.Blocked, "no-branch-1a1a1a1a.md") {
			t.Errorf("a refused completion should leave the ticket in blocked/: %v", listing(cfg.Mailbox.Blocked))
		}
		if mailboxHas(cfg.Mailbox.Complete, "no-branch-1a1a1a1a.md") {
			t.Errorf("a refused completion moved the ticket to complete/")
		}
	})

	// And the success path: the merge, the ticket in complete/, the branch gone.
	t.Run("complete finishes a ticket that is ready", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git is not installed")
		}
		if _, err := exec.LookPath("go"); err != nil {
			t.Skip("go is not installed")
		}
		const id = "ready-1a2b3c4d"
		cfg := completeFixtures(t, id)
		cfg.Mailbox.TaskExt = []string{".md"}
		cfg.Agents = map[string]AgentSpec{"commit": {Provider: "p", Model: "m", Next: map[string]string{stageComplete: ""}}}

		// Leave work on the branch the way a run does.
		wt, err := worktreeFor(cfg, id)
		if err != nil {
			t.Fatalf("worktreeFor: %v", err)
		}
		if err := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte("the work\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		commitIn(t, wt, "add the feature")

		path := filepath.Join(cfg.Mailbox.Blocked, id+".md")
		logs := captureLog(t)
		handOff(context.Background(), cfg, cfg.Agents["commit"], path)

		if !mailboxHas(cfg.Mailbox.Complete, id+".md") {
			t.Errorf("the complete stage did not finish the ticket: blocked %v, complete %v",
				listing(cfg.Mailbox.Blocked), listing(cfg.Mailbox.Complete))
		}
		if b := branchOut(t, cfg.Docker.WorkDir, id); b != "" {
			t.Errorf("branch %s still exists: %q", id, b)
		}
		if !logs.has("finished") {
			t.Errorf("the log should say the ticket is finished:\n%s", strings.Join(logs.lines(), "\n"))
		}
	})
}

// TestHandOffStopsAtTheHopCap is the end of a chain that would loop: the cap is
// counted from the ticket's own history, so a server that restarted in the middle
// counts the same number, and the log says how many times it changed hands.
func TestHandOffStopsAtTheHopCap(t *testing.T) {
	agents := map[string]AgentSpec{
		"coder":  {Provider: "p", Model: "m", Next: map[string]string{"review": ""}},
		"review": {Provider: "p", Model: "m", Next: map[string]string{"coder": ""}},
	}

	// A ticket one hand-off short of the cap still moves. The count comes from the
	// ticket's history, where n hand-offs are the n+1 attempts that made them.
	t.Run("one hop short", func(t *testing.T) {
		cfg := workflowCfg(t, agents)
		path := workflowTicket(t, cfg.Mailbox.Blocked,
			task.Header{ID: "t-1", Agent: "coder", History: historyEntries(DefaultMaxHops)}, "## t-1\nwork", "results")
		handOff(context.Background(), cfg, cfg.Agents["coder"], path)

		if !mailboxHas(cfg.Mailbox.Active, "t-1.md") {
			t.Errorf("a ticket with %d hand-offs behind it should still move: %v",
				DefaultMaxHops-1, listing(cfg.Mailbox.Active))
		}
	})

	t.Run("at the cap", func(t *testing.T) {
		cfg := workflowCfg(t, agents)
		path := workflowTicket(t, cfg.Mailbox.Blocked,
			task.Header{ID: "t-1", Agent: "coder", History: historyEntries(DefaultMaxHops + 1)}, "## t-1\nwork", "results")
		logs := captureLog(t)
		handOff(context.Background(), cfg, cfg.Agents["coder"], path)

		if !mailboxHas(cfg.Mailbox.Blocked, "t-1.md") {
			t.Errorf("a ticket at the cap should stay in blocked/: %v", listing(cfg.Mailbox.Blocked))
		}
		if mailboxHas(cfg.Mailbox.Active, "t-1.md") {
			t.Errorf("a ticket at the cap was handed on anyway: %v", listing(cfg.Mailbox.Active))
		}
		if !logs.has(strconv.Itoa(DefaultMaxHops)) || !logs.has("agent.maxHops") {
			t.Errorf("the log should give the count and the setting it hit:\n%s", strings.Join(logs.lines(), "\n"))
		}
	})

	t.Run("the cap is counted before anything is asked", func(t *testing.T) {
		cfg := workflowCfg(t, map[string]AgentSpec{
			"review": {Provider: "p", Model: "m", Next: map[string]string{
				"commit": "the work stands as it is",
				"coder":  "there are defects to fix",
			}},
			"coder":  {Provider: "p", Model: "m"},
			"commit": {Provider: "p", Model: "m"},
		})
		router := newDecisionRouter(t, http.StatusOK, choice("commit", map[string]float64{"commit": 1}))
		cfg.Docker.ModelBaseURL = router.url()

		path := workflowTicket(t, cfg.Mailbox.Blocked,
			task.Header{ID: "t-1", Agent: "review", History: historyEntries(DefaultMaxHops + 1)}, "## t-1\nwork", "results")
		handOff(context.Background(), cfg, cfg.Agents["review"], path)

		if n := router.asked(); n != 0 {
			t.Errorf("a ticket at the cap asked a model %d times, want nothing asked of it", n)
		}
	})

	t.Run("a configured cap", func(t *testing.T) {
		cfg := workflowCfg(t, agents)
		cfg.Agent.MaxHops = 2
		path := workflowTicket(t, cfg.Mailbox.Blocked,
			task.Header{ID: "t-1", Agent: "coder", History: historyEntries(3)}, "## t-1\nwork", "results")
		handOff(context.Background(), cfg, cfg.Agents["coder"], path)

		if mailboxHas(cfg.Mailbox.Active, "t-1.md") {
			t.Errorf("agent.maxHops 2 should stop a ticket with 2 hand-offs behind it: %v", listing(cfg.Mailbox.Active))
		}
	})

	// The count is the ticket's own history and nothing the process remembered, so a
	// restart - which is what a fresh mailbox and a new config stand in for here -
	// stops the same ticket the same way.
	t.Run("a cap the same ticket hits twice", func(t *testing.T) {
		cfg := workflowCfg(t, agents)
		history := historyEntries(DefaultMaxHops + 1)
		for attempt := range 2 {
			blocked := filepath.Join(t.TempDir(), "blocked")
			if err := os.MkdirAll(blocked, 0o755); err != nil {
				t.Fatal(err)
			}
			path := workflowTicket(t, blocked, task.Header{ID: "t-1", Agent: "coder", History: history}, "## t-1\nwork", "results")
			handOff(context.Background(), cfg, cfg.Agents["coder"], path)
			if mailboxHas(cfg.Mailbox.Active, "t-1.md") {
				t.Fatalf("attempt %d handed on a ticket at the cap", attempt+1)
			}
			if !mailboxHas(blocked, "t-1.md") {
				t.Fatalf("attempt %d moved the ticket out of the directory it was in", attempt+1)
			}
		}
	})
}

// TestHandedOnTicketIsHeldByAnUnmetDependsOn: the hand-off queues the ticket and the
// mailbox decides when it runs, so a ticket whose dependencies are not finished sits
// in the queue, bare, exactly as one a person sent would.
func TestHandedOnTicketIsHeldByAnUnmetDependsOn(t *testing.T) {
	// A container that sits in its first request for 400ms and then hangs up: long
	// enough for a poll to see the claim it makes, short enough that the run lands
	// before the test ends.
	delayedDocker(t, 400*time.Millisecond)
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder":  {Provider: "p", Model: "m", Max: 1, Next: map[string]string{"review": ""}},
		"review": {Provider: "p", Model: "m", Max: 1},
	})

	const ticket, dep = "held-on-1a2b3c4d", "held-dep-4d5e6f70"
	depPath := depTicket(t, blocked, dep) // parked in blocked: not finished
	path := writeTask(t, blocked, task.Header{
		ID: ticket, Agent: "coder", Priority: 5, DependsOn: []string{dep},
	}, "## "+ticket+"\n")
	if err := appendResults(path, "coder", "run-1", "the work"); err != nil {
		t.Fatalf("appendResults: %v", err)
	}

	handOff(context.Background(), cfg, cfg.Agents["coder"], path)

	if !mailboxHas(active, ticket+".md") {
		t.Fatalf("the hand-off did not queue the ticket: %v", listing(active))
	}
	if got := ticketAgent(t, active, ticket); got != "review" {
		t.Fatalf("the queued ticket names %q, want review", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveMailbox(ctx, holderOf(cfg), active, newSubmissions())

	// The dependency is unmet for the whole of the watch, so nothing is claimed:
	// the name stays bare, the ticket stays put, and no run is started for it.
	time.Sleep(400 * time.Millisecond)
	if got := len(wipOf(active, ticket)); got != 0 {
		t.Errorf("the held ticket was claimed %d time(s) while %s is unfinished", got, dep)
	}
	if !mailboxHas(active, ticket+".md") {
		t.Errorf("the held ticket stopped being a queued task: %v", listing(active))
	}
	if mailboxHas(blocked, ticket+".md") {
		t.Errorf("the held ticket went back to blocked/: %v", listing(blocked))
	}

	// Finish the dependency and the ticket is claimed like any other, with its
	// depends-on still on it: the hand-off rewrote the agent and nothing else.
	if _, err := moveTask(depPath, cfg.Mailbox.Complete, cfg.Mailbox.TaskExt); err != nil {
		t.Fatalf("moving the dependency to complete: %v", err)
	}
	eventually(t, 10*time.Second, "the ticket to be claimed once its dependency is finished", func() bool {
		return len(wipOf(active, ticket)) == 1
	})

	// Let the run land before the directories go away.
	cancel()
	eventually(t, 10*time.Second, "the ticket to come back to blocked", func() bool {
		_, err := os.Stat(filepath.Join(blocked, ticket+".md"))
		return err == nil
	})
}

// TestRunAgentHandsOnAfterAWellEndedRun is the wiring: a run that submitted and
// exited 0 hands the ticket on at the end of runAgent, with the header rewritten,
// which is what `task send <id> <agent>` produces.
func TestRunAgentHandsOnAfterAWellEndedRun(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	agent.Next = map[string]string{"review": ""}
	cfg.Agents["review"] = AgentSpec{Provider: "p", Model: "m"}

	script := filepath.Join(t.TempDir(), "fake-pi.sh")
	if err := os.WriteFile(script, []byte(fakePiScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// The submission the run made, claimed in the store the way the SubmitResults
	// tool claims it: this is what makes a run one that ended well.
	stub := newSubmissions()
	if !stub.take(rpcTestRun) {
		t.Fatal("the first submission is never refused")
	}
	runAgainstFakePi(t, cfg, agent, wip, script, stub, "")

	active, blocked := cfg.Mailbox.Active, cfg.Mailbox.Blocked
	if !mailboxHas(active, rpcTestID+".md") {
		t.Fatalf("the ticket was not handed on to active/: blocked %v, active %v",
			listing(blocked), listing(active))
	}
	if got := ticketAgent(t, active, rpcTestID); got != "review" {
		t.Errorf("the ticket names %q, want review", got)
	}
	if mailboxHas(blocked, rpcTestID+".md") {
		t.Errorf("the ticket is in blocked/ as well as queued: %v", listing(blocked))
	}

	// The run it just made is in the history it hands on with, so the next stage
	// reads what happened and the hop count has somewhere to come from.
	data, err := os.ReadFile(filepath.Join(active, rpcTestID+".md"))
	if err != nil {
		t.Fatal(err)
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the handed-on ticket does not parse: %v", err)
	}
	if len(header.History) != 1 || header.History[0].Run != rpcTestRun {
		t.Errorf("history = %+v, want the run that just ended", header.History)
	}
}

// TestRunAgentDoesNotHandOnAFailedRun: only a run that submitted and ended on its
// own terms advances a ticket. A run that never filed anything, however it exited,
// leaves the ticket in blocked with the agent that ran, for a person to read.
func TestRunAgentDoesNotHandOnAFailedRun(t *testing.T) {
	cfg, agent, wip := rpcFixture(t)
	agent.Next = map[string]string{"review": ""}
	cfg.Agents["review"] = AgentSpec{Provider: "p", Model: "m"}
	agent.Nudges = -1 // nothing filed is nothing to nudge about, so nothing asks again

	script := filepath.Join(t.TempDir(), "fake-pi.sh")
	if err := os.WriteFile(script, []byte(fakePiScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Nothing filed this run's results: a run that talked and never submitted, exit
	// code 0 and all, which is exactly how a lost run looks like a finished one.
	runAgainstFakePi(t, cfg, agent, wip, script, newSubmissions(), "")

	active, blocked := cfg.Mailbox.Active, cfg.Mailbox.Blocked
	if !mailboxHas(blocked, rpcTestID+".md") {
		t.Fatalf("a failed run's ticket is not in blocked/: %v", listing(blocked))
	}
	if mailboxHas(active, rpcTestID+".md") {
		t.Errorf("a failed run handed the ticket on: %v", listing(active))
	}
	if got := ticketAgent(t, blocked, rpcTestID); got != agent.Name {
		t.Errorf("the ticket names %q, want the agent that ran and failed", got)
	}
}

// TestHandOffThatCannotPublishLeavesTheTicketWhereItWas: the queue already holds a
// file under the name the hand-off would publish, so the move cannot finish. The
// ticket goes back to blocked under its plain name and nothing is left frozen or
// worked-on mid-move, which is the state a person can read and re-send.
func TestHandOffThatCannotPublishLeavesTheTicketWhereItWas(t *testing.T) {
	cfg := workflowCfg(t, map[string]AgentSpec{
		"coder":  {Provider: "p", Model: "m", Next: map[string]string{"review": ""}},
		"review": {Provider: "p", Model: "m"},
	})
	path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "coder"}, "## t-1\nwork", "results")

	// Somebody else's file already holds the name in the queue: not a task the
	// mailbox can claim, but enough to refuse the rename.
	occupied := filepath.Join(cfg.Mailbox.Active, "t-1.md")
	if err := os.WriteFile(occupied, []byte("not a task, and not ours to move\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	logs := captureLog(t)
	handOff(context.Background(), cfg, cfg.Agents["coder"], path)

	if !mailboxHas(cfg.Mailbox.Blocked, "t-1.md") {
		t.Errorf("the ticket did not go back to blocked/: %v", listing(cfg.Mailbox.Blocked))
	}
	// What came back names the stage the workflow chose: the decision was made and
	// written before the move failed, so a person reading it sees where the ticket
	// was going and moves it, rather than working out the answer again.
	if got := ticketAgent(t, cfg.Mailbox.Blocked, "t-1"); got != "review" {
		t.Errorf("the ticket that came back names %q, want the stage the workflow chose", got)
	}
	if len(logs.lines()) == 0 {
		t.Errorf("a hand-off that could not publish said nothing about it")
	}

	// Nothing left mid-move: no editing name, no worked name, in either directory.
	for _, dir := range []string{cfg.Mailbox.Active, cfg.Mailbox.Blocked} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), task.FrozenSuffix) || strings.HasSuffix(e.Name(), task.WIPSuffix) {
				t.Errorf("%s was left mid-move in %s", e.Name(), dir)
			}
		}
	}
}

// historyEntries is a ticket's history of n attempts, the shape the server writes:
// the counter the hop cap reads.
func historyEntries(n int) []task.HistoryEntry {
	out := make([]task.HistoryEntry, 0, n)
	for i := range n {
		out = append(out, task.HistoryEntry{
			Run:   fmt.Sprintf("run-%02d", i),
			Agent: "coder",
			Start: time.Unix(int64(1700000000+i*600), 0),
			End:   time.Unix(int64(1700000000+i*600+60), 0),
			Exit:  0,
		})
	}
	return out
}

// TestDecisionStateSpendsItsBudgetOnBothHalves is the state's arithmetic: a half that
// needs little leaves the rest to the other, and two halves that both need more are
// each held to their own share - the leftover of one buys nothing the other wanted,
// since neither reads the other's prose.
func TestDecisionStateSpendsItsBudgetOnBothHalves(t *testing.T) {
	t.Run("a whole pair spends nothing", func(t *testing.T) {
		got := buildDecisionState("the ticket", "the submission", DefaultDecisionTicket, DefaultDecisionResult)
		if got.TicketDropped != 0 || got.ResultDropped != 0 {
			t.Errorf("a pair that fits was cut: %+v", got)
		}
		if got.Text != "the ticket\n\nthe submission" {
			t.Errorf("state = %q, want the ticket, a blank line, and the submission", got.Text)
		}
		if got.TicketTok != stateTokens("the ticket") || got.ResultTok != stateTokens("\n\nthe submission") {
			t.Errorf("token counts = %d and %d, want the two halves measured as they stand",
				got.TicketTok, got.ResultTok)
		}
	})

	// The ticket is over its own 5000 tokens, but the submission is nowhere near its
	// 3000, and the 8000 they were given together is what the ticket may spend.
	t.Run("the short half lends its share", func(t *testing.T) {
		ticket := strings.Repeat("t", 24_000)  // 6000 tokens, over its own share
		submission := strings.Repeat("r", 800) // 201 tokens with the blank line

		got := buildDecisionState(ticket, submission, DefaultDecisionTicket, DefaultDecisionResult)
		if got.TicketDropped != 0 {
			t.Errorf("the ticket lost %d bytes while the submission sat on its share", got.TicketDropped)
		}
		if total := got.TicketTok + got.ResultTok; total > DefaultDecisionTicket+DefaultDecisionResult {
			t.Errorf("the state is %d tokens, over the %d the two shares add to",
				total, DefaultDecisionTicket+DefaultDecisionResult)
		}
	})

	// Both over: each is cut to its own share, so the state is well under the total
	// and neither half crowds the other out.
	t.Run("both over their own shares", func(t *testing.T) {
		got := buildDecisionState(strings.Repeat("t", 40_000), strings.Repeat("r", 40_000),
			DefaultDecisionTicket, DefaultDecisionResult)

		if got.TicketTok > DefaultDecisionTicket || got.ResultTok > DefaultDecisionResult {
			t.Errorf("ticket %d tokens of %d, submission %d of %d: a half went over its share",
				got.TicketTok, DefaultDecisionTicket, got.ResultTok, DefaultDecisionResult)
		}
		if got.TicketDropped == 0 || got.ResultDropped == 0 {
			t.Errorf("both halves were over and neither lost anything: %+v", got)
		}
	})

	// A missing submission is a run that filed nothing, which the workflow never
	// hands on. The state is then the ticket alone, with no blank line after it.
	t.Run("a ticket with no submission", func(t *testing.T) {
		got := buildDecisionState("the ticket", "", DefaultDecisionTicket, DefaultDecisionResult)
		if got.Text != "the ticket" || got.ResultTok != 0 {
			t.Errorf("state = %q with %d submission tokens, want the ticket alone", got.Text, got.ResultTok)
		}
	})
}

// TestHandOffMarksWhatTheStateDropped is the same arithmetic on the way to a real
// request: the halves cut to fit carry a line saying how much of themselves is
// missing, so the model is not asked to read a fragment as the whole of it, and the
// log says what was spent and what was dropped.
func TestHandOffMarksWhatTheStateDropped(t *testing.T) {
	cfg := workflowCfg(t, map[string]AgentSpec{
		"review": {Provider: "p", Model: "m", Next: map[string]string{
			"commit": "the work stands as it is",
			"coder":  "there are defects to fix",
		}},
		"coder":  {Provider: "p", Model: "m"},
		"commit": {Provider: "p", Model: "m"},
	})
	tiny := 100 // tokens, for each half: 400 bytes, and both halves longer than that
	cfg.Agent.Decision.Ticket = &tiny
	cfg.Agent.Decision.Result = &tiny
	router := newDecisionRouter(t, http.StatusOK,
		choice("commit", map[string]float64{"commit": 0.9, "coder": 0.1}))
	cfg.Docker.ModelBaseURL = router.url()

	prose := "the finding at the top of the ticket" + strings.Repeat(" t", 1200) + " the tail nobody reaches"
	results := "the finding at the top of the submission" + strings.Repeat(" r", 400) + " the tail nobody reaches"
	path := workflowTicket(t, cfg.Mailbox.Blocked, headerOf("t-1", "review"), prose, results)

	logs := captureLog(t)
	handOff(context.Background(), cfg, cfg.Agents["review"], path)

	_, req := router.request(t)
	if !strings.HasPrefix(req.State, "the finding at the top of the ticket") {
		t.Errorf("the state does not open with the ticket:\n%.200s", req.State)
	}
	for _, want := range []string{"bytes of the ticket dropped", "bytes of the submission dropped"} {
		if !strings.Contains(req.State, want) {
			t.Errorf("the state carries no marker for %s:\n%s", want, req.State)
		}
	}
	if strings.Contains(req.State, "the tail nobody reaches") {
		t.Errorf("the state reached the end of a half it was told to cut:\n%s", req.State)
	}

	for _, want := range []string{
		fmt.Sprintf("ticket %d of %d", tiny, tiny),
		fmt.Sprintf("submission %d of %d", tiny, tiny),
		"were dropped to fit it",
	} {
		if !logs.has(want) {
			t.Errorf("the log should say %q:\n%s", want, strings.Join(logs.lines(), "\n"))
		}
	}
}

// TestHandOffOfALongTicketStillAsksOnceAndMoves is the same truncation from the
// other end: a ticket and a submission both longer than the state are a decision that
// fits, and a decision that fits moves the ticket.
func TestHandOffOfALongTicketStillAsksOnceAndMoves(t *testing.T) {
	cfg := workflowCfg(t, map[string]AgentSpec{
		"review": {Provider: "p", Model: "m", Next: map[string]string{
			"commit": "the work stands as it is",
			"coder":  "there are defects to fix",
		}},
		"coder":  {Provider: "p", Model: "m"},
		"commit": {Provider: "p", Model: "m"},
	})
	router := newDecisionRouter(t, http.StatusOK, choice("coder", map[string]float64{"coder": 0.77, "commit": 0.23}))
	cfg.Docker.ModelBaseURL = router.url()

	path := workflowTicket(t, cfg.Mailbox.Blocked, headerOf("t-1", "review"),
		strings.Repeat("the ticket, at length. ", 5000), strings.Repeat("the submission, at length. ", 5000))
	handOff(context.Background(), cfg, cfg.Agents["review"], path)

	if n := router.asked(); n != 1 {
		t.Errorf("the decision endpoint was asked %d times, want one request whatever the length", n)
	}
	_, req := router.request(t)
	if got := stateTokens(req.State); got > DefaultDecisionTicket+DefaultDecisionResult {
		t.Errorf("the state went over the total budget: %d tokens", got)
	}
	if !mailboxHas(cfg.Mailbox.Active, "t-1.md") {
		t.Fatalf("a decision on a long ticket did not move it: %s", listing(cfg.Mailbox.Active))
	}
	if got := ticketAgent(t, cfg.Mailbox.Active, "t-1"); got != "coder" {
		t.Errorf("the queued ticket names %q, want coder", got)
	}
}

// TestHandedOnTicketsWaitBehindTheAgentsMax: the hand-off queues every ticket it is
// given and the mailbox decides how many run, so a stage with max of one takes them
// one at a time. The second stays queued under its plain name rather than going back
// to blocked, which is where a person would look and find nothing wrong with it.
func TestHandedOnTicketsWaitBehindTheAgentsMax(t *testing.T) {
	// A container that sits in its first request, so a claim is visible long enough
	// to say the other ticket was held rather than started.
	delayedDocker(t, 600*time.Millisecond)
	cfg, active, blocked := queuedCfg(t, map[string]AgentSpec{
		"coder":  {Provider: "p", Model: "m", Max: 2, Next: map[string]string{"review": ""}},
		"review": {Provider: "p", Model: "m", Max: 1},
	})

	const first, second = "first-1a2b3c4d", "second-5e6f7081"
	for _, id := range []string{first, second} {
		path := writeTask(t, blocked, headerOf(id, "coder"), "## "+id+"\n")
		if err := appendResults(path, "coder", "run-1", "the work"); err != nil {
			t.Fatalf("appendResults %s: %v", id, err)
		}
		handOff(context.Background(), cfg, cfg.Agents["coder"], path)
	}
	for _, id := range []string{first, second} {
		if got := headerAgent(filepath.Join(active, id+".md")); got != "review" {
			t.Errorf("%s was queued as %q, want review", id, got)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveMailbox(ctx, holderOf(cfg), active, newSubmissions())

	// One of them starts; review's max is one, so the other waits in the queue.
	eventually(t, 10*time.Second, "one of the two tickets to be claimed", func() bool {
		return len(wipOf(active, first))+len(wipOf(active, second)) == 1
	})
	if running := len(wipOf(active, first)) + len(wipOf(active, second)); running != 1 {
		t.Errorf("%d tickets are running at once, want review's max of 1 to hold one back", running)
	}
	held, started := first, second
	if len(wipOf(active, first)) == 1 {
		held, started = second, first
	}
	if !mailboxHas(active, held+".md") {
		t.Errorf("the held ticket stopped being a queued task: %s", listing(active))
	}
	if mailboxHas(blocked, held+".md") {
		t.Errorf("the held ticket went back to blocked/: %s", listing(blocked))
	}

	// Stop the watch and let the run that did start land, before the directories go
	// away. The one that never started has nowhere to go: it is still queued, which
	// is the whole of what holding it means.
	cancel()
	eventually(t, 10*time.Second, "the run that started to come back to blocked", func() bool {
		_, err := os.Stat(filepath.Join(blocked, started+".md"))
		return err == nil
	})
	if !mailboxHas(active, held+".md") {
		t.Errorf("the ticket that never ran left the queue: %s", listing(active))
	}
}

// twoCandidates is the config and ticket the key tests hand off: a review that
// offers two stages, and a ticket shaped like a finished run.
func twoCandidates(t *testing.T) (*OrcAiConfig, string) {
	t.Helper()
	cfg := workflowCfg(t, map[string]AgentSpec{
		"review": {Provider: "p", Model: "m", Next: map[string]string{
			"commit": "the work stands as it is",
			"coder":  "there are defects to fix",
		}},
		"coder":  {Provider: "p", Model: "m", Next: map[string]string{"review": ""}},
		"commit": {Provider: "p", Model: "m", Next: map[string]string{"complete": ""}},
	})
	path := workflowTicket(t, cfg.Mailbox.Blocked, task.Header{ID: "t-1", Agent: "review"},
		"## t-1\nbuild the thing", "## Results\n\nEverything builds; two nits left.")
	return cfg, path
}

// TestHandOffSendsTheKeyFromAFile: the key file holds the key and nothing else, and
// what goes on the wire is a bearer token made of it.
func TestHandOffSendsTheKeyFromAFile(t *testing.T) {
	cfg, path := twoCandidates(t)
	keyPath := filepath.Join(t.TempDir(), "api-key")
	if err := os.WriteFile(keyPath, []byte("s3cret-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.Agent.Decision.KeyFile = keyPath
	router := newDecisionRouter(t, http.StatusOK, choice("commit", map[string]float64{"commit": 0.93, "coder": 0.07}))
	cfg.Docker.ModelBaseURL = router.url()

	logs := captureLog(t)
	handOff(context.Background(), cfg, cfg.Agents["review"], path)

	if got, want := router.authorization(t), "Bearer s3cret-key"; got != want {
		t.Errorf("Authorization = %q, want %q", got, want)
	}
	// The source is named and the key is not: a refusal has to say where the key
	// came from without ever printing it.
	if !strings.Contains(strings.Join(logs.lines(), "\n"), keyPath) {
		t.Errorf("the log does not name the key's source %s:\n%s", keyPath, strings.Join(logs.lines(), "\n"))
	}
	if strings.Contains(strings.Join(logs.lines(), "\n"), "s3cret-key") {
		t.Errorf("the log carries the key itself:\n%s", strings.Join(logs.lines(), "\n"))
	}
}

// TestHandOffSendsNoKeyWhenNoneIsConfigured: a router that wants no key is the
// default, so no Authorization header goes out at all.
func TestHandOffSendsNoKeyWhenNoneIsConfigured(t *testing.T) {
	cfg, path := twoCandidates(t)
	router := newDecisionRouter(t, http.StatusOK, choice("commit", map[string]float64{"commit": 0.93, "coder": 0.07}))
	cfg.Docker.ModelBaseURL = router.url()

	captureLog(t)
	handOff(context.Background(), cfg, cfg.Agents["review"], path)

	if got := router.authorization(t); got != "" {
		t.Errorf("Authorization = %q, want no header when no key is configured", got)
	}
}

// TestHandOffWithAKeyFileThatIsNotThereStaysBlocked: a key that cannot be read is a
// refusal before the router is asked anything, not a request without it.
func TestHandOffWithAKeyFileThatIsNotThereStaysBlocked(t *testing.T) {
	cfg, path := twoCandidates(t)
	cfg.Agent.Decision.KeyFile = filepath.Join(t.TempDir(), "absent")
	router := newDecisionRouter(t, http.StatusOK, choice("commit", map[string]float64{"commit": 0.93, "coder": 0.07}))
	cfg.Docker.ModelBaseURL = router.url()

	logs := captureLog(t)
	handOff(context.Background(), cfg, cfg.Agents["review"], path)

	if n := router.asked(); n != 0 {
		t.Errorf("the router was asked %d times, want none when the key cannot be read", n)
	}
	if !strings.Contains(strings.Join(logs.lines(), "\n"), "keyFile") {
		t.Errorf("the log does not say the key file could not be read:\n%s", strings.Join(logs.lines(), "\n"))
	}
	if got := wipOf(cfg.Mailbox.Active, "t-1"); len(got) != 0 {
		t.Errorf("t-1 is left claimed: %v", got)
	}
}
