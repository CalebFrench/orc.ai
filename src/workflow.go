// The hand-off: what a run that ended well does on its way back from the mailbox.
//
// An agent's config may say what comes after it, as agents.<name>.next: a map from
// the stage that may follow to the question that picks it. One candidate is taken
// as it stands; several are decided by one request to the decision model the server
// names once, agent.decision.model, which is given the ticket and the submission
// the run just made and answers with one of them. Two stages belong to the pipeline
// rather than to any agent and may appear in a map beside agent names: blocked,
// which leaves the ticket where the end of a run already put it, and complete,
// which runs the completion instead of handing on.
//
// Moving a ticket is what `task send <id> <agent>` does and nothing more: rewrite
// the header's agent and hand the file to the mailbox, where the usual rules decide
// when it runs - an unmet depends-on holds it in the queue, a full agent holds it in
// the queue, and no run starts that agents.<name>.max does not allow.
//
// What the workflow adds to that move is the ticket's own count of the times a model
// has been asked what happens to it, kept in the header as `decisions` and capped by
// agent.maxHops. It counts answers, not runs: a send, a cancel, a timeout and a run
// that never submitted are a person's business or an accident, and none of them is
// this workflow looping. See decisionCount.
//
// Which is also where the cap does not reach, and by design: a stage with one next
// stage asks nobody anything, so nothing is counted, and such a chain may circle for
// ever. A person who wants that circle bounded gives the stage a second candidate,
// which is what puts a model in the middle of it.
//
// What a run hands on is only ever one agent's declaration, read after the run
// finished, never something the ticket decides for itself.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/CalebFrench/task"
)

// decisionQuestionName is the one question a multi-candidate hand-off is decided
// by, and decisionInstructions the words it is asked in. Both are the same for
// every workflow: what varies is the criteria, one per candidate stage.
const (
	decisionQuestionName = "next"
	decisionInstructions = "What happens to this ticket now?"
)

// decisionEndpoint is the path on the router that takes a state and a set of
// options and answers with one of them, and decisionTimeout how long a hand-off
// waits for the answer. It is one request on the score pass, with no tool loop and
// no pi in the middle of it.
const (
	decisionEndpoint = "/v1/systemone"
	decisionTimeout  = 2 * time.Minute
)

// decisionRequest is the body of that one call: the model, the state, and the
// question whose criteria are the candidate stages and the question each carries.
type decisionRequest struct {
	Model     string                      `json:"model"`
	State     string                      `json:"state"`
	Questions map[string]decisionQuestion `json:"questions"`
}

type decisionQuestion struct {
	Type         string            `json:"type"`
	Instructions string            `json:"instructions"`
	Criteria     map[string]string `json:"criteria"`
}

// decisionResponse carries one answer per question, keyed the way the request
// keyed them. Only the next question is ever asked, and only it is read.
type decisionResponse struct {
	Answers map[string]decisionAnswer `json:"answers"`
}

// decisionAnswer is one question's answer: the option it picked, and how much it
// meant it. A choice is nothing to go on without its probability; see the threshold.
type decisionAnswer struct {
	Choice        string             `json:"choice"`
	Probabilities map[string]float64 `json:"probabilities"`
}

// nextStages is what follows this agent's run, with the default written out: an
// agent that names no stage has exactly one, blocked, and its ticket waits for a
// person where the run left it.
func nextStages(agent AgentSpec) map[string]string {
	if len(agent.Next) == 0 {
		return map[string]string{stageBlocked: ""}
	}
	return agent.Next
}

// onlyCandidate is the single candidate of a one-stage map, and whether that was
// the whole of the choosing: no model is asked anything when there is one option,
// and its question may be empty because nothing reads it.
func onlyCandidate(next map[string]string) (string, bool) {
	if len(next) != 1 {
		return "", false
	}
	for stage := range next {
		return stage, true
	}
	return "", false
}

// handOff decides what follows a run that submitted and exited well, and does it.
// The ticket is where the mailbox put it at the end of the run: back in blocked,
// under its plain name, with this run in its history.
//
// It never fails a run that went well. Every answer it cannot act on - no decision,
// a decision that named nothing it could act on, a router that would not answer, a
// ticket whose judge has been asked and answered too many times - leaves the ticket
// where it already is and says why in the log, which is the behaviour every agent has
// today.
func handOff(ctx context.Context, cfg *OrcAiConfig, agent AgentSpec, taskPath string) {
	exts := cfg.Mailbox.TaskExt
	id := task.Stem(taskPath, exts)

	data, err := os.ReadFile(taskPath)
	if err != nil {
		log.Printf("workflow[%s]: reading the ticket to decide what follows it: %v", id, err)
		return
	}
	header, body, err := task.Parse(data)
	if err != nil {
		log.Printf("workflow[%s]: %v: it stays in %s", id, err, cfg.Mailbox.Blocked)
		return
	}

	next := nextStages(agent)
	single, only := onlyCandidate(next)
	if only && single == stageBlocked {
		// Either the default, where nothing was declared, or the declaration of it:
		// an agent that names blocked as its one stage has said the same thing.
		if agent.Next == nil {
			log.Printf("workflow[%s]: %s declares no next stage: it stays in %s for a person",
				id, agent.Name, cfg.Mailbox.Blocked)
			return
		}
		log.Printf("workflow[%s]: %s names %s as its only next stage: it stays there for a person",
			id, agent.Name, stageBlocked)
		return
	}

	// Anything else can keep a ticket circulating - coder, review, coder - so the
	// cap is consulted before a model is asked anything. What it caps is the number
	// on the ticket: how many times a model has been asked what happens to it and
	// answered. Nothing in this process holds the count, so a restarted server does
	// not deal a looping ticket a fresh set of hops.
	if hops := decisionCount(header); hops >= cfg.Agent.HopLimit() {
		log.Printf("workflow[%s]: a model has already decided what happens to it %d time(s), which is the cap agent.maxHops sets: it stays in %s for a person",
			id, hops, cfg.Mailbox.Blocked)
		return
	}

	stage := single
	answered := false
	if !only {
		s, ok := decideStage(ctx, cfg, id, next, body)
		if !ok {
			return
		}
		stage, answered = s, true
	}

	// An answer the workflow acted on is one more decision on the ticket, written
	// now rather than at the start of the next run: a server that stops between the
	// decision and that run, or a ticket re-read after a reload, holds the same
	// count. A hand-off that moves the ticket carries the number with the move.
	decisions := decisionCount(header)
	if answered {
		decisions++
	}

	switch stage {
	case stageBlocked:
		// An answer of blocked is still an answer the workflow acted on, and the
		// ticket is not moving, so the count gets written where it stands.
		if answered {
			recordDecisions(cfg, id, taskPath, decisions)
		}
		log.Printf("workflow[%s]: to %s: it stays there for a person", id, stageBlocked)
	case stageComplete:
		// The count goes on before the completion is attempted: a ticket the
		// complete command refuses stays for a person holding the decisions it has.
		if answered {
			recordDecisions(cfg, id, taskPath, decisions)
		}
		finishTicket(cfg, id)
	default:
		handTo(cfg, id, stage, taskPath, decisions)
	}
}

// decideStage asks the decision model between the candidates and reads its answer
// as a stage. The second result is whether there is a stage to act on: no is a
// ticket left in blocked, with the reason in the log by now.
func decideStage(ctx context.Context, cfg *OrcAiConfig, id string, next map[string]string, body []byte) (string, bool) {
	base := strings.TrimSuffix(strings.TrimSpace(cfg.Docker.ModelBaseURL), "/")
	model := strings.TrimSpace(cfg.Agent.Decision.Model)
	if model == "" || base == "" {
		// The stages do not choose the model, so a workflow that needs one and was
		// never given one has nobody to ask.
		log.Printf("workflow[%s]: %d stages to choose between, and no agent.decision.model over docker.modelBaseURL to choose between them: it stays in %s for a person",
			id, len(next), cfg.Mailbox.Blocked)
		return "", false
	}

	ticketShare, resultShare := cfg.Agent.Decision.DecisionBudget()
	ticket, submission := splitTicket(body)
	state := buildDecisionState(ticket, submission, ticketShare, resultShare)
	log.Printf("workflow[%s]: state %d tokens of the %d allowed: ticket %d of %d, submission %d of %d",
		id, state.TicketTok+state.ResultTok, ticketShare+resultShare, state.TicketTok, ticketShare, state.ResultTok, resultShare)
	if state.TicketDropped > 0 || state.ResultDropped > 0 {
		log.Printf("workflow[%s]: %d bytes of the ticket and %d of the submission were dropped to fit it",
			id, state.TicketDropped, state.ResultDropped)
	}

	options := strings.Join(sortedKeys(next), ", ")
	key, keySource, err := cfg.Agent.Decision.DecisionKey()
	if err != nil {
		log.Printf("workflow[%s]: %v: it stays in %s for a person", id, err, cfg.Mailbox.Blocked)
		return "", false
	}
	if keySource != "" {
		log.Printf("workflow[%s]: asking %s with the key from %s", id, model, keySource)
	}
	answer, raw, err := askDecision(ctx, base, model, state.Text, next, key)
	if err != nil {
		log.Printf("workflow[%s]: %s between %s: %v", id, model, options, err)
		if strings.TrimSpace(raw) != "" {
			log.Printf("workflow[%s]: the router answered: %s", id, strings.TrimSpace(raw))
		}
		log.Printf("workflow[%s]: it stays in %s for a person", id, cfg.Mailbox.Blocked)
		return "", false
	}

	// The answer has to come with the weight behind it. A choice made on 0.34 is a
	// different answer from one made on 0.98, and a workflow that guesses is worse
	// than one that asks.
	prob, ok := answer.Probabilities[answer.Choice]
	if !ok {
		log.Printf("workflow[%s]: %s answered %s and gave it no probability (%s): it stays in %s for a person",
			id, model, answer.Choice, formatProbabilities(answer.Probabilities), cfg.Mailbox.Blocked)
		return "", false
	}
	if threshold := cfg.Agent.Decision.ChoiceThreshold(); prob < threshold {
		log.Printf("workflow[%s]: %s answered %s on %.3f, under the %.2f agent.decision.threshold sets; %s. It stays in %s for a person",
			id, model, answer.Choice, prob, threshold, formatProbabilities(answer.Probabilities), cfg.Mailbox.Blocked)
		return "", false
	}

	log.Printf("workflow[%s]: %s chose %s on %.3f (%s) from %s",
		id, model, answer.Choice, prob, formatProbabilities(answer.Probabilities), options)
	return answer.Choice, true
}

// askDecision posts the one request a multi-candidate hand-off is decided by and
// reads the answer back. The second result is the router's body as it came, which
// is what a refusal is reported with; it is empty when nothing was read.
func askDecision(ctx context.Context, base, model, state string, criteria map[string]string, key string) (decisionAnswer, string, error) {
	payload, err := json.Marshal(decisionRequest{
		Model: model,
		State: state,
		Questions: map[string]decisionQuestion{
			decisionQuestionName: {
				Type:         "choice",
				Instructions: decisionInstructions,
				Criteria:     criteria,
			},
		},
	})
	if err != nil {
		return decisionAnswer{}, "", err
	}

	url := base + decisionEndpoint
	callCtx, cancel := context.WithTimeout(ctx, decisionTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return decisionAnswer{}, "", fmt.Errorf("%s: %w", url, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := (&http.Client{Timeout: decisionTimeout}).Do(req)
	if err != nil {
		return decisionAnswer{}, "", fmt.Errorf("%s: %w", url, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return decisionAnswer{}, "", fmt.Errorf("%s: reading the answer: %w", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		return decisionAnswer{}, string(raw), fmt.Errorf("%s: %s", url, resp.Status)
	}

	var out decisionResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return decisionAnswer{}, string(raw), fmt.Errorf("%s: the answer is not the shape it promises: %v", url, err)
	}
	answer, ok := out.Answers[decisionQuestionName]
	if !ok {
		return answer, string(raw), fmt.Errorf("%s: the answer carries no %q question", url, decisionQuestionName)
	}
	if strings.TrimSpace(answer.Choice) == "" {
		return answer, string(raw), fmt.Errorf("%s: the answer chose nothing", url)
	}
	if _, ok := criteria[answer.Choice]; !ok {
		return answer, string(raw), fmt.Errorf("%s: it answered %q, which is none of the stages on offer", url, answer.Choice)
	}
	return answer, string(raw), nil
}

// splitTicket divides a task file's body into the ticket's own prose - the file up
// to the last submission separator - and that last entry, which for a run that has
// just submitted is its own.
//
// Everything before the last separator counts as the ticket's side, earlier
// submissions among it: what a ticket has already been told is part of what the
// ticket is. That is also why a ticket's history grows without limit, and why the
// state has a budget rather than a rule about length.
func splitTicket(body []byte) (ticket, submission string) {
	const sep = "\n---\n"
	data := []byte(strings.TrimRight(string(body), "\n"))
	i := bytes.LastIndex(data, []byte(sep))
	if i < 0 {
		return string(data), ""
	}
	return strings.TrimRight(string(data[:i]), "\n"), strings.TrimSpace(string(data[i+len(sep):]))
}

// decisionState is the state one decision is handed, and an account of what it took
// to make it: the tokens each half measured, and the bytes each lost.
type decisionState struct {
	Text          string
	TicketTok     int
	ResultTok     int
	TicketDropped int
	ResultDropped int
}

// buildDecisionState fits the ticket's prose and the run's submission into the
// budget, which they share as two halves rather than as one pool.
//
// The budget is a floor, not a wall: a half shorter than its share leaves what it
// did not use to the other, so a long submission is not cut off by a ticket of a
// dozen words. Only when both are over their own shares is each cut to its share,
// and then the state is exactly the two shares long.
func buildDecisionState(ticket, submission string, ticketShare, resultShare int) decisionState {
	total := ticketShare + resultShare

	left, right := ticket, ""
	if submission != "" {
		// The blank line between the halves travels with the submission, so the two
		// measurements add up to the state itself.
		right = "\n\n" + submission
	}

	ticketTok, resultTok := stateTokens(left), stateTokens(right)
	state := decisionState{TicketDropped: 0, ResultDropped: 0}
	switch {
	case ticketTok <= ticketShare && resultTok <= resultShare:
		// Both whole, whatever the total says: a short ticket and a short submission
		// do not need the budget spending.
	case resultTok <= resultShare:
		// The submission is whole; the ticket may have everything else.
		left, state.TicketDropped = cutHalf(left, (total-resultTok)*4, "ticket")
	case ticketTok <= ticketShare:
		// And the other way round.
		right, state.ResultDropped = cutHalf(right, (total-ticketTok)*4, "submission")
	default:
		// Both over their own shares: each is cut to its share, and the unused half
		// of one buys nothing the other wanted.
		left, state.TicketDropped = cutHalf(left, ticketShare*4, "ticket")
		right, state.ResultDropped = cutHalf(right, resultShare*4, "submission")
	}

	state.Text = left + right
	state.TicketTok = stateTokens(left)
	state.ResultTok = stateTokens(right)
	return state
}

// stateTokens estimates a piece of the state in tokens: bytes over four, rounded up.
// It is an estimate on purpose - no tokenizer belongs in the image - but it is the
// estimate the budget is spent by, so the same input always measures the same.
func stateTokens(s string) int {
	return (len(s) + 3) / 4
}

// cutHalf keeps the beginning of s, within budget bytes, and drops the rest, ending
// what it kept with a line saying how much is missing. The beginning rather than the
// end: the convention in these tickets is that the verdict opens the entry, so what
// falls off the bottom is the detail behind it rather than the finding.
//
// The marker is part of what the half gets to spend, and its length depends on the
// number it carries, which depends on the length of what was kept: a few passes
// settle the two against each other, so a cut half measures its budget rather than a
// line over it.
func cutHalf(s string, budget int, what string) (string, int) {
	if len(s) <= budget {
		return s, 0
	}
	keep := max(budget-len(droppedMarker(what, len(s))), 0)
	for range 3 {
		next := max(budget-len(droppedMarker(what, len(s)-keep)), 0)
		if next == keep {
			break
		}
		keep = next
	}
	dropped := len(s) - keep
	return s[:keep] + droppedMarker(what, dropped), dropped
}

// droppedMarker is the line a truncated half ends with. It says which half lost what,
// so a reader of the decision's state knows how much of the ticket they are not
// reading before they mistake the fragment for the whole.
func droppedMarker(what string, dropped int) string {
	return fmt.Sprintf("\n\n[... %d bytes of the %s dropped to fit the state budget]\n", dropped, what)
}

// decisionCount is what agent.maxHops is compared against: how many times this
// ticket's judge has been asked and answered about it, which is the count on its
// header rather than the length of its history. The history counts every run the
// ticket has been through - one a person sent, one a person cancelled, one that
// timed out, one that died with an empty log - and none of those is the workflow
// deciding anything, so a ticket that has been interrupted a few times would be
// capped before it ever looped.
//
// The count lives on the ticket, and not in anything this process remembers, for the
// same reason the history did: a decision a restarted server has no memory of is
// still a decision it counts. A ticket with no count written - one typed by hand, or
// one a server left before the field existed - has been decided nothing, which is
// zero; a nonsensical negative count is read as zero rather than as a licence.
func decisionCount(header task.Header) int {
	if header.Decisions < 0 {
		return 0
	}
	return header.Decisions
}

// handTo moves the ticket to another agent. It is what `task send <id> <agent>`
// produces and nothing beyond it: freeze it in active, rewrite the header's agent,
// and publish it under its plain name, which hands it to the mailbox. When it runs
// from there is the mailbox's business: an unmet depends-on holds it in the queue,
// and an agent at its max holds it in the queue, exactly as they hold a ticket a
// person sent.
//
// The one thing a hand-off adds that a person's send does not is the ticket's
// decision count, carried in the same rewrite: `decisions` is how many times a model
// has picked a stage for this ticket, and the next hand-off is capped against it.
//
// Where a move stops decides what the count ends up as, and both ways are intent: a
// move that never reached the rewrite leaves the ticket with the count it had, since
// nothing was acted on, and one whose publish is refused comes back holding the
// rewrite it got, count among it - the way it already comes back naming the stage the
// workflow chose.
func handTo(cfg *OrcAiConfig, id, stage, taskPath string, decisions int) {
	exts := cfg.Mailbox.TaskExt

	frozen, err := freeze(taskPath, cfg.Mailbox.Active, "", exts)
	if err != nil {
		log.Printf("workflow[%s]: handing it on to %s: %v: it stays in %s", id, stage, err, cfg.Mailbox.Blocked)
		return
	}
	if err := setTaskHandoff(frozen, stage, decisions, exts); err != nil {
		log.Printf("workflow[%s]: handing it on to %s: %v", id, stage, err)
		returnToFrozen(cfg, id, frozen)
		return
	}
	to, err := unfreeze(frozen, plainName(frozen, exts))
	if err != nil {
		log.Printf("workflow[%s]: handing it on to %s: %v", id, stage, err)
		returnToFrozen(cfg, id, frozen)
		return
	}
	log.Printf("workflow[%s]: handed on to %s, queued at %s", id, stage, to)
}

// recordDecisions writes the count back onto a ticket that stayed where it was - a
// decided hand-off that answered blocked, or one that answered complete and whose
// completion the ticket itself refused. Nothing is moving, so the count has no move
// to travel on and gets the same three steps a move would have given it: freeze, one
// rewritten header, publish, all of them inside the directory the ticket is already
// in.
//
// A count that cannot be written is said in the log and otherwise left alone: the
// ticket is where it belongs, and a count one short costs one more round of a loop,
// where stranding the ticket under the editing name strands the work.
func recordDecisions(cfg *OrcAiConfig, id, taskPath string, decisions int) {
	exts := cfg.Mailbox.TaskExt

	frozen, err := freeze(taskPath, filepath.Dir(taskPath), "", exts)
	if err != nil {
		log.Printf("workflow[%s]: recording that a model has decided what happens to it %d time(s): %v", id, decisions, err)
		return
	}
	if err := setTaskDecisions(frozen, decisions, exts); err != nil {
		log.Printf("workflow[%s]: recording that a model has decided what happens to it %d time(s): %v", id, decisions, err)
		if _, pubErr := unfreeze(frozen, plainName(frozen, exts)); pubErr != nil {
			log.Printf("workflow[%s]: after the count could not be written, %s could not be published: %v", id, frozen, pubErr)
		}
		return
	}
	if _, err := unfreeze(frozen, plainName(frozen, exts)); err != nil {
		log.Printf("workflow[%s]: after the count was written, %s could not be published: %v", id, frozen, err)
	}
}

// returnToFrozen puts a ticket a hand-off could not finish back where the run left
// it, rather than leaving it frozen mid-move in the active directory, where a name
// with a run in it is what a live run owns.
func returnToFrozen(cfg *OrcAiConfig, id, frozen string) {
	back, err := moveTask(frozen, cfg.Mailbox.Blocked, cfg.Mailbox.TaskExt)
	if err != nil {
		log.Printf("workflow[%s]: after the hand-off stopped, %s would not go back to %s: %v", id, frozen, cfg.Mailbox.Blocked, err)
		return
	}
	// And published under its plain name there, since a name with a run in it is what
	// a live run owns, and this one is over.
	if _, err := unfreeze(back, plainName(back, cfg.Mailbox.TaskExt)); err != nil {
		log.Printf("workflow[%s]: after the hand-off stopped, %s could not be published: %v", id, back, err)
	}
}

// finishTicket is the complete stage: the merge a person runs as `orc.ai complete
// <id>`, done here in process. It is the whole completion, branch checks among it,
// so a workflow that reaches it has reached the end of the pipeline rather than a
// place to park - and every refusal the command reports is reported here too, since
// a ticket the command would not take is one the workflow does not take either.
func finishTicket(cfg *OrcAiConfig, id string) {
	var out bytes.Buffer
	code, err := completeTask(cfg, id, &out)
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if strings.TrimSpace(line) != "" {
			log.Printf("workflow[%s]: complete: %s", id, line)
		}
	}
	if err != nil || code != 0 {
		log.Printf("workflow[%s]: the completion refused it (exit %d): %v: it stays in %s", id, code, err, cfg.Mailbox.Blocked)
		return
	}
	log.Printf("workflow[%s]: complete: the ticket is finished", id)
}

// formatProbabilities writes the weights a decision came back with, the most
// confident first, so a log line reads as the answer did.
func formatProbabilities(probabilities map[string]float64) string {
	if len(probabilities) == 0 {
		return "no probabilities"
	}
	type weighted struct {
		name string
		prob float64
	}
	items := make([]weighted, 0, len(probabilities))
	for name, prob := range probabilities {
		items = append(items, weighted{name, prob})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].prob != items[j].prob {
			return items[i].prob > items[j].prob
		}
		return items[i].name < items[j].name
	})
	parts := make([]string, 0, len(items))
	for _, it := range items {
		parts = append(parts, fmt.Sprintf("%s=%.3f", it.name, it.prob))
	}
	return strings.Join(parts, " ")
}
