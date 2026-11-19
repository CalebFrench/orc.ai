package main

// capacity.go is the machine's share of the limits: the count of our containers that
// docker gives back, the reservation that takes a slot in one, and the waits a full
// machine, a create the daemon turned down or an unreachable docker put the scan on.
//
// agent.max and agents.<name>.max are machine-wide, and no server can count what its
// neighbours started. So both are counted from the containers the daemon says are up -
// every one labelled managed-by=orc-ai, created ones included - and a slot is taken by
// creating a container under the machine's lock before the ticket that needs it is
// claimed. What a server keeps in memory stays what it was: its own runs, with the
// deadline and nudge bookkeeping that goes with them.
//
// The shape of a start is therefore count, lock, count, create, unlock, start. The
// create is inside the lock because it is the instant the slot stops being free, and
// the start is outside it because starting is slow and nothing else should wait on it.
// A created container is one of the slots whether or not it ever started, which is what
// makes the reservation visible to every other server and survives a server that dies
// holding it.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/CalebFrench/docker"
)

// capacityPoll is how long the mailbox waits before looking again while the machine is
// at agent.max. Longer than mailbox.poll on purpose: that interval is tuned for
// noticing a ticket somebody just dropped in, and there is nothing to notice while every
// slot is taken - the wait is for a container somewhere to go away, which is not a
// half-second kind of thing. The scan that finds room ends it.
//
// A create the daemon turned down rides the same wait for the same reason: see
// createRefusal.
//
// A var rather than a const so a test can watch a whole wait pass instead of spending
// five seconds on one.
var capacityPoll = 5 * time.Second

// The daemon calls the capacity gate makes, behind package variables the way
// runContainer and stopRun are, so a test can stand a whole machine here: containers
// that come and go, a daemon that will not answer, and no docker installed at all.
//
// A capacity takes the three once, when it is made, and keeps them: the poll that swaps
// them out belongs to one test, and a scan reading them later would be reading a machine
// that has already been taken away.
var (
	countAgentContainers = docker.CountAgentContainers
	createContainer      = docker.CreateContainer
	removeContainer      = docker.RemoveContainer
)

// daemonCallTimeout is how long one docker call is given before the gate gives up on
// it.
//
// Both calls are small - a list, and a create that does not pull an image - and neither
// is the kind of thing a healthy daemon sits on. What matters is that they end. The
// count is what a scan is decided on, so a daemon that accepts the connection and then
// answers nothing would park the polling goroutine with no error to log, no backoff to
// start and no line for a person to read; the create is made with the machine lock
// held, so the same daemon would park every other server on this machine behind it, for
// as long as that server is willing to wait for the lock.
//
// Given a deadline, a wedged daemon arrives as a failed count - which is the answer this
// gate already knows how to log, and how to back off from - and the lock comes back in
// bounded time whatever the daemon is doing.
//
// A var for the same reason capacityPoll is: a test wants to watch a whole deadline
// pass, not ten seconds of one.
var daemonCallTimeout = 10 * time.Second

// The backoff a docker that will not answer puts the scans on: 1s, then 2s, 4s, 8s and
// so on up to 60s. A failed count skips the scan, so this is a wait the loop's own timer
// keeps rather than a timer of its own.
//
// daemonRetryStart is a var for the same reason capacityPoll is: a test wants to see a
// few of the doublings, not one.
var (
	daemonRetryStart = 1 * time.Second
	daemonRetryCap   = 60 * time.Second
)

// The limits the gate remembers having spoken about. The per-agent one is the prefix,
// so each agent gets its own line rather than one line shared out in turn.
const (
	machineLimit = "machine"
	agentLimit   = "agent/"
)

// capacity is one mailbox's side of the machine's limits: the count it read this scan,
// the limits that count hit, and the waits those answers put the scan on.
//
// Nothing in it is shared with another server but the lock file and the daemon, and that
// is the whole arrangement: a machine with three servers watching three mailboxes has
// one docker daemon, and the daemon is what says what is up.
type capacity struct {
	// counts is this scan's answer, asked once. A scan that looks at ten candidates
	// asks the daemon once; the containers it reserves for them all see the same
	// numbers. beginScan clears it, so no scan ever runs on the last scan's count.
	counts *docker.Counts

	// full is agent.max having been reached on this scan, which is what makes the next
	// one wait the longer interval. beginScan clears it, so the scan that finds room is
	// not still waiting for room.
	full bool

	// said is the line last logged about each limit, so that the line naming a count
	// appears when the answer is news rather than once per scan, and is forgotten when
	// that limit has room again - which makes being full a second time news again.
	said map[string]string

	// failed, since and capped are the docker that will not answer: how many counts
	// have failed in a row, when the streak started, and whether the wait has been said
	// at the size it is now. failed is the attempt count the recovery line reports.
	failed int
	since  time.Time
	capped bool

	// createRefused is a create the daemon turned down during the scan in flight, which
	// lengthens the next wait the way a full machine does, and createSaid is the reason
	// the log has already been told for each ticket. The two are separate because they end
	// at different times: the wait is this scan's and clears as it does, while the reason
	// has to out live the scans for the tenth telling of one "no" to stay out of the log.
	// See createRefusal.
	createRefused bool
	createSaid    map[string]string // task id -> the reason the log was last told for it

	// refusedHere is the reasons this scan has heard from the daemon, which is what
	// makes a second refusal of the same reason the walk's last one: see createRefusal.
	// It is the scan's, so it is emptied with the rest of what the scan knew.
	refusedHere map[string]bool

	// count, create and remove are the daemon this gate asks, taken at the moment the gate is
	// made rather than looked up on every call: see the package variables above.
	count  func(context.Context) (*docker.Counts, error)
	create func(context.Context, docker.ContainerSpec) (string, error)
	remove func(context.Context, string) error
}

func newCapacity() *capacity {
	return &capacity{
		said:        map[string]string{},
		createSaid:  map[string]string{},
		refusedHere: map[string]bool{},
		count:       countAgentContainers,
		create:      createContainer,
		remove:      removeContainer,
	}
}

// beginScan starts one scan: it forgets what the last one knew and asks the daemon what
// is up. Forgetting takes in the streaks a scan can be inside as well as the count: the
// count failing, and the create having been refused, whose lines therefore start again
// here. An error is not a count of nothing and it is not shrugged at - the caller skips
// the scan with it, and nextWait lengthens the wait by it - because a machine whose
// containers cannot be counted is a machine on which nothing is known to have room.
func (c *capacity) beginScan(ctx context.Context) (*docker.Counts, error) {
	c.counts = nil
	c.full = false
	c.createRefused = false
	c.refusedHere = map[string]bool{}

	counts, err := c.countBounded(ctx)
	if err != nil {
		c.countFailed(err, "skipping this scan")
		return nil, err
	}
	c.counted()
	c.counts = counts
	return counts, nil
}

// countBounded and createBounded are the gate's two daemon calls, each with a deadline
// of its own. The one thing a wedged daemon must never be allowed to be is indefinite:
// see daemonCallTimeout.
func (c *capacity) countBounded(ctx context.Context) (*docker.Counts, error) {
	ctx, cancel := context.WithTimeout(ctx, daemonCallTimeout)
	defer cancel()
	return c.count(ctx)
}

func (c *capacity) createBounded(ctx context.Context, spec docker.ContainerSpec) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, daemonCallTimeout)
	defer cancel()
	return c.create(ctx, spec)
}

// reserve takes one machine slot for one run.
//
// The cheap count came with the scan, which is why a machine already at its limit never
// reaches the lock at all. The count taken here is the one that decides, and it is taken
// again because a count from before the lock is stale in the direction that matters: two
// servers, each told there was one slot left, and a daemon that is only asked once.
//
// taskID is the ticket the slot is for, so every line about a slot names what is waiting
// on it. A slot that cannot be taken is a run that does not start, and its ticket is
// left exactly where it was; the reason is logged here, since nowhere else knows it.
//
// The answer is a room rather than a yes or no because the walk that asked has to know
// how far to go on the strength of it: see the four values over there.
func (c *capacity) reserve(ctx context.Context, cfg *OrcAiConfig, agent AgentSpec, taskID string, spec docker.ContainerSpec) (string, room) {
	waiting := fmt.Sprintf("one %s container for task %s", agent.Name, taskID)

	release, ok := lockAgents(ctx, agent.RunTimeout(), waiting, c.slotLine(cfg, agent.Name))
	if !ok {
		// lockAgents has already said who held the lock and how long it waited. Another
		// ticket would wait behind the same holder for the same timeout, so the answer is
		// the machine's and not this ticket's.
		return "", roomMachineFull
	}
	defer release()

	counts, err := c.countBounded(ctx)
	if err != nil {
		// The lock was taken and the machine cannot be counted, which is the one answer
		// a reservation cannot go ahead on. It is the daemon being out of reach and
		// nothing else, so it is said as part of that streak - with the reason this
		// count was asked for, since a count taken under the lock is not a scan being
		// skipped, and the line has to say which of the two it is.
		c.countFailed(err, "and no slot can be taken for "+waiting)
		return "", roomMachineFull
	}
	c.counted()
	c.counts = counts

	// This is the count that decides. The machine's own cap first, since a machine that
	// is full is full whatever the agent's cap says.
	if c.machineFullAt(cfg, counts) {
		log.Printf("capacity: no slot for %s: %s", waiting, c.slotLine(cfg, agent.Name))
		return "", roomMachineFull
	}
	if c.agentFullAt(cfg, counts, agent.Name) {
		log.Printf("capacity: no slot for %s: %s", waiting, c.slotLine(cfg, agent.Name))
		return "", roomAgentFull
	}

	id, err := c.createBounded(ctx, spec)
	if err != nil {
		// The slot was there and the daemon would not take the create. Nothing was
		// started and no ticket was touched; an id we were never handed is not ours to
		// take away. A create that ran out rather than answered may have made one of
		// them anyway, which is what createRefusal says.
		if c.createRefusal(err, taskID, waiting) {
			// These are the daemon's answer to us rather than to this ticket: a second
			// container in the same walk heard the same words, so the walk ends here
			// instead of asking once per queued task.
			return "", roomMachineFull
		}
		// The first refusal of this reason in this walk, and the reason may well be this
		// ticket's own. The next one gets asked.
		return "", roomLookOn
	}
	// A create that was taken ends the streak: the wait the refusals put the loop on is no
	// longer earned, and this ticket has its slot, so a "no" it is given later is news the
	// log has not already had. What it does not do is speak for the tickets still waiting:
	// a slot taken for one of them says nothing about the refusal another one is getting
	// every walk, which is why this clears one entry rather than the lot.
	c.createRefused = false
	delete(c.createSaid, taskID)
	c.refusedHere = map[string]bool{}
	return id, roomTaken
}

// room is what the machine answered to one server asking for a slot. It is answered in
// four ways rather than yes or no because the walk over in nextTick has to know how far
// to go on the strength of it: a ticket that failed for reasons of its own must not stop
// the tickets behind it, and a machine that said no to everything must not be asked again
// per ticket.
type room int

const (
	// roomTaken is the container that holds the slot: made, labelled, not started.
	roomTaken room = iota

	// roomLookOn is this ticket having no slot for an answer that says nothing about the
	// ones behind it. A create the daemon turned down for the first time in this scan is
	// the case: the reason may well be this ticket's own - the bind source that exists
	// only for it - and the ticket behind it is exactly what the daemon would take.
	roomLookOn

	// roomAgentFull is this agent being out of room on the count that decides. Another
	// agent's ticket may still find room; this agent's next ticket would be told the
	// same thing by the same count, so the walk stops asking on its behalf.
	roomAgentFull

	// roomMachineFull is the machine having said no to anything this walk could ask it
	// for: agent.max reached, the lock held by a server that would not give it up, the
	// containers not countable at all, or one create refusal of the same reason having
	// already been heard this scan from a different ticket.
	roomMachineFull
)

// String is the answer in the words a test failure and a log line want, rather than the
// number it is underneath.
func (r room) String() string {
	switch r {
	case roomTaken:
		return "the slot taken"
	case roomLookOn:
		return "no slot, ask the next ticket"
	case roomAgentFull:
		return "this agent has no room"
	case roomMachineFull:
		return "the machine has no room"
	}
	return fmt.Sprintf("room(%d)", int(r))
}

// createRefusal is a create the daemon turned down: the wait that follows, and what the
// daemon said about it.
//
// A count that fails has a streak, a backoff and one line rather than one per attempt.
// A create that fails needs the same treatment for the same reason, because the
// conditions that produce it - an image nobody built, which is what a machine that never
// ran docker build has - a disk that is full, a bind source that has gone walkabout - do
// not change between one tick and the next. Left unsaid it is a machine that quietly
// stops starting runs; said every time, it is a line every tick at the mailbox's own
// poll rate, forever, which buries the one fact in it: nothing is running and here is why.
//
// So the line is keyed on the daemon's reason, not on the ticket. The first "no" is said
// with the ticket it cost, a repeat of the same reason says nothing - the ticket is
// unchanged, still bare, and that is the fact a repeat would only be repeating - and a
// daemon that gives a different reason has something new in it. The reason, not the task
// id, is the thing that can change and be worth reading.
//
// The wait is the one a full machine is put on rather than the daemon-retry ladder: like
// room, this is not something to look for twice a second, and the daemon is not out of
// reach - it answered the count and then said no, which is a decision, not silence. The
// flag is the scan's, so the wait lasts while the refusals do and ends with them, and
// there is no second timer to keep.
//
// It also answers whether this scan has heard this reason before, which is how far the
// walk goes on: the first "no" may be this ticket's own and the next ticket deserves to
// be asked, while the second "no" of the same words came from a different container and
// so is the daemon's answer to us rather than to that ticket. Asking a third time per
// scan is a daemon refusing our image with a mailbox of fifty tickets behind it, each
// refusal taking the machine lock that another project is waiting on.
//
// A reason that varies per ticket costs one attempt each, which is the price of not being
// able to tell a per-task "no" from a machine-wide one; a reason that stays the same costs
// two per scan, and the wait between them is the capacity one.
//
// It answers whether the walk had already heard this reason, which is the difference
// between asking the next ticket and calling it a full machine.
//
// What goes in the log is keyed per ticket as well as per reason, for both halves of the
// reason to it: a refusal that is the machine's names the tickets it got the answer for
// instead of only the first, and a refusal that belongs to one ticket stays one line even
// while the creates beside it keep going through - which, on a machine that is busy, is
// what keeps a poison ticket from being re-announced at every start.
func (c *capacity) createRefusal(err error, taskID, waiting string) (heardBefore bool) {
	c.createRefused = true
	if c.refusedHere == nil {
		c.refusedHere = map[string]bool{}
	}
	heard := c.refusedHere[err.Error()]
	c.refusedHere[err.Error()] = true
	if c.createSaid[taskID] == err.Error() {
		return heard
	}
	c.createSaid[taskID] = err.Error()
	log.Printf("capacity: cannot reserve a slot for %s: %v", waiting, err)
	if errors.Is(err, context.DeadlineExceeded) {
		// Giving up on the call is not the same as the daemon never having been
		// asked, and a container that got made anyway holds a slot with none of our
		// bookkeeping on it. Say so, and say where to look, rather than leave a
		// person counting containers they cannot find. Once with each reason, since
		// what to look at is one command however many attempts ran out.
		log.Printf("capacity: the container for %s may exist all the same: `docker ps -a --filter label=%s=%s` is what to look at, and what to take away",
			waiting, docker.LabelManagedBy, docker.ManagedBy)
	}
	return heard
}

// releaseReservation hands back a machine slot whose run is not going to start, by
// taking away the container that was holding it. Either the ticket is going back where
// it came from or its run gave up before the container was started, and either way a
// created container left behind is capacity held by nothing - which is why the line
// names the container for whoever has to clear it.
//
// It wants no context of its own: docker.RemoveContainer outlives the caller's
// cancellation by itself, and a hand-back a stopping server is not allowed to finish is
// a slot nobody will ever free.
func (c *capacity) releaseReservation(id string) {
	if err := c.remove(context.Background(), id); err != nil {
		log.Printf("capacity: the slot %s was handed to nothing and could not be handed back: the container is still there: %v", id, err)
		return
	}
	log.Printf("capacity: container %s is handed back: its run never started to need it", id)
}

// nextWait is how long the loop waits before the scan after this one: the configured
// poll, stretched to capacityPoll while the machine is full or the daemon is turning the
// creates down, and to the backoff while the docker will not answer. Each stretch ends
// with the scan that found room, took the create, or got an answer, so a machine that is
// merely busy keeps its old polling rate and a daemon that comes back is noticed on the
// next ordinary tick.
func (c *capacity) nextWait(poll time.Duration) time.Duration {
	wait := poll
	if c.noRoom() && wait < capacityPoll {
		wait = capacityPoll
	}
	if c.failed > 0 {
		if d := c.retry(); wait < d {
			wait = d
		}
	}
	return wait
}

// noRoom is the scan having an answer it already knows, which is what the longer wait is
// for: every slot taken, or the daemon having turned this scan's create down. Either way
// the next tick looks for something that is not there yet, and what it is waiting for - a
// container going away, a daemon changing its mind - is not a half-second kind of thing.
func (c *capacity) noRoom() bool { return c.full || c.createRefused }

// retry is how long the wait for the daemon has grown to: doubled per failed count from
// daemonRetryStart, capped at daemonRetryCap, and doubling by comparison rather than by
// shift so that a long streak cannot run off the end of an int.
func (c *capacity) retry() time.Duration {
	d := daemonRetryStart
	for i := 1; i < c.failed && d < daemonRetryCap; i++ {
		d *= 2
	}
	if d > daemonRetryCap {
		return daemonRetryCap
	}
	return d
}

// countFailed records a count that did not answer, along with what the caller had gone to
// the daemon for: the streak is one thing - the daemon is out of reach - but the line that
// opens it says what this failure cost, and a scan skipped is not the same thing as a slot
// that could not be taken. The rest of the streak is a line each time the wait grows,
// which stops at the cap rather than repeating it, and the line a person wants most - the
// one saying it is over - is in counted.
func (c *capacity) countFailed(err error, doing string) {
	before := c.retry() // the wait the attempt before this one settled on
	c.failed++
	after := c.retry()

	switch {
	case c.failed == 1:
		c.since = time.Now()
		c.capped = false
		log.Printf("capacity: docker is out of reach, %s: %v", doing, err)
	case after > before:
		log.Printf("capacity: still out of reach after %d attempts, next scan in %s: %v", c.failed, after, err)
	case !c.capped:
		// The wait has stopped growing, which is worth one line; the hundredth attempt on
		// the same sixty seconds is not.
		c.capped = true
		log.Printf("capacity: still out of reach after %d attempts, with the wait at its %s cap: %v",
			c.failed, daemonRetryCap, err)
	}
}

// counted records a count that answered, which ends the streak. The recovery is worth a
// line because a machine that stopped starting runs for a while should say why it
// started again, and how long it was out: the attempts it took and the time they cost.
func (c *capacity) counted() {
	if c.failed == 0 {
		return
	}
	log.Printf("capacity: docker answers again after %d attempts, %s of retries",
		c.failed, time.Since(c.since).Round(time.Millisecond))
	c.failed, c.capped = 0, false
}

// machineFull is agent.max reached on this scan's count. A machine with no room at all
// has nothing a scan could start, whatever the tickets say, so the scan is skipped and
// the wait lengthened.
func (c *capacity) machineFull(cfg *OrcAiConfig) bool {
	if c.counts == nil {
		return false
	}
	return c.machineFullAt(cfg, c.counts)
}

// agentFull is agents.<name>.max reached, counted from the labels the containers carry
// rather than from this server's slots: a second server running the same agent holds
// capacity this process cannot see, which is what made the per-agent limit a per-server
// one until now.
func (c *capacity) agentFull(cfg *OrcAiConfig, name string) bool {
	if c.counts == nil {
		return false
	}
	return c.agentFullAt(cfg, c.counts, name)
}

// machineFullAt and agentFullAt are the two checks against a count the caller holds,
// which is the difference between the look a scan takes and the deciding look the lock
// takes: same numbers, same lines, one asked before the lock and once inside it.
//
// Reaching a cap says so once, with the counts on both sides of it, and says it again if
// the numbers move or after a scan that found room.
func (c *capacity) machineFullAt(cfg *OrcAiConfig, counts *docker.Counts) bool {
	max := machineMax(cfg)
	if max == 0 {
		return false
	}
	if counts.Total < max {
		delete(c.said, machineLimit)
		return false
	}
	c.full = true
	c.say(machineLimit, fmt.Sprintf("the machine is at agent.max %d with %d of ours up; next scan in %s",
		max, counts.Total, capacityPoll))
	return true
}

func (c *capacity) agentFullAt(cfg *OrcAiConfig, counts *docker.Counts, name string) bool {
	max := agentMax(cfg, name)
	if max == 0 {
		return false
	}
	key := agentLimit + name
	if counts.ByAgent[name] < max {
		delete(c.said, key)
		return false
	}
	c.say(key, fmt.Sprintf("%s is at its machine cap, %d of its %d up; it waits for one of them to go",
		name, counts.ByAgent[name], max))
	return true
}

// say logs the line about a limit when it is not the line already out there for that
// limit. The counts are in it, so a person reading it knows what to go and free; a
// backlog that sits at the cap repeats nothing, and one whose counts move says the new
// numbers.
func (c *capacity) say(key, line string) {
	if c.said[key] == line {
		return
	}
	log.Printf("capacity: %s", line)
	c.said[key] = line
}

// slotLine is both counts as this scan has them, in the order a person reads them: what
// this agent has of its own cap, and what the machine has of agent.max. It goes into the
// refusal a reservation gives back and into the two lines about a lock somebody else is
// holding, so that the answer to "why is nothing running" is one line with the numbers in
// it. The numbers are this scan's: a server waiting on the lock cannot take the count
// that decides, and the newest answer it holds is the one it scanned with.
//
// A cap that is not set is said as not being set, in both halves. "coder has 2 up of its
// 0 and the machine has 4 up of agent.max 0" is a line about a config that named neither
// number, and a bare 0 there reads as nothing being allowed to run, which is the opposite
// of what no cap means. The machine's half takes its words from machineCapWord, the
// startup line's own, so the two cannot drift into describing the cap two ways.
func (c *capacity) slotLine(cfg *OrcAiConfig, agent string) string {
	if c.counts == nil {
		return "nothing counted yet"
	}
	// agents.<name>.max is floored at 1 when the config loads, so a 0 here is a cap this
	// server was never given rather than an agent allowed nothing.
	mine := "no cap of its own"
	if max := agentMax(cfg, agent); max > 0 {
		mine = fmt.Sprintf("%d up of its %d", c.counts.ByAgent[agent], max)
	}
	machine := machineCapWord(cfg) // the words for a machine with no agent.max
	if max := machineMax(cfg); max > 0 {
		machine = fmt.Sprintf("%d up of agent.max %d", c.counts.Total, max)
	}
	return fmt.Sprintf("%s has %s and the machine has %s", agent, mine, machine)
}

// machineMax is agent.max, the cap on our containers however many servers are counting
// them. Zero means no cap, which is what a config that never went through loadConfig
// says: it defaulted nothing, and reading that as "run nothing" would be a limit nobody
// configured.
func machineMax(cfg *OrcAiConfig) int {
	if cfg.Agent.Max < 1 {
		return 0
	}
	return cfg.Agent.Max
}

// agentMax is agents.<name>.max, and no cap for an agent that is not configured at all -
// which the mailbox never reaches, having already refused to run an agent it cannot name.
func agentMax(cfg *OrcAiConfig, name string) int {
	spec, ok := cfg.Agents[name]
	if !ok || spec.Max < 1 {
		return 0
	}
	return spec.Max
}
