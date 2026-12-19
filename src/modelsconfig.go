package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// providerModels and modelsFile mirror pi's models.json, the catalog pi reads for
// providers it does not have built in. The shape is what preflight's container
// scripts write and what a container's pi accepts; models-store.json, the file the
// host's pi keeps, is a different thing and mounting it gets "No models available".
type providerModels struct {
	BaseURL string           `json:"baseUrl"`
	API     string           `json:"api"`
	APIKey  string           `json:"apiKey"`
	Models  []map[string]any `json:"models"`
}

type modelsFile struct {
	Providers map[string]providerModels `json:"providers"`
}

// servedModels is the part of an OpenAI /v1/models reply anyone cares about.
type servedModels struct {
	Data []struct {
		ID string `json:"id"`
	} `json:"data"`
}

// modelsConfigPath is where a config's models.json goes, or "" when there is no router to ask or
// no agent directory to write the answer in - the same two no-ops writeModelsConfig has, and for
// the same reason: no path, no file, and no line spoken about a file that was never written.
//
// Having no router is read off the base with its trailing slash off, because that is the form
// writeModelsConfig asks the router in: a config that says `modelBaseURL: /` names no router, and
// the two must not disagree about whether there is one.
func modelsConfigPath(cfg *OrcAiConfig) string {
	if strings.TrimSuffix(strings.TrimSpace(cfg.Docker.ModelBaseURL), "/") == "" ||
		strings.TrimSpace(cfg.Docker.AgentDir) == "" {
		return ""
	}
	return filepath.Join(cfg.Docker.AgentDir, "models.json")
}

// writeModelsConfig asks docker.modelBaseURL which models it has loaded and writes
// the catalog into docker.agentDir, where the configured mount puts it in every
// container's pi agent directory.
//
// The router is asked rather than the config believed, for two reasons: which GGUFs
// are loaded right now is only true of the router, and a model name that is not
// there stops the server at startup with the router's answer in hand, instead of
// starting a container that says the model is unknown three seconds later.
//
// apiKey is a placeholder. The credential comes from auth.json, which is mounted;
// the catalog only says where the provider lives. Nothing secret is written here, so
// the file can sit next to orc.mcp.json and be read by anything on the machine.
//
// Every provider named in agents: is declared at this one base URL, which is what a
// single local router wants and the wrong answer for a mix of local and hosted
// providers; that would want a catalog per provider rather than one URL for all.
func writeModelsConfig(cfg *OrcAiConfig) error {
	base := strings.TrimSuffix(strings.TrimSpace(cfg.Docker.ModelBaseURL), "/")
	path := modelsConfigPath(cfg)
	if path == "" {
		return nil // no router to declare, or no directory to declare it in
	}

	client := &http.Client{Timeout: 10 * time.Second}
	url := base + "/v1/models"

	// The catalog is asked for the same way the decision call is made, because a
	// router that does not serve its model list to an anonymous caller is not a
	// router anyone can build a catalog against: agent.decision.keyFile or keyEnv,
	// read on demand, sent as a bearer token, and named in the log by its source and
	// never by its value. A router that serves the list openly - which is what every
	// router did before this one - gets no header at all, so leaving the key out
	// stays the way to talk to one.
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	key, source, err := cfg.Agent.Decision.DecisionKey()
	if err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	if key != "" {
		log.Printf("asking %s for its models with the key from %s", url, source)
		req.Header.Set("Authorization", "Bearer "+key)
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}

	var served servedModels
	if err := json.NewDecoder(resp.Body).Decode(&served); err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	if len(served.Data) == 0 {
		return fmt.Errorf("%s: served no models", url)
	}

	available := make(map[string]bool, len(served.Data))
	models := make([]map[string]any, 0, len(served.Data))
	for _, m := range served.Data {
		if m.ID == "" || available[m.ID] {
			continue
		}
		available[m.ID] = true
		models = append(models, map[string]any{"id": m.ID})
	}

	// The decision model is the one name the workflow asks of the router that no
	// agent's entry carries, so it is checked against the same catalog: a stage
	// that would be decided by a model nothing serves is refused here, rather than
	// by a run that parks its ticket after a hop or two of it.
	if m := cfg.Agent.Decision.Model; m != "" && !available[m] {
		return fmt.Errorf("agent.decision.model %q is not one %s serves: %s",
			m, url, strings.Join(sortedKeys(available), ", "))
	}

	file := modelsFile{Providers: map[string]providerModels{}}
	// The map key is the agent's name; the value does not carry it, because that is
	// filled in by resolveAgent at claim time.
	for name, agent := range cfg.Agents {
		if agent.Provider == "" {
			continue
		}
		if !available[agent.Model] {
			return fmt.Errorf("agent %q wants model %q, which %s does not serve: %s",
				name, agent.Model, url, strings.Join(sortedKeys(available), ", "))
		}

		file.Providers[agent.Provider] = providerModels{
			BaseURL: base + "/v1",
			API:     "openai-completions",
			APIKey:  "none",
			Models:  models,
		}
	}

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

// sortedKeys lists a map's keys in order, so a generated file and a refusal read
// the same way every time.
func sortedKeys[V any](set map[string]V) []string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
