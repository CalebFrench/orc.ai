package main

// The counted gate is what agents.<name>.max means, and these are the properties a
// buffered channel could not have: a limit that moves while the runs are up, and a
// gate that outlives the config entry that made it. The mailbox's own use of them -
// a claim that never waits - is in reload_test.go, where the reloads are.

import (
	"context"
	"slices"
	"testing"
	"time"
)

// TestGateHoldsOnlyItsMaxAtATime is the property the channel had and the gate keeps:
// one slot is one run, and giving it back is what lets the next one in.
func TestGateHoldsOnlyItsMaxAtATime(t *testing.T) {
	gate := newAgentGate(1)

	first, ok := gate.tryAcquire()
	if !ok {
		t.Fatal("an agent at max 1 should take its first run")
	}
	if gate.free() {
		t.Error("with its one slot held the agent is not free")
	}
	if _, ok := gate.tryAcquire(); ok {
		t.Error("a second run of the same agent started while the first still holds its slot")
	}

	first()
	if !gate.free() {
		t.Error("the slot should be free again after release")
	}
	second, ok := gate.tryAcquire()
	if !ok {
		t.Fatal("nothing is holding the slot now")
	}

	// Two gives for one take: a run that hands its slot back when it ends and a
	// caller that gives it up on an error path cannot take a second run's slot too.
	second()
	second()
	if got := gate.holders(); got != 0 {
		t.Errorf("holders = %d after two releases of one slot, want 0", got)
	}
}

// TestGateDifferentAgentsOverlap is why the limit is per agent: a coder running does
// not hold a review with its own slot free.
func TestGateDifferentAgentsOverlap(t *testing.T) {
	set := newAgentGateSet(&OrcAiConfig{Agents: map[string]AgentSpec{
		"coder":  {Max: 1},
		"review": {Max: 1},
	}})

	coder, ok := set.claim("coder")
	if !ok {
		t.Fatal("the coder should take its own slot")
	}
	review, ok := set.claim("review")
	if !ok {
		t.Fatal("the review should take its own slot while the coder is running")
	}
	if _, ok := set.claim("coder"); ok {
		t.Error("a second coder started while the first held the agent's only slot")
	}
	coder()
	review()
}

// TestGateRaisingStartsAQueuedClaim is half of what reload needs and the half a
// channel could never do: a claim waiting for a slot of its own wakes the moment the
// limit goes up, without anything else being restarted.
func TestGateRaisingStartsAQueuedClaim(t *testing.T) {
	gate := newAgentGate(1)
	running, ok := gate.acquire(context.Background())
	if !ok {
		t.Fatal("the first run should take the slot")
	}

	// A bound on the waiter's context, so a limit that never wakes it fails this
	// test in five seconds rather than hanging the run.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	waiting := make(chan bool, 1)
	go func() {
		_, ok := gate.acquire(ctx)
		waiting <- ok
	}()

	select {
	case <-waiting:
		t.Fatal("a queued claim started while the agent was still at its max")
	case <-time.After(50 * time.Millisecond):
	}

	gate.setLimit(2)
	select {
	case ok := <-waiting:
		if !ok {
			t.Fatal("the queued claim should take the slot the raised max opens")
		}
	case <-time.After(time.Second):
		t.Fatal("raising the max woke nothing: a queued ticket is still waiting for a free slot")
	}

	// The raised limit is a limit like any other: three runs at max 2 does not
	// mean three runs at once.
	if _, ok := gate.tryAcquire(); ok {
		t.Error("max 2 let a third run in")
	}
	running()
}

// TestGateLoweringHoldsNextClaimNotTheRun is the other half: a max moved down stops
// the next claim and disturbs nothing that is running, and what it waits for is the
// running count coming under the new limit - not one run ending.
func TestGateLoweringHoldsNextClaimNotTheRun(t *testing.T) {
	gate := newAgentGate(2)
	first, ok := gate.tryAcquire()
	if !ok {
		t.Fatal("max 2 should take a first run")
	}
	second, ok := gate.tryAcquire()
	if !ok {
		t.Fatal("max 2 should take a second run")
	}

	gate.setLimit(1)

	// Lowering evicts nobody: both runs hold their slots, and hold them to the end.
	if got := gate.holders(); got != 2 {
		t.Errorf("lowering the max left %d holders, want the two runs it found running", got)
	}
	if _, ok := gate.tryAcquire(); ok {
		t.Fatal("a new claim started with two runs up and a max of 1")
	}

	// One run ending is not enough for the next claim: it is the count that has to
	// come under the limit, and one run still holds the agent's whole allowance.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	waiting := make(chan bool, 1)
	go func() {
		_, ok := gate.acquire(ctx)
		waiting <- ok
	}()
	first()
	select {
	case <-waiting:
		t.Fatal("a new claim started while a run was still up at the lowered max")
	case <-time.After(50 * time.Millisecond):
	}

	// Both gone, the count is under the limit and the claim goes.
	second()
	select {
	case ok := <-waiting:
		if !ok {
			t.Fatal("the waiting claim should take the slot once the runs are over")
		}
	case <-time.After(time.Second):
		t.Fatal("the queued claim never started once the agent came under its max")
	}
}

// TestGateRetirementOutlivesTheRunsItHolds is what removing an agent from the config
// does to work already going: nothing it can claim, and nothing running it stops.
func TestGateRetirementOutlivesTheRunsItHolds(t *testing.T) {
	gate := newAgentGate(1)
	running, ok := gate.tryAcquire()
	if !ok {
		t.Fatal("the run should take its slot before the agent goes")
	}

	gate.retire()
	if _, ok := gate.tryAcquire(); ok {
		t.Error("an agent that left the config took a new claim")
	}
	if gate.free() {
		t.Error("an agent that left the config is not free for anything")
	}

	// A claim already waiting on it is told now rather than left waiting for a slot
	// that will never be opened.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, ok := gate.acquire(ctx); ok {
		t.Error("a waiting claim took a slot from a retired gate")
	}

	// The run that holds the slot is undisturbed, and the gate is still there to
	// give it back through.
	if got := gate.holders(); got != 1 {
		t.Errorf("retiring the agent left %d holders, want the run still running", got)
	}
	running()
	if got := gate.holders(); got != 0 {
		t.Errorf("the retired gate gave back %d slots it held, want 0", got)
	}
}

// TestGateSetFollowsTheConfig is a reload's three cases at once: an agent added gets a
// gate, an agent whose max moved gets the new limit, and an agent that is gone stops
// claims and is dropped from the set only once its run has let its slot go.
func TestGateSetFollowsTheConfig(t *testing.T) {
	cfg := &OrcAiConfig{Agents: map[string]AgentSpec{
		"coder":  {Max: 1},
		"intern": {Max: 1},
	}}
	set := newAgentGateSet(cfg)

	// The agent that is going still has a run up, and takes its slot before the
	// reload that removes it.
	intern, ok := set.claim("intern")
	if !ok {
		t.Fatal("the intern should take its slot while it is still configured")
	}

	set.applyLimits(&OrcAiConfig{Agents: map[string]AgentSpec{
		"coder":   {Max: 2},
		"planner": {Max: 1},
	}})

	// Added: claimable, with its own max.
	if !set.free("planner") {
		t.Error("an agent configured since the last sweep has no slot free")
	}
	// Moved: the coder's second slot is open now.
	coderFirst, ok := set.claim("coder")
	if !ok {
		t.Fatal("the coder should take its first slot")
	}
	if !set.free("coder") {
		t.Error("a coder whose max went from 1 to 2 is still limited to one run")
	}
	coderSecond, ok := set.claim("coder")
	if !ok {
		t.Fatal("the raised max should let a second coder run")
	}
	if _, ok := set.claim("coder"); ok {
		t.Error("max 2 let a third coder in")
	}
	coderFirst()
	coderSecond()

	// Removed: no new claims, and the gate kept while the run holds its slot.
	if _, ok := set.claim("intern"); ok {
		t.Error("an agent that left the config took a new claim")
	}
	if !slices.Contains(set.namesOf(), "intern") {
		t.Error("the retired gate was dropped while its run still holds a slot")
	}
	intern()

	// The sweep after the run is over has nothing left to keep.
	set.applyLimits(&OrcAiConfig{Agents: map[string]AgentSpec{
		"coder": {Max: 2},
	}})
	if slices.Contains(set.namesOf(), "intern") {
		t.Errorf("the retired gate outlived its last run: %v", set.namesOf())
	}

	// An agent the config does not have has no gate, and so nothing to claim.
	if _, ok := set.claim("nobody"); ok {
		t.Error("an agent nothing configures took a claim")
	}
	if set.anyFree(&OrcAiConfig{Agents: map[string]AgentSpec{"nobody": {}}}) {
		t.Error("an unconfigured agent's task found a slot to run in")
	}
}

// TestGateLimitNeverRunsBelowOne is the floor validateAgents already gives the config,
// held at the gate as well: an agent nothing may run would otherwise be a queue
// nothing wakes.
func TestGateLimitNeverRunsBelowOne(t *testing.T) {
	for _, limit := range []int{0, -3} {
		gate := newAgentGate(limit)
		if !gate.free() {
			t.Errorf("max %d: an agent should still run one at a time", limit)
		}
		first, ok := gate.tryAcquire()
		if !ok {
			t.Fatalf("max %d took no first run", limit)
		}
		if _, ok := gate.tryAcquire(); ok {
			t.Errorf("max %d let two runs at once", limit)
		}
		first()
	}
}
