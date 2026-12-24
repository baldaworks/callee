package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/baldaworks/callee/internal/agent"
	"github.com/spf13/cobra"
)

const (
	quickstartStarterWorkflowID      = "workflows/investigate"
	quickstartInteractiveRoleID      = "interactive-designer"
	quickstartDefaultProviderType    = "codex"
	quickstartStarterMessage         = "Explain this project's architecture and main entry points"
	quickstartInteractiveMessage     = "Help me design the next feature"
	quickstartInteractiveTemplate    = "interactive-design"
	quickstartInteractiveDescription = "Designs a feature interactively."
	quickstartInteractivePersona     = "software-architect"
)

var quickstartSetupTargets = []string{"codex", "claude", "grok", "copilot", "opencode", "cursor"}

// quickstartCommand prints local, repository-aware guidance for inspecting,
// running, and authoring agents without starting a provider or writing files.
func quickstartCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "quickstart",
		Short: "Print the fastest path to inspect and run agents in this repository",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			configured, err := loadAgentRegistry(cmd)
			if err != nil {
				return err
			}

			agentRoot, err := commandAgentRoot(cmd)
			if err != nil {
				return err
			}

			return writeQuickstart(cmd.OutOrStdout(), configured.Agents(), agentRoot)
		},
	}
}

func writeQuickstart(w io.Writer, resources []agent.Resource, agentRoot string) error {
	prefix := quickstartCommandPrefix(agentRoot)
	providerType := quickstartProviderType(resources)

	var out strings.Builder
	out.WriteString("Callee quickstart\n\n")

	switch {
	case len(resources) == 0:
		out.WriteString("No agents were found in the current catalog. Install a coding-agent integration and starter catalog first:\n")

		for _, target := range quickstartSetupTargets {
			fmt.Fprintf(&out, "  %ssetup %s\n", prefix, target)
		}

		out.WriteString("\nThen inspect the installed catalog:\n")
		fmt.Fprintf(&out, "  %sagent list\n", prefix)
	case hasResourceID(resources, quickstartStarterWorkflowID):
		out.WriteString("Inspect the starter catalog:\n")
		fmt.Fprintf(&out, "  %sagent list\n", prefix)
		fmt.Fprintf(&out, "  %sagent view %s\n", prefix, quickstartStarterWorkflowID)
		out.WriteString("\nRun the read-only starter workflow for one turn:\n")
		fmt.Fprintf(&out, "  %sagent run %s --message %q\n", prefix, quickstartStarterWorkflowID, quickstartStarterMessage)
	default:
		out.WriteString("Inspect the discovered catalog:\n")
		fmt.Fprintf(&out, "  %sagent list\n", prefix)
		fmt.Fprintf(&out, "  %sagent view %s\n", prefix, resources[0].ID)
		out.WriteString("\nNo starter workflow was found in this catalog. Install the starter resources with one of:\n")

		for _, target := range quickstartSetupTargets {
			fmt.Fprintf(&out, "  %ssetup %s\n", prefix, target)
		}
	}

	out.WriteString("\nCreate a multi-turn interactive designer from the embedded PromptKit template:\n")
	fmt.Fprintf(&out, "  %spromptkit role create %s --template %s --description %q --provider %s --prompt-param description --persona %s\n",
		prefix, quickstartInteractiveRoleID, quickstartInteractiveTemplate,
		quickstartInteractiveDescription, providerType, quickstartInteractivePersona)
	fmt.Fprintf(&out, "  %sagent run roles/%s --message %q\n",
		prefix, quickstartInteractiveRoleID, quickstartInteractiveMessage)
	out.WriteString("\nBoth examples above require a controlling TTY by default: Callee uses it for interactive turns, missing values, and permission prompts.\n")

	_, err := io.WriteString(w, out.String())

	return err
}

func quickstartCommandPrefix(agentRoot string) string {
	if agentRoot == "" {
		return "callee "
	}

	return fmt.Sprintf("callee --%s %s ", agentRootFlagName, agentRoot)
}

func hasResourceID(resources []agent.Resource, id string) bool {
	for _, resource := range resources {
		if resource.ID == id {
			return true
		}
	}

	return false
}

func quickstartProviderType(resources []agent.Resource) string {
	for _, resource := range resources {
		if resource.Kind != agent.RoleKind || resource.Spec.Provider == nil {
			continue
		}

		if providerType := strings.TrimSpace(resource.Spec.Provider.Type); providerType != "" {
			return providerType
		}
	}

	return quickstartDefaultProviderType
}
