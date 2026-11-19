package docker

import (
	"testing"

	"github.com/moby/moby/api/types/container"
)

// summary is a container as `container list` reports it: an id, a state, and the labels
// the capacity gate counts by.
func summary(id string, state container.ContainerState, agent string) container.Summary {
	labels := map[string]string{LabelManagedBy: ManagedBy}
	if agent != "" {
		labels[LabelAgent] = agent
	}
	return container.Summary{ID: id, State: state, Labels: labels}
}

// TestCountCountsCreatedAndRunning: the count agent.max is measured against is every
// container of ours that exists, because a container that has been created and not yet
// started is a slot somebody has taken - it is what a reservation is - and a container
// that has exited is one that has been given back.
func TestCountCountsCreatedAndRunning(t *testing.T) {
	items := []container.Summary{
		summary("one", container.StateCreated, "coder"),
		summary("two", container.StateRunning, "coder"),
		summary("three", container.StateRunning, "review"),
		summary("four", container.StateExited, "coder"),
		summary("five", container.StateRestarting, "review"),
		summary("six", container.StatePaused, "review"),
		summary("seven", container.StateRemoving, "coder"),
	}

	got := countUp(items)
	if got.Total != 3 {
		t.Errorf("total = %d, want the 3 created or running ones: %+v", got.Total, got)
	}
	if got.ByAgent["coder"] != 2 {
		t.Errorf("coder = %d, want 2: %+v", got.ByAgent["coder"], got)
	}
	if got.ByAgent["review"] != 1 {
		t.Errorf("review = %d, want 1: %+v", got.ByAgent["review"], got)
	}
}

// TestCountGroupsByTheAgentLabel: the label is the whole identity of the agent a
// container belongs to. One of ours carrying no such label is still a container on this
// machine, so it counts toward agent.max; it is credited to no agent's own cap, because
// nothing says whose it is - and inventing an agent for it would be a guess that stops
// the wrong one from running.
func TestCountGroupsByTheAgentLabel(t *testing.T) {
	got := countUp([]container.Summary{
		summary("one", container.StateRunning, "coder"),
		summary("two", container.StateRunning, ""),
		summary("three", container.StateCreated, "coder"),
	})
	if got.Total != 3 {
		t.Errorf("total = %d, want 3, the unlabelled one included", got.Total)
	}
	if got.ByAgent["coder"] != 2 {
		t.Errorf("coder = %d, want 2: %+v", got.ByAgent["coder"], got)
	}
	if len(got.ByAgent) != 1 {
		t.Errorf("by agent = %v, want only coder: an unlabelled container belongs to no agent", got.ByAgent)
	}
}

// TestCountOfNothingIsNotANilCount: an empty machine answers zero of every agent rather
// than nothing at all, because the gate reads the answer twice and a nil map would make
// a reservation decide on a count it cannot ask.
func TestCountOfNothingIsNotANilCount(t *testing.T) {
	got := countUp(nil)
	if got == nil {
		t.Fatal("countUp(nil) = nil, want a count of nothing")
	}
	if got.Total != 0 || len(got.ByAgent) != 0 {
		t.Errorf("count = %+v, want none of anything", got)
	}
	if got.ByAgent["coder"] != 0 {
		t.Errorf("an unlisted agent read as %d, want 0", got.ByAgent["coder"])
	}
}
