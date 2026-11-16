package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// authedRouter is a router that serves the catalog only to a caller holding the key
// it was made with, and that remembers how it was asked. The mutex is what keeps a
// test honest under -race: the handler runs on the server's goroutine and the
// assertions run on the test's.
type authedRouter struct {
	key string

	mu    sync.Mutex
	asked int
	auth  []string
}

func (r *authedRouter) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.URL.Path != "/v1/models" {
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":"nothing here"}`)
		return
	}
	got := req.Header.Get("Authorization")

	r.mu.Lock()
	r.asked++
	r.auth = append(r.auth, got)
	want := r.key
	r.mu.Unlock()

	if want != "" && got != "Bearer "+want {
		w.WriteHeader(http.StatusUnauthorized)
		fmt.Fprint(w, `{"code":401,"reason":"Unauthorized","message":"Invalid authentication credentials"}`)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{"data":[{"id":"m"}]}`)
}

// asks is how many times the router was reached, and authorization is what the last
// request carried: what a test says about whether the key went out, and whether a
// refused catalog was asked for at all.
func (r *authedRouter) asks() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.asked
}

func (r *authedRouter) authorization() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.auth) == 0 {
		return ""
	}
	return r.auth[len(r.auth)-1]
}

// modelsCfg is the part of a loaded config the catalog needs: a router, somewhere to
// write the file, and one agent whose model the router serves.
func modelsCfg(t *testing.T, router string) *OrcAiConfig {
	t.Helper()
	cfg := &OrcAiConfig{}
	cfg.Docker.ModelBaseURL = router
	cfg.Docker.AgentDir = filepath.Join(t.TempDir(), "pi")
	cfg.Agents = map[string]AgentSpec{"coder": {Provider: "p", Model: "m"}}
	return cfg
}

// keyFile is a file holding a key and nothing else, which is the shape
// agent.decision.keyFile is defined as - so the newline on the end is part of what
// this checks, not decoration.
func keyFile(t *testing.T, key string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "api-key")
	if err := os.WriteFile(path, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestWriteModelsConfigAsksTheRouterWithTheConfiguredKey is the case the new router
// made real: a catalog served only to a caller that knows the key. The key comes from
// the same setting the decision call reads, and the router's answer is what gets
// written - proving both that the header went out and that its absence would have
// stopped the catalog, since this router refuses without it.
func TestWriteModelsConfigAsksTheRouterWithTheConfiguredKey(t *testing.T) {
	router := &authedRouter{key: "sekrit"}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	cfg := modelsCfg(t, server.URL)
	cfg.Agent.Decision.KeyFile = keyFile(t, "sekrit")

	if err := writeModelsConfig(cfg); err != nil {
		t.Fatalf("writeModelsConfig: %v", err)
	}
	if got, want := router.authorization(), "Bearer sekrit"; got != want {
		t.Errorf("Authorization = %q, want %q", got, want)
	}
	written, err := os.ReadFile(filepath.Join(cfg.Docker.AgentDir, "models.json"))
	if err != nil {
		t.Fatalf("reading the catalog: %v", err)
	}
	var file modelsFile
	if err := json.Unmarshal(written, &file); err != nil {
		t.Fatalf("the catalog is not the shape pi reads: %v\n%s", err, written)
	}
	models := file.Providers["p"].Models
	if len(models) != 1 || models[0]["id"] != "m" {
		t.Errorf("the catalog for provider p = %v, want the model the router served", models)
	}
}

// TestWriteModelsConfigAsksAnOpenRouterWithNoHeader keeps the other router: one that
// serves its list to anyone. No key configured means no header, exactly as before
// the key was wired in - nothing is sent to a router that did not ask for it.
func TestWriteModelsConfigAsksAnOpenRouterWithNoHeader(t *testing.T) {
	router := &authedRouter{}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	cfg := modelsCfg(t, server.URL)
	if err := writeModelsConfig(cfg); err != nil {
		t.Fatalf("writeModelsConfig: %v", err)
	}
	if got := router.authorization(); got != "" {
		t.Errorf("Authorization = %q, want no header when no key is configured", got)
	}
	if _, err := os.Stat(filepath.Join(cfg.Docker.AgentDir, "models.json")); err != nil {
		t.Errorf("no catalog was written for an open router: %v", err)
	}
}

// TestWriteModelsConfigSaysWhichKeyFileIsMissing is the refusal a person can act on:
// a key that is configured and not there is named, with the file, and the router is
// never asked - so a typo in the path does not come back as a bare 401 from a router
// three steps away.
func TestWriteModelsConfigSaysWhichKeyFileIsMissing(t *testing.T) {
	router := &authedRouter{key: "sekrit"}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	cfg := modelsCfg(t, server.URL)
	missing := filepath.Join(t.TempDir(), "not-there")
	cfg.Agent.Decision.KeyFile = missing

	err := writeModelsConfig(cfg)
	if err == nil {
		t.Fatal("a key file that is not there was accepted")
	}
	if !strings.Contains(err.Error(), missing) {
		t.Errorf("the refusal should name the file %s: %v", missing, err)
	}
	if n := router.asks(); n != 0 {
		t.Errorf("the router was asked %d times, want none: the key was missing", n)
	}
}

// TestWriteModelsConfigReportsARoutersRefusal is the wrong key: the request goes out
// and the answer is what a person is told, status and all, rather than a decode error
// about an empty body.
func TestWriteModelsConfigReportsARoutersRefusal(t *testing.T) {
	router := &authedRouter{key: "sekrit"}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	cfg := modelsCfg(t, server.URL)
	cfg.Agent.Decision.KeyFile = keyFile(t, "the-wrong-key")

	err := writeModelsConfig(cfg)
	if err == nil {
		t.Fatal("a refused catalog was accepted")
	}
	if !strings.Contains(err.Error(), "401") {
		t.Errorf("the refusal should carry the router's status: %v", err)
	}
	if router.asks() == 0 {
		t.Error("the router was never asked, so the wrong key was never sent")
	}
}
