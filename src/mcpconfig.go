package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// runHeader is the request header carrying the run id. pi fills it from the
// ORC_RUN environment variable given to each container, so every call arrives
// already tagged with the task it belongs to and the model never has to identify
// itself.
const runHeader = "X-Orc-Run"

// mcpServerConfig and mcpConfig mirror pi's mcp.json: a map of server names to a
// stdio command or a streamable HTTP URL, with headers whose values pi expands
// from the environment. Exposure says how the tools reach the model: pi's default
// is "codemode", which declares nothing and leaves the model to find the tool with
// searchTools() inside a script - that is how runs came to end with a review
// written in prose and no submission. "direct" declares them like built-in tools.
type mcpServerConfig struct {
	URL      string            `json:"url"`
	Headers  map[string]string `json:"headers,omitempty"`
	Exposure string            `json:"exposure,omitempty"`
}

type mcpConfig struct {
	MCPServers map[string]mcpServerConfig `json:"mcpServers"`
}

// mcpConfigPath is where a config's mcp.json goes: the agent directory that config names. It is
// the one answer to the question - writeMCPConfig writes there, and a caller that has to say
// where the file landed says this. Two projects on one server get two files because each
// measures the path from its own agent directory.
//
// "" is the answer for a config with no agent directory mounted, which is writeMCPConfig's no-op
// as well: the file has nowhere to go, so agents have no way to submit.
func mcpConfigPath(cfg *OrcAiConfig) string {
	if strings.TrimSpace(cfg.Docker.AgentDir) == "" {
		return ""
	}
	return filepath.Join(cfg.Docker.AgentDir, "mcp.json")
}

// writeMCPConfig writes the file that points pi back at this server, into
// docker.agentDir, where the configured mount puts it in every container's pi agent
// directory.
//
// It is written once at startup rather than per run because pi expands ${VAR} only
// in env and header values, never in a URL: the URL is fixed, and the per-run id
// rides in the header. Tested against pi: the query string and extra path segments
// pass through untouched, but a ${...} in a URL goes out literally.
func writeMCPConfig(cfg *OrcAiConfig) error {
	path := mcpConfigPath(cfg)
	if path == "" {
		return nil // nothing mounted: agents have no way to submit
	}

	file := mcpConfig{MCPServers: map[string]mcpServerConfig{
		"orc-ai": {
			URL:      fmt.Sprintf("http://host.docker.internal:%d/mcp", cfg.Server.Port),
			Headers:  map[string]string{"x-orc-run": "${ORC_RUN}"},
			Exposure: "direct",
		},
	}}

	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	return os.WriteFile(path, data, 0o644)
}
