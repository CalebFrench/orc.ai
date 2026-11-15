package main

import (
	"context"
	"sort"
	"sync"
)

// agentGate is one agent's limit on concurrent runs, counted rather than buffered:
// a limit, the number of runs holding a slot, and a channel that is closed and
// replaced whenever a slot may have come free.
//
// It replaces a buffered channel of agents.<name>.max because a channel's capacity
// is fixed when it is made and max reloads. Raising the limit wakes whoever is
// waiting; lowering it evicts nobody - the runs already going hold their slots to
// the end, and what the lower number stops is the next claim.
//
// A gate belongs to an agent, not to the config that named it: when an agent is
// removed, its gate is retired, which stops new claims and keeps the gate alive
// until its last run gives its slot back.
type agentGate struct {
	mu    sync.Mutex
	limit int
	inUse int

	// open is closed, and replaced with a fresh one, every time the answer to "may a
	// run start now" may have changed: a slot freed, a limit raised, a retirement.
	// Waiters take the channel they were holding before they wait, so a wake cannot
	// be missed, and a wake with no waiter costs nothing.
	open chan struct{}

	// retired is the agent having left the config: the gate hands out no new slots,
	// and it is dropped once its last run is over.
	retired bool
}

// newAgentGate is a gate for one agent's max, with the floor validateAgents already
// gives it: a limit below one would be an agent nothing can run.
func newAgentGate(limit int) *agentGate {
	return &agentGate{limit: max(limit, 1), open: make(chan struct{})}
}

// acquire takes a slot, waiting for one while the agent is at its max, and hands back
// the function that gives it back. It reports false, having taken nothing, when ctx
// ends first or when the agent has left the config - a retired gate will never have a
// slot to give, so waiting on one waits for nothing.
//
// The poll does not use it, because the poll must not wait on one agent while others
// have work; it claims instead (see agentGateSet.tryAcquire). It is here because a
// limit nobody may queue behind is not a limit that can be raised over a queue, which
// is the situation a reload of agents.<name>.max creates - and the waiting is what the
// gate's wake exists for. The gate tests wait on it for that reason.
func (g *agentGate) acquire(ctx context.Context) (release func(), ok bool) {
	for {
		g.mu.Lock()
		if g.retired {
			g.mu.Unlock()
			return nil, false
		}
		if g.inUse < g.limit {
			g.inUse++
			g.mu.Unlock()
			return g.once(), true
		}
		// The channel is taken under the lock and waited on outside it: whatever
		// wakes after this point closes this same channel, so the waiter cannot be
		// left asleep on a wake that already happened.
		wait := g.open
		g.mu.Unlock()

		select {
		case <-wait:
		case <-ctx.Done():
			return nil, false
		}
	}
}

// tryAcquire is acquire for a caller that may not wait: the slot, or nothing, in one
// step. The mailbox uses this rather than acquire because it is the one goroutine
// that claims, and a tick that blocked on a full agent would hold every other
// agent's queue with it; a task whose agent is at its max stays a bare file and is
// looked at again on a later tick.
func (g *agentGate) tryAcquire() (release func(), ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.retired || g.inUse >= g.limit {
		return nil, false
	}
	g.inUse++
	return g.once(), true
}

// free reports whether one more run may start right now, which is the one question
// the poll asks before it reads a single task.
func (g *agentGate) free() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.retired && g.inUse < g.limit
}

// setLimit moves the limit to what the live config says. Raising it wakes whoever is
// waiting, since raising it is what lets a queued task start; lowering it wakes them
// too - harmlessly, since they re-check the count and go back to sleep - and stops
// nothing that is already running.
func (g *agentGate) setLimit(limit int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.limit = max(limit, 1)
	g.retired = false
	g.wakeLocked()
}

// retire is what an agent that left the config gets: no new claims, and a gate that
// stays until the runs already going let their slots go.
func (g *agentGate) retire() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.retired {
		return // already said, and no wake to repeat on every tick
	}
	g.retired = true
	g.wakeLocked() // whoever waits on it now waits for nothing
}

// holders is how many runs hold a slot right now.
func (g *agentGate) holders() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.inUse
}

// release gives a slot back and wakes whoever may now take it.
func (g *agentGate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inUse > 0 {
		g.inUse--
	}
	g.wakeLocked()
}

// once makes release safe to defer twice: a run that hands its slot back when it ends
// and a caller that gives it up on an error path cannot take two slots away.
func (g *agentGate) once() func() {
	var done sync.Once
	return func() { done.Do(g.release) }
}

// wakeLocked closes the wait channel and replaces it. Called with the lock held.
func (g *agentGate) wakeLocked() {
	close(g.open)
	g.open = make(chan struct{})
}

// agentGateSet is the per-agent gates the mailbox claims from, and the thing a reload
// tells: one gate per agent the live config has, plus any gate an agent that has gone
// still has a run holding.
//
// The set is made once, when the server starts, and lives as long as the mailbox. A
// reload never replaces it, because a run holds a pointer into it for as long as it
// runs: reloads apply limits to the gates that are there.
type agentGateSet struct {
	mu    sync.Mutex
	gates map[string]*agentGate
}

// newAgentGateSet is the gates of a config, at the limits that config gives.
func newAgentGateSet(cfg *OrcAiConfig) *agentGateSet {
	set := &agentGateSet{gates: map[string]*agentGate{}}
	set.applyLimits(cfg)
	return set
}

// applyLimits makes the gates say what cfg says: an agent configured since the last
// time gets a gate, an agent whose max moved gets the new limit, and an agent that is
// gone is retired - no new claims, with its gate kept until its last run ends.
//
// The mailbox calls it at the top of every tick, which is what makes agents.<name>.max
// live: the limit in force is the one the live config holds, whether it arrived with a
// reload or with the config the server started on.
func (s *agentGateSet) applyLimits(cfg *OrcAiConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for name, spec := range cfg.Agents {
		gate, seen := s.gates[name]
		if !seen {
			gate = newAgentGate(spec.Max)
			s.gates[name] = gate
		}
		gate.setLimit(spec.Max)
	}

	for name, gate := range s.gates {
		if _, kept := cfg.Agents[name]; kept {
			continue
		}
		gate.retire()
		// Nothing of a retired gate is left to keep once its last run is over, and
		// the next sweep finds it gone. Until then it stays, because the run that
		// holds its slot is still giving that slot back through it.
		if gate.holders() == 0 {
			delete(s.gates, name)
		}
	}
}

// claim takes one slot for an agent that has one free, and answers whether it did. An
// agent the live config does not have has no gate, and so no slot: nothing to claim.
func (s *agentGateSet) claim(name string) (release func(), ok bool) {
	gate := s.get(name)
	if gate == nil {
		return nil, false
	}
	return gate.tryAcquire()
}

// free reports whether this agent may take one more run.
func (s *agentGateSet) free(name string) bool {
	gate := s.get(name)
	return gate != nil && gate.free()
}

// anyFree reports whether any agent the config has may take one more run, which is
// all the poll needs to know before it lists the directory at all.
func (s *agentGateSet) anyFree(cfg *OrcAiConfig) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name := range cfg.Agents {
		if gate, ok := s.gates[name]; ok && gate.free() {
			return true
		}
	}
	return false
}

// get is an agent's gate, or nil when nothing runs under that name.
func (s *agentGateSet) get(name string) *agentGate {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gates[name]
}

// holdersOf is how many runs hold a slot for an agent right now: the count a lowered
// max has to come under before the next claim goes, and the count that keeps a retired
// agent's gate around.
func (s *agentGateSet) holdersOf(name string) int {
	s.mu.Lock()
	gate := s.gates[name]
	s.mu.Unlock()
	if gate == nil {
		return 0
	}
	return gate.holders()
}

// namesOf is the agents with a gate, sorted, for the log and for a test that wants to
// know whether a retired gate has been dropped.
func (s *agentGateSet) namesOf() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.gates))
	for name := range s.gates {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
