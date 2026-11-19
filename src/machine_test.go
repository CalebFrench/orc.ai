// The machine agent.max is counted on.
//
// A stand-in for the two answers the capacity gate reads from the docker daemon - how
// many of our containers are up, and a new container when one is asked for - because
// both of those are about what more than one server can see. A test that wants the
// machine full has to be able to put a container on it that this server never made,
// and a test that wants two servers has to be able to point both at one machine.
// Neither is possible against a daemon, and this repository's tests have none.
package main

import (
	"context"
	"fmt"
	"io"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/CalebFrench/docker"
)

type fakeMachine struct {
	mu sync.Mutex

	// live is what the machine holds, container id to the agent it is labelled for.
	// A container is held from the moment it is created, whether or not it was ever
	// started: that is what a reservation is.
	live map[string]string
	// running is the containers a run is in, with the channel that run waits on.
	running map[string]chan struct{}

	// started is the agents whose runs began, in the order they began.
	started []string

	// ignoreWhatItHolds answers every count with an empty machine, however much this
	// machine is holding. It is what emptyMachine installs for a test that is not
	// testing capacity: the fake run makes no container of its own, so a count of
	// what the fake holds would fill the machine up out of nothing.
	ignoreWhatItHolds bool

	// onCount, when set, is told which count this is and may put a container on the
	// machine first, or take the daemon out of reach for it. It is how a test hands the
	// last slot to another server in the gap between the scan's count and the one taken
	// under the lock.
	onCount func(call int)
	// onMake, when set, is told about a container as this server makes it, before the
	// lock is handed back.
	onMake func(spec docker.ContainerSpec, id string)

	// countErr, when set, is the daemon's answer to every count - the machine out of
	// reach. createErr, likewise, is the daemon refusing every container, which makes it
	// the machine's refusal. createRefusedFor is the refusal one container brings on
	// itself - a bind source that exists for no other ticket - and it is the only way a
	// test can say no to the ticket at the head of the queue and yes to the one behind it.
	countErr         error
	createErr        error
	createRefusedFor func(spec docker.ContainerSpec) error

	n       int  // the ids handed out
	made    int  // containers asked for
	gone    int  // containers taken away
	inMake  int  // asks in flight, so an overlap is evidence of no lock
	overlap bool // two containers were being made at once
	peek    int  // the most held at any one moment
	peekBy  map[string]int
	counted int // how many times the gate has asked what is up
}

func newFakeMachine() *fakeMachine {
	return &fakeMachine{
		live:    map[string]string{},
		running: map[string]chan struct{}{},
		peekBy:  map[string]int{},
	}
}

// install puts the fake where the gate looks at the daemon, and puts the real calls
// back when the test ends.
func (m *fakeMachine) install(t *testing.T) {
	t.Helper()
	count, mk, drop := countAgentContainers, createContainer, removeContainer
	countAgentContainers, createContainer, removeContainer = m.count, m.create, m.remove
	t.Cleanup(func() {
		countAgentContainers, createContainer, removeContainer = count, mk, drop
	})
}

// holdRuns stands in for runContainer with a run that goes on until the test ends it,
// which is how a test gets to look at a machine that is full while its poll is
// running: the container is up, its slot is taken, and the ticket beside it is the
// next one waiting. A run whose container was never reserved makes one itself, the
// way RunContainer does when it is asked to make and start in one step.
func (m *fakeMachine) holdRuns(t *testing.T) {
	t.Helper()
	real := runContainer
	runContainer = func(ctx context.Context, spec docker.ContainerSpec, _, _ io.Writer) (int64, error) {
		id := spec.ContainerID
		if id == "" {
			made, err := m.create(ctx, spec)
			if err != nil {
				return -1, err
			}
			id = made
		}
		end := m.begin(id)
		select {
		case <-end:
		case <-ctx.Done():
		}
		// RunContainer takes its container away when the run ends, and so does this.
		return 0, m.remove(context.WithoutCancel(ctx), id)
	}
	t.Cleanup(func() { runContainer = real })
}

// count answers what is up, which is what both caps are measured against.
func (m *fakeMachine) count(context.Context) (*docker.Counts, error) {
	m.mu.Lock()
	m.counted++
	call, hook := m.counted, m.onCount
	m.mu.Unlock()

	if hook != nil {
		hook(call)
	}

	// The error is read after the hook ran, so a hook can put the daemon out of reach
	// for this one count - which is how a test says the daemon went away exactly at the
	// count taken under the lock, and not on the scan before it.
	m.mu.Lock()
	defer m.mu.Unlock()
	err := m.countErr
	if err != nil {
		return nil, err
	}
	counts := &docker.Counts{ByAgent: map[string]int{}}
	if m.ignoreWhatItHolds {
		return counts, nil
	}
	for _, agent := range m.live {
		counts.Total++
		counts.ByAgent[agent]++
	}
	return counts, nil
}

// create answers with a container, after the moment a daemon takes to make one. That
// moment is where two servers with no lock between them would overlap.
func (m *fakeMachine) create(_ context.Context, spec docker.ContainerSpec) (string, error) {
	m.mu.Lock()
	if m.createErr != nil {
		m.mu.Unlock()
		return "", m.createErr
	}
	refuse := m.createRefusedFor
	m.mu.Unlock()

	// The daemon's no lands before it took anything, so a container it would not make is
	// not counted as a make in flight either.
	if refuse != nil {
		if err := refuse(spec); err != nil {
			return "", err
		}
	}

	m.mu.Lock()
	m.inMake++
	if m.inMake > 1 {
		m.overlap = true
	}
	hook := m.onMake
	m.mu.Unlock()

	time.Sleep(2 * time.Millisecond)

	m.mu.Lock()
	m.inMake--
	m.made++
	id := fmt.Sprintf("machine-fake-%d", m.n+1)
	m.n++
	agent := spec.Labels[docker.LabelAgent]
	m.live[id] = agent
	m.notePeek()
	m.mu.Unlock()

	if hook != nil {
		hook(spec, id)
	}
	return id, nil
}

// remove takes a container away, ending the run that was in it.
func (m *fakeMachine) remove(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Counted once, however many times it is asked for: the run whose container was
	// taken away still cleans up after itself, and that is not a second slot freed.
	if _, ok := m.live[id]; ok {
		delete(m.live, id)
		m.gone++
	}
	if end, ok := m.running[id]; ok {
		close(end)
		delete(m.running, id)
	}
	return nil
}

// hold puts a container on the machine the way another server would: made, labelled,
// and never started by this one. It is the leftover the gate has to see, and it is
// what a reservation looks like before anything is running.
func (m *fakeMachine) hold(agent string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.n++
	id := fmt.Sprintf("machine-held-%d", m.n)
	m.live[id] = agent
	m.notePeek()
	return id
}

// takeAway removes a container the test or another server put there.
func (m *fakeMachine) takeAway(id string) { _ = m.remove(context.Background(), id) }

// begin starts the run in id and answers the channel that ends it.
func (m *fakeMachine) begin(id string) chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if end, ok := m.running[id]; ok {
		return end
	}
	end := make(chan struct{})
	m.running[id] = end
	m.started = append(m.started, m.live[id])
	return end
}

// finishAll ends every run in flight, which frees every slot they held.
func (m *fakeMachine) finishAll() {
	m.mu.Lock()
	ids := make([]string, 0, len(m.running))
	for id := range m.running {
		ids = append(ids, id)
	}
	m.mu.Unlock()
	for _, id := range ids {
		_ = m.remove(context.Background(), id)
	}
}

func (m *fakeMachine) notePeek() { // caller holds m.mu
	if len(m.live) > m.peek {
		m.peek = len(m.live)
	}
	by := map[string]int{}
	for _, agent := range m.live {
		by[agent]++
	}
	for agent, n := range by {
		if n > m.peekBy[agent] {
			m.peekBy[agent] = n
		}
	}
}

func (m *fakeMachine) up() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.live)
}

func (m *fakeMachine) upFor(agent string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, a := range m.live {
		if a == agent {
			n++
		}
	}
	return n
}

// peak is the most the machine has held at any one moment, and peakFor the same for
// one agent. These are the numbers a cap is checked against: a machine that was never
// over its cap at any moment is a machine whose cap was kept.
func (m *fakeMachine) peak() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peek
}

func (m *fakeMachine) peakFor(agent string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peekBy[agent]
}

// began answers the agents whose runs started, in order.
func (m *fakeMachine) began() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.started...)
}

// beganFor is how many runs of one agent started.
func (m *fakeMachine) beganFor(agent string) int {
	n := 0
	for _, a := range m.began() {
		if a == agent {
			n++
		}
	}
	return n
}

func (m *fakeMachine) countsMade() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counted
}

func (m *fakeMachine) madeCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.made
}

func (m *fakeMachine) removedCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gone
}

// overlapping says whether the machine was ever asked for two containers at once,
// which is what the lock is there to rule out.
func (m *fakeMachine) overlapping() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.overlap
}

func (m *fakeMachine) setCountErr(err error) {
	m.mu.Lock()
	m.countErr = err
	m.mu.Unlock()
}

func (m *fakeMachine) setCreateErr(err error) {
	m.mu.Lock()
	m.createErr = err
	m.mu.Unlock()
}

// setCreateRefusal makes the daemon refuse one particular container, by what it was
// asked for: the refusal that is the ticket's own rather than the machine's. Nil takes it
// back, and it is read on every call, so a test can turn it off mid-run.
func (m *fakeMachine) setCreateRefusal(fn func(spec docker.ContainerSpec) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createRefusedFor = fn
}

func (m *fakeMachine) setOnCount(hook func(call int)) {
	m.mu.Lock()
	m.onCount = hook
	m.mu.Unlock()
}

func (m *fakeMachine) setOnMake(hook func(spec docker.ContainerSpec, id string)) {
	m.mu.Lock()
	m.onMake = hook
	m.mu.Unlock()
}

// held answers the container ids on the machine, sorted, so a test can name what it
// expected to find.
func (m *fakeMachine) held() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.live))
	for id := range m.live {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}
