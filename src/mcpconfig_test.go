package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteMCPConfig(t *testing.T) {
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}

	if err := writeMCPConfig(cfg); err != nil {
		t.Fatalf("writeMCPConfig: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(cfg.Docker.AgentDir, "mcp.json"))
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	var file mcpConfig
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatalf("parse: %v\n%s", err, data)
	}

	agent, ok := file.MCPServers["orc-ai"]
	if !ok {
		t.Fatalf("pi should see a server named orc-ai:\n%s", data)
	}

	// The URL is fixed for every run: pi does not expand ${VAR} in URLs, so a
	// per-run value has to ride in a header instead.
	if want := fmt.Sprintf("http://host.docker.internal:%d/mcp", cfg.Server.Port); agent.URL != want {
		t.Errorf("url = %q, want %q", agent.URL, want)
	}
	if got := agent.Headers["x-orc-run"]; got != "${ORC_RUN}" {
		t.Errorf("x-orc-run = %q, want the env var for pi to expand", got)
	}
	// Direct, not pi's default of codemode: a tool the model has to search for is a
	// tool it forgets to call, and a run that never calls it delivers nothing.
	if agent.Exposure != "direct" {
		t.Errorf("exposure = %q, want direct so SubmitResults is declared to the model", agent.Exposure)
	}
}

// With no agent directory configured nothing is written and nothing fails: the
// agents simply have no way to submit.
func TestWriteMCPConfigUnset(t *testing.T) {
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	cfg.Docker.AgentDir = ""

	if err := writeMCPConfig(cfg); err != nil {
		t.Fatalf("writeMCPConfig: %v", err)
	}

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("nothing should be written, found %d entries", len(entries))
	}
}
