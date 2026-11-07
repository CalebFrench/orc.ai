package main

import (
	"testing"
)

// TestWorkModeMount checks the one thing workMode is for: whether /work comes out of
// the spec read-only. The mount is the guard, so this is the difference between an
// agent that can change the project and one that cannot.
func TestWorkModeMount(t *testing.T) {
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.Docker.WorkDir = t.TempDir()

	for _, tc := range []struct {
		mode         string
		wantMode     string // what validateAgents settles it to
		wantReadOnly bool
	}{
		{"", WorkModeReadOnly, true},
		{WorkModeReadOnly, WorkModeReadOnly, true},
		{WorkModeReadWrite, WorkModeReadWrite, false},
	} {
		cfg.Agents = map[string]AgentSpec{
			"coder": {Provider: "p", Model: "m", WorkMode: tc.mode},
		}
		if err := cfg.validateAgents(); err != nil {
			t.Fatalf("workMode %q: %v", tc.mode, err)
		}

		agent := cfg.Agents["coder"]
		if agent.WorkMode != tc.wantMode {
			t.Errorf("workMode %q settled to %q, want %q", tc.mode, agent.WorkMode, tc.wantMode)
		}

		spec, err := containerSpec(cfg, agent, "a1b2c3d4e5f6", "fix-thing-1a4b3c4d", "prompt")
		if err != nil {
			t.Fatalf("containerSpec: %v", err)
		}

		var found bool
		for _, m := range spec.Mounts {
			if m.Target != "/work" {
				continue
			}
			found = true
			if m.ReadOnly != tc.wantReadOnly {
				t.Errorf("workMode %q: /work ReadOnly = %v, want %v", tc.mode, m.ReadOnly, tc.wantReadOnly)
			}
			if m.Source != cfg.Docker.WorkDir {
				t.Errorf("workMode %q: /work comes from %q, want %q", tc.mode, m.Source, cfg.Docker.WorkDir)
			}
		}
		if !found {
			t.Errorf("workMode %q: no /work in the mounts", tc.mode)
		}
	}
}
