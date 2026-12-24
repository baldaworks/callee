package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const quickstartScriptWorkflow = `apiVersion: callee.metalagman.dev/v1alpha1
kind: Script
spec:
  description: Investigates the repository.
  body: |
    echo investigate
`

func TestQuickstartEmptyCatalogShowsSetupGuidance(t *testing.T) {
	isolateAgentRoots(t)

	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"quickstart"}, &stdout, &stderr); code != 0 {
		t.Fatalf("Run(quickstart) exit = %d, stderr = %q", code, stderr.String())
	}

	output := stdout.String()
	for _, want := range []string{
		"No agents were found",
		"callee setup codex",
		"callee setup claude",
		"callee setup cursor",
		"callee agent list",
		"callee promptkit role create interactive-designer",
		"--template interactive-design",
		"--provider codex",
		"--prompt-param description",
		"callee agent run roles/interactive-designer",
		"controlling TTY",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("quickstart output missing %q:\n%s", want, output)
		}
	}

	for _, forbidden := range []string{
		"workflows/investigate",
		"agent run workflows/",
		"--agent-root",
	} {
		if strings.Contains(output, forbidden) {
			t.Errorf("empty-catalog quickstart output contains %q:\n%s", forbidden, output)
		}
	}

	if stderr.Len() != 0 {
		t.Errorf("quickstart stderr = %q, want empty", stderr.String())
	}
}

func TestQuickstartStarterCatalogUsesInvestigateWorkflow(t *testing.T) {
	project := isolateAgentRoots(t)
	dir := filepath.Join(project, defaultProjectAgentDir)

	writeVersionedAgent(t, dir, "workflows/investigate.yaml", quickstartScriptWorkflow)
	writeVersionedAgent(t, dir, "roles/worker.md", `---
apiVersion: callee.metalagman.dev/v1alpha1
kind: Role
spec:
  description: Implements a task.
  provider:
    type: claude
---
Work: {{ .Input }}
`)

	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"quickstart"}, &stdout, &stderr); code != 0 {
		t.Fatalf("Run(quickstart) exit = %d, stderr = %q", code, stderr.String())
	}

	output := stdout.String()
	for _, want := range []string{
		"callee agent list",
		"callee agent view workflows/investigate",
		`callee agent run workflows/investigate --message "Explain this project's architecture and main entry points"`,
		"--provider claude",
		"callee agent run roles/interactive-designer",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("starter quickstart output missing %q:\n%s", want, output)
		}
	}

	if strings.Contains(output, "callee setup ") {
		t.Errorf("starter quickstart unexpectedly asks for setup:\n%s", output)
	}
}

func TestQuickstartNonStarterCatalogUsesFirstResourceForInspection(t *testing.T) {
	project := isolateAgentRoots(t)
	dir := filepath.Join(project, defaultProjectAgentDir)

	writeVersionedAgent(t, dir, "roles/zeta.md", `---
apiVersion: callee.metalagman.dev/v1alpha1
kind: Role
spec:
  description: Zeta worker.
  provider:
    type: codex
---
Work: {{ .Input }}
`)
	writeVersionedAgent(t, dir, "roles/alpha.md", `---
apiVersion: callee.metalagman.dev/v1alpha1
kind: Role
spec:
  description: Alpha worker.
  provider:
    type: opencode
---
Work: {{ .Input }}
`)

	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"quickstart"}, &stdout, &stderr); code != 0 {
		t.Fatalf("Run(quickstart) exit = %d, stderr = %q", code, stderr.String())
	}

	output := stdout.String()
	for _, want := range []string{
		"callee agent list",
		"callee agent view roles/alpha",
		"--provider opencode",
		"callee setup codex",
		"callee agent run roles/interactive-designer",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("non-starter quickstart output missing %q:\n%s", want, output)
		}
	}

	for _, forbidden := range []string{
		"callee agent view roles/zeta",
		"callee agent run roles/alpha",
		"workflows/investigate",
	} {
		if strings.Contains(output, forbidden) {
			t.Errorf("non-starter quickstart output contains %q:\n%s", forbidden, output)
		}
	}
}

func TestQuickstartFallsBackToCodexWithoutStaticRoleProvider(t *testing.T) {
	project := isolateAgentRoots(t)
	dir := filepath.Join(project, defaultProjectAgentDir)

	writeVersionedAgent(t, dir, "workflows/investigate.yaml", quickstartScriptWorkflow)

	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"quickstart"}, &stdout, &stderr); code != 0 {
		t.Fatalf("Run(quickstart) exit = %d, stderr = %q", code, stderr.String())
	}

	if output := stdout.String(); !strings.Contains(output, "--provider codex") {
		t.Errorf("quickstart output missing codex provider fallback:\n%s", output)
	}
}

func TestQuickstartPropagatesAgentRootToRenderedCommands(t *testing.T) {
	project := isolateAgentRoots(t)

	agentRoot := filepath.Join(project, "agents")
	if err := os.MkdirAll(agentRoot, 0o755); err != nil {
		t.Fatalf("os.MkdirAll(%q): %v", agentRoot, err)
	}

	writeVersionedAgent(t, agentRoot, "workflows/investigate.yaml", quickstartScriptWorkflow)

	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"--agent-root", agentRoot, "quickstart"}, &stdout, &stderr); code != 0 {
		t.Fatalf("Run(quickstart) exit = %d, stderr = %q", code, stderr.String())
	}

	output := stdout.String()
	for _, want := range []string{
		"callee --agent-root " + agentRoot + " agent list",
		"callee --agent-root " + agentRoot + " agent view workflows/investigate",
		"callee --agent-root " + agentRoot + " agent run workflows/investigate",
		"callee --agent-root " + agentRoot + " promptkit role create interactive-designer",
		"callee --agent-root " + agentRoot + " agent run roles/interactive-designer",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("agent-root quickstart output missing %q:\n%s", want, output)
		}
	}

	if strings.Contains(output, "  callee agent ") || strings.Contains(output, "  callee promptkit ") {
		t.Errorf("agent-root quickstart rendered command without flag:\n%s", output)
	}
}
