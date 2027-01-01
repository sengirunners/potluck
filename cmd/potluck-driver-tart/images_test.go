package main

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"
)

// The agent image is built FROM the default (so it keeps the runner and
// every tool a box needs) and pins its CLIs by version, never latest.
func TestAgentImageDockerfile(t *testing.T) {
	b, err := os.ReadFile("images/agent/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	d := string(b)
	for _, want := range []string{"ARG BASE=", "FROM ${BASE}", "USER runner", "test -x /home/runner/run.sh",
		"COPY package.json /tmp/agent-clis.json", `require("/tmp/agent-clis.json").dependencies`} {
		if !strings.Contains(d, want) {
			t.Errorf("the agent Dockerfile lacks %q", want)
		}
	}
	for _, v := range []string{"NODE_VERSION", "GH_VERSION"} {
		if !regexp.MustCompile(`(?m)^ARG ` + v + `=[0-9]+\.[0-9]+\.[0-9]+\s*$`).MatchString(d) {
			t.Errorf("the agent Dockerfile does not pin %s to an exact version", v)
		}
	}
	p, err := os.ReadFile("images/agent/package.json")
	if err != nil {
		t.Fatal(err)
	}
	var clis struct{ Dependencies map[string]string }
	if err := json.Unmarshal(p, &clis); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"@anthropic-ai/claude-code", "@openai/codex"} {
		if v := clis.Dependencies[n]; !regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(v) {
			t.Errorf("package.json does not pin %s to an exact version: %q", n, v)
		}
	}
	if strings.Contains(d, "@latest") {
		t.Errorf("the agent Dockerfile installs a @latest")
	}
	// The two lists the cloud-hypervisor layer's agent image is built from too (scripts/cloudhv-image.sh reads the
	// ARG lines; cloudhvimage_test.go) are what this image installs and checks for, not a copy of them.
	for _, use := range []string{`apt-get install [^\n]*\$AGENT_PACKAGES\b`, `for t in [^\n]*\$AGENT_TOOLS; do`} {
		if !regexp.MustCompile(use).MatchString(d) {
			t.Errorf("the agent Dockerfile has no %s: its list is no longer the one on its ARG line", use)
		}
	}
}
