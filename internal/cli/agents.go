package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	resource "github.com/baldaworks/callee/internal/agent"
	"github.com/baldaworks/callee/internal/logging"
	"github.com/baldaworks/callee/internal/registry"
	"github.com/baldaworks/callee/internal/runtime"
	"github.com/baldaworks/callee/internal/workflow"
	acp "github.com/coder/acp-go-sdk"
	acpagent "github.com/metalagman/go-adk-acpagent/v2"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cobra"
)

const agentListTabPadding = 2

var newWorkflowFactory = func(stderr io.Writer, interactor *terminalInteractor, pauses *workflow.PauseController) runtime.ProcessFactory {
	return workflowProcessFactory{
		stderr:     stderr,
		interactor: interactor,
		pauses:     pauses,
	}
}

type workflowProcessFactory struct {
	stderr     io.Writer
	interactor *terminalInteractor
	pauses     *workflow.PauseController
}

func (f workflowProcessFactory) Start(ctx context.Context, provider runtime.Provider) (runtime.ProviderProcess, error) {
	permissions := newWorkflowPermissionController(f.interactor, f.pauses)

	return (runtime.NormaFactory{
		Stderr:            f.stderr,
		PermissionHandler: permissions.handleADK,
		PermissionBinder:  permissions.Bind,
	}).Start(ctx, provider)
}

type agentRunOptions struct {
	message     string
	params      []string
	paramFiles  []string
	replTimeout time.Duration
	interactive bool
}

type agentListOutput struct {
	Agents []agentListItem `json:"agents"`
}

type agentListItem struct {
	ResourceID  string        `json:"resourceId"`
	APIVersion  string        `json:"apiVersion"`
	Kind        resource.Kind `json:"kind"`
	Description string        `json:"description"`
}

type agentViewOutput struct {
	ResourceID            string                   `json:"resourceId"`
	Resource              resource.Resource        `json:"resource"`
	SpecDrivenInteractive bool                     `json:"specDrivenInteractive"`
	Interactive           bool                     `json:"interactive"`
	ResolvedTree          *registry.ResolvedNode   `json:"resolvedTree"`
	RequiredParams        []registry.RequiredParam `json:"requiredParams"`
}

func agentCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agent",
		Short: "Run and inspect Callee agents",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			return errors.New("an agent command is required")
		},
	}
	cmd.AddCommand(agentRunCommand())
	cmd.AddCommand(agentImportCommand())
	cmd.AddCommand(agentListCommand())
	cmd.AddCommand(agentSchemaCommand())
	cmd.AddCommand(agentViewCommand())
	cmd.AddCommand(agentValidateCommand())

	return cmd
}

func agentValidateCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "validate <path>",
		Short: "Validate one Markdown or YAML agent file",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := args[0]
			if !resource.SupportsFile(path) {
				return fmt.Errorf("unsupported agent file extension %q (want .md, .yaml, or .yml)", filepath.Ext(path))
			}

			data, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("read agent file %q: %w", path, err)
			}

			id := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
			if id == "" {
				id = "agent"
			}

			if _, err := resource.Decode(id, path, data); err != nil {
				return fmt.Errorf("validate agent file %q: %w", path, err)
			}

			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s: ok\n", path)

			return err
		},
	}

	return cmd
}

func agentRunCommand() *cobra.Command {
	opts := &agentRunOptions{}

	cmd := &cobra.Command{
		Use:   "run <agent-id>",
		Short: "Run a versioned Callee agent tree",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWorkflowAgent(cmd, args[0], opts)
		},
	}
	cmd.Flags().StringVar(&opts.message, "message", "", "root user prompt; omit to read one line from the controlling terminal")
	cmd.Flags().StringArrayVar(&opts.params, "param", nil, "qualified Role parameter as node.name=value; repeatable")
	cmd.Flags().StringArrayVar(&opts.paramFiles, "param-file", nil, "qualified Role parameter as node.name=path; repeatable")
	cmd.Flags().DurationVar(&opts.replTimeout, "repl-timeout", resource.DefaultREPLTimeout(), "maximum wait for each operator prompt")
	cmd.Flags().BoolVar(&opts.interactive, "interactive", false, "override every Role's interactive mode for this run; use --interactive=true or --interactive=false")
	cmd.Flags().Lookup("interactive").NoOptDefVal = ""

	return cmd
}

func agentSchemaCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "schema <kind>",
		Short: "Print the JSON Schema for one Callee kind",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind, err := parseKindFilter(args[0])
			if err != nil {
				return err
			}

			data, err := resource.SchemaForKind(kind)
			if err != nil {
				return err
			}

			_, err = cmd.OutOrStdout().Write(data)

			return err
		},
	}

	return cmd
}

func runWorkflowAgent(cmd *cobra.Command, id string, opts *agentRunOptions) (resultErr error) {
	started := time.Now()
	runMetrics := &workflow.RunMetrics{}

	var interactiveOverride *bool
	if cmd.Flags().Changed("interactive") {
		interactiveOverride = &opts.interactive
	}

	permissionOverride, err := commandPermissionOverride(cmd)
	if err != nil {
		return err
	}

	var interactor *terminalInteractor

	var terminalCloser io.Closer
	defer func() {
		if terminalCloser != nil {
			_ = terminalCloser.Close()
		}
	}()

	// finish is idempotent because successful runs emit before writing stdout.
	finished := false
	finish := func(err error) {
		if finished {
			return
		}

		finished = true

		var waited time.Duration
		if interactor != nil {
			waited = interactor.WaitDuration()
		}

		writeAgentRunFinish(cmd.Context(), id, time.Since(started), waited, runMetrics.Usage(), err)
	}

	defer func() {
		finish(resultErr)
	}()

	if opts.replTimeout <= 0 {
		return fmt.Errorf("repl-timeout must be greater than zero")
	}

	configured, err := loadAgentRegistry(cmd)
	if err != nil {
		return err
	}

	root, err := configured.Resolve(id)
	if err != nil {
		return err
	}

	values, err := parameterValues(opts.params, opts.paramFiles, "workflow parameter", "is specified more than once")
	if err != nil {
		return err
	}

	if err := workflow.ValidateRuntimeParams(root, values); err != nil {
		return err
	}

	overrides, requiresInteraction, err := resolveAgentRunPolicy(root, values, interactiveOverride, permissionOverride)
	if err != nil {
		return err
	}

	interactiveRun := requiresInteraction
	if interactiveOverride != nil {
		interactiveRun = *interactiveOverride
	}

	prompt, interactor, terminalCloser, pauses, err := prepareAgentRun(
		cmd,
		root,
		values,
		opts,
		interactiveRun,
		overrides,
	)
	if err != nil {
		return err
	}

	factory := newWorkflowFactory(cmd.ErrOrStderr(), interactor, pauses)

	var runnerInteractor workflow.Interactor
	if interactor != nil {
		runnerInteractor = interactor
	}

	artifact, err := (workflow.Runner{
		Root:                root,
		Factory:             factory,
		Interactor:          runnerInteractor,
		Params:              values,
		Pauses:              pauses,
		Metrics:             runMetrics,
		InteractiveOverride: interactiveOverride,
		PermissionOverride:  permissionOverride,
	}).Run(cmd.Context(), prompt)
	if err != nil {
		return err
	}

	finish(nil)

	_, resultErr = io.WriteString(cmd.OutOrStdout(), artifact)

	return resultErr
}

func resolveAgentRunPolicy(
	root *registry.ResolvedNode,
	values map[string]string,
	interactive *bool,
	permissions *resource.PermissionMode,
) (workflow.PolicyOverrides, bool, error) {
	overrides := workflow.PolicyOverrides{Interactive: interactive, Permissions: permissions}
	if err := workflow.ValidateParallelPreflight(root, values, overrides); err != nil {
		return workflow.PolicyOverrides{}, false, err
	}

	requiresInteraction, err := workflow.TreeRequiresInteraction(root, overrides)

	return overrides, requiresInteraction, err
}

func prepareAgentRun(
	cmd *cobra.Command,
	root *registry.ResolvedNode,
	values map[string]string,
	opts *agentRunOptions,
	interactive bool,
	overrides workflow.PolicyOverrides,
) (string, *terminalInteractor, io.Closer, *workflow.PauseController, error) {
	messageSet := cmd.Flags().Changed("message")
	if messageSet && strings.TrimSpace(opts.message) == "" {
		return "", nil, nil, nil, fmt.Errorf("message must not be blank")
	}

	if !interactive {
		err := validateNonInteractiveRun(root, values, messageSet, overrides)

		return opts.message, nil, nil, nil, err
	}

	terminal, reader, err := agentTerminal()
	if err != nil {
		return "", nil, nil, nil, err
	}

	interactor := &terminalInteractor{
		reader:   reader,
		terminal: terminal,
		timeout:  opts.replTimeout,
	}

	prompt := opts.message

	if !messageSet {
		prompt, err = interactor.Prompt(cmd.Context(), "Prompt")
		if err != nil {
			_ = terminal.Close()

			return "", nil, nil, nil, err
		}
	}

	return prompt, interactor, terminal, workflow.NewPauseController(), nil
}

func validateNonInteractiveRun(
	root *registry.ResolvedNode,
	values map[string]string,
	messageSet bool,
	overrides workflow.PolicyOverrides,
) error {
	var issues []string
	if !messageSet {
		issues = append(issues, "an explicit nonblank --message is required")
	}

	for _, parameter := range registry.RequiredParams(root) {
		if _, ok := values[parameter.Key]; !ok {
			issues = append(issues, fmt.Sprintf("required parameter %q is missing", parameter.Key))
		}
	}

	var visit func(*registry.ResolvedNode)

	visit = func(node *registry.ResolvedNode) {
		switch node.Kind {
		case resource.HumanKind:
			issues = append(issues, fmt.Sprintf("Human %q requires operator input", node.EffectiveID))
		case resource.RoleKind, resource.DynamicRoleKind:
			issues = append(issues, nonInteractiveRoleIssues(node, overrides)...)
		}

		for _, child := range node.Children {
			visit(child)
		}
	}
	visit(root)

	if len(issues) > 0 {
		return fmt.Errorf("non-interactive mode preflight failed: %s", strings.Join(issues, "; "))
	}

	return nil
}

func nonInteractiveRoleIssues(node *registry.ResolvedNode, overrides workflow.PolicyOverrides) []string {
	policy, err := workflow.ResolveNodeRolePolicy(node, overrides)
	if err != nil {
		return []string{err.Error()}
	}

	var issues []string

	if policy.Interactive {
		issues = append(issues, fmt.Sprintf("Role %q uses the interactive protocol", node.EffectiveID))
	}

	if policy.Permissions == resource.PermissionModeAsk {
		issues = append(issues, fmt.Sprintf("Role %q uses permissions=ask", node.EffectiveID))
	}

	return issues
}

func writeAgentRunFinish(
	ctx context.Context,
	id string,
	duration time.Duration,
	wait time.Duration,
	usage runtime.UsageMetrics,
	resultErr error,
) {
	event := log.Ctx(ctx).Info().
		Str("id", id).
		Dur("agent_duration", logging.RoundElapsed(duration)).
		Dur("agent_wait_duration", logging.RoundElapsed(wait)).
		Str("agent_token_usage", string(usage.Status()))
	if resultErr != nil {
		event = event.Str("status", "error")
	} else {
		event = event.Str("status", "completed")
	}

	if usage.TurnsReported > 0 {
		event = event.
			Int64("agent_input_tokens", usage.InputTokens).
			Int64("agent_output_tokens", usage.OutputTokens).
			Int64("agent_total_tokens", usage.TotalTokens)
		if usage.CachedReadTokens != 0 {
			event = event.Int64("agent_cached_read_tokens", usage.CachedReadTokens)
		}
	}

	event.Msg("agent run finished")
}

func agentListCommand() *cobra.Command {
	var (
		kind       string
		jsonOutput bool
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List versioned Callee agents",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			configured, err := loadAgentRegistry(cmd)
			if err != nil {
				return err
			}

			filter, err := parseKindFilter(kind)
			if err != nil {
				return err
			}

			resources := configured.Agents()
			if jsonOutput {
				output := agentListOutput{Agents: make([]agentListItem, 0, len(resources))}
				for _, item := range resources {
					if filter != "" && item.Kind != filter {
						continue
					}

					output.Agents = append(output.Agents, agentListItem{
						ResourceID:  item.ID,
						APIVersion:  item.APIVersion,
						Kind:        item.Kind,
						Description: strings.TrimSpace(item.Spec.Description),
					})
				}

				return json.NewEncoder(cmd.OutOrStdout()).Encode(output)
			}

			out := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, agentListTabPadding, ' ', 0)
			if _, err := fmt.Fprintln(out, "ID\tKIND\tDESCRIPTION"); err != nil {
				return err
			}

			for _, item := range resources {
				if filter != "" && item.Kind != filter {
					continue
				}

				if _, err := fmt.Fprintf(out, "%s\t%s\t%s\n", item.ID, item.Kind, strings.TrimSpace(item.Spec.Description)); err != nil {
					return err
				}
			}

			return out.Flush()
		},
	}
	cmd.Flags().StringVar(&kind, "kind", "", "filter by Role, DynamicRole, Script, Human, TypeSafeJev, OpenRouterDecision, Sequential, Parallel, Loop, or Router")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output the catalog as JSON")

	return cmd
}

func agentViewCommand() *cobra.Command {
	var jsonOutput bool

	cmd := &cobra.Command{
		Use:   "view <agent-id>",
		Short: "View a versioned Callee agent and its resolved tree",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			permissionOverride, err := commandPermissionOverride(cmd)
			if err != nil {
				return err
			}

			configured, err := loadAgentRegistry(cmd)
			if err != nil {
				return err
			}

			selected, err := configured.GetAgent(args[0])
			if err != nil {
				return err
			}

			resolved, err := configured.Resolve(args[0])
			if err != nil {
				return err
			}

			specDrivenInteractive, err := workflow.TreeRequiresInteraction(resolved, workflow.PolicyOverrides{})
			if err != nil {
				return err
			}

			overrides := workflow.PolicyOverrides{Permissions: permissionOverride}

			interactive, err := workflow.TreeRequiresInteraction(resolved, overrides)
			if err != nil {
				return err
			}

			projected, err := projectResolvedTree(resolved, overrides)
			if err != nil {
				return err
			}

			required := registry.RequiredParams(projected)
			if jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(agentViewOutput{
					ResourceID:            selected.ID,
					Resource:              selected,
					SpecDrivenInteractive: specDrivenInteractive,
					Interactive:           interactive,
					ResolvedTree:          projected,
					RequiredParams:        required,
				})
			}

			return writeAgentView(cmd.OutOrStdout(), selected, projected, required, specDrivenInteractive, interactive)
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "output the canonical resource and resolved tree as JSON")

	return cmd
}

func parseKindFilter(value string) (resource.Kind, error) {
	switch resource.Kind(value) {
	case "":
		return "", nil
	case resource.RoleKind, resource.DynamicRoleKind, resource.ScriptKind, resource.HumanKind, resource.TypeSafeJevKind, resource.OpenRouterDecisionKind, resource.SequentialKind, resource.ParallelKind, resource.LoopKind, resource.RouterKind:
		return resource.Kind(value), nil
	default:
		return "", fmt.Errorf("unsupported kind %q (want Role, DynamicRole, Script, Human, TypeSafeJev, OpenRouterDecision, Sequential, Parallel, Loop, or Router)", value)
	}
}

func writeAgentView(
	output io.Writer,
	selected resource.Resource,
	resolved *registry.ResolvedNode,
	required []registry.RequiredParam,
	specDrivenInteractive, interactive bool,
) error {
	if _, err := fmt.Fprintf(output, "Resource\n  ID: %s\n  API version: %s\n  Kind: %s\n  Description: %s\n\n", selected.ID, selected.APIVersion, selected.Kind, strings.TrimSpace(selected.Spec.Description)); err != nil {
		return err
	}

	if _, err := fmt.Fprintf(output, "Execution Policy\n  Spec-driven interactive: %t\n  Interactive: %t\n\n", specDrivenInteractive, interactive); err != nil {
		return err
	}

	if _, err := fmt.Fprintln(output, "Resolved Tree"); err != nil {
		return err
	}

	if err := writeResolvedNode(output, resolved, "  "); err != nil {
		return err
	}

	if _, err := fmt.Fprintln(output, "\nRequired Parameters"); err != nil {
		return err
	}

	if len(required) == 0 {
		_, err := fmt.Fprintln(output, "  none")

		return err
	}

	for _, parameter := range required {
		if _, err := fmt.Fprintf(output, "  %s — %s (source: %s)\n", parameter.Key, parameter.Description, parameter.SourceRoleID); err != nil {
			return err
		}
	}

	return nil
}

func writeResolvedNode(output io.Writer, node *registry.ResolvedNode, indent string) error {
	policy := fmt.Sprintf(" canEscalate=%t", node.CanEscalate)
	if node.Edge.Default {
		policy += " default=true"
	} else if node.Edge.Route != "" {
		policy += fmt.Sprintf(" route=%q", node.Edge.Route)
	}

	switch node.Kind {
	case resource.RoleKind, resource.DynamicRoleKind:
		permissionMode := resource.PermissionModeAsk
		if node.Permissions != nil {
			permissionMode = node.Permissions.Mode
		}

		authoredPermissionMode := "default"
		if node.AuthoredPermissions != nil {
			authoredPermissionMode = string(node.AuthoredPermissions.Mode)
		}

		policy += fmt.Sprintf(
			" authoredInteractive=%t interactive=%t permissions=%s authoredPermissions=%s",
			node.AuthoredInteractive != nil && *node.AuthoredInteractive,
			node.Interactive != nil && *node.Interactive,
			permissionMode,
			authoredPermissionMode,
		)
		if node.Kind == resource.DynamicRoleKind {
			policy += " provider=runtime"
		}
	case resource.ScriptKind:
		policy += fmt.Sprintf(
			" shell=%s onNonZero=%s",
			node.Resource.ScriptShell(),
			node.Resource.NonZeroPolicy(),
		)
	case resource.TypeSafeJevKind, resource.OpenRouterDecisionKind:
		policy += fmt.Sprintf(
			" model=%s timeout=%s",
			node.Resource.EvaluationModel(),
			node.Resource.EvaluationTimeout(),
		)
	case resource.LoopKind:
		maxIterations := 0
		if node.MaxIterations != nil {
			maxIterations = *node.MaxIterations
		}

		policy += fmt.Sprintf(" maxIterations=%d onExhausted=%s", maxIterations, node.OnExhausted)
	}

	if _, err := fmt.Fprintf(output, "%s%s [%s] -> %s%s\n", indent, node.EffectiveID, node.Kind, node.ResourceID, policy); err != nil {
		return err
	}

	for _, child := range node.Children {
		if err := writeResolvedNode(output, child, indent+"  "); err != nil {
			return err
		}
	}

	return nil
}

func projectResolvedTree(root *registry.ResolvedNode, overrides workflow.PolicyOverrides) (*registry.ResolvedNode, error) {
	if root == nil {
		return nil, fmt.Errorf("workflow root is required")
	}

	projected := *root

	projected.Children = make([]*registry.ResolvedNode, len(root.Children))
	if resource.IsRoleKind(root.Kind) {
		policy, err := workflow.ResolveNodeRolePolicy(root, overrides)
		if err != nil {
			return nil, err
		}

		authoredInteractive := root.Resource.Interactive()
		interactive := policy.Interactive
		projected.AuthoredInteractive = &authoredInteractive
		projected.Interactive = &interactive
		projected.REPL = &interactive
		projected.Permissions = &resource.Permissions{Mode: policy.Permissions}
	}

	for index, child := range root.Children {
		projectedChild, err := projectResolvedTree(child, overrides)
		if err != nil {
			return nil, err
		}

		projected.Children[index] = projectedChild
	}

	return &projected, nil
}

type terminalInteractor struct {
	reader   *bufio.Reader
	terminal io.Writer
	timeout  time.Duration

	waitMu       sync.Mutex
	waitDuration time.Duration
}

func (i *terminalInteractor) Prompt(ctx context.Context, label string) (string, error) {
	started := time.Now()

	defer func() {
		i.waitMu.Lock()
		i.waitDuration += time.Since(started)
		i.waitMu.Unlock()
	}()

	for {
		if _, err := fmt.Fprintf(i.terminal, "%s: ", label); err != nil {
			return "", err
		}

		promptCtx, cancel := context.WithTimeout(ctx, i.timeout)
		line, err := readLine(promptCtx, i.reader)

		cancel()

		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}

		if errors.Is(err, io.EOF) && line == "" {
			return "", fmt.Errorf("interactive terminal closed")
		}

		value := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if value == "/abort" {
			return "", fmt.Errorf("workflow aborted by operator")
		}

		if strings.TrimSpace(value) != "" {
			return value, nil
		}
	}
}

func (i *terminalInteractor) WaitDuration() time.Duration {
	i.waitMu.Lock()
	defer i.waitMu.Unlock()

	return i.waitDuration
}

func (i *terminalInteractor) Display(text string) error {
	_, err := fmt.Fprintln(i.terminal, text)

	return err
}

type workflowPermissionPolicy struct {
	effectiveID string
	kind        resource.Kind
	mode        resource.PermissionMode
}

type workflowPermissionController struct {
	interactor *terminalInteractor
	pauses     permissionPauser

	mu       sync.RWMutex
	policies map[acp.SessionId]workflowPermissionPolicy
}

type permissionPauser interface {
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
}

func newWorkflowPermissionController(interactor *terminalInteractor, pauses *workflow.PauseController) *workflowPermissionController {
	return &workflowPermissionController{
		interactor: interactor,
		pauses:     pauses,
		policies:   make(map[acp.SessionId]workflowPermissionPolicy),
	}
}

func (c *workflowPermissionController) Bind(sessionID acp.SessionId, role resource.Resource) {
	c.mu.Lock()
	defer c.mu.Unlock()

	kind := role.Kind
	if kind == "" {
		kind = resource.RoleKind
	}

	c.policies[sessionID] = workflowPermissionPolicy{
		effectiveID: role.ID,
		kind:        kind,
		mode:        role.EffectivePermissionMode(),
	}
}

func (c *workflowPermissionController) Handle(ctx context.Context, request acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	started := time.Now()

	c.mu.RLock()
	policy, ok := c.policies[request.SessionId]
	c.mu.RUnlock()

	loggerContext := log.Ctx(ctx).With().
		Str("acp_session_id", string(request.SessionId)).
		Str("tool_call_id", string(request.ToolCall.ToolCallId))
	if title := permissionRequestTitle(request); title != "" {
		loggerContext = loggerContext.Str("title", title)
	}

	if request.ToolCall.Kind != nil {
		loggerContext = loggerContext.Str("tool_kind", string(*request.ToolCall.Kind))
	}

	if ok {
		loggerContext = loggerContext.
			Str("id", policy.effectiveID).
			Str("kind", string(policy.kind)).
			Str("policy", string(policy.mode))
	}

	logger := loggerContext.Logger()
	logger.Info().Int("option_count", len(request.Options)).Msg("permission request received")

	if !ok {
		err := fmt.Errorf("permission request for unbound ACP session %q", request.SessionId)
		logger.Error().Err(err).Dur("duration", logging.RoundElapsed(time.Since(started))).Msg("permission request failed")

		return acp.RequestPermissionResponse{}, err
	}

	response, err := c.respond(ctx, policy, request)
	if err != nil {
		logger.Error().Err(err).Dur("duration", logging.RoundElapsed(time.Since(started))).Msg("permission request failed")

		return acp.RequestPermissionResponse{}, err
	}

	answer := logger.Info().
		Str("outcome", permissionOutcomeLabel(response.Outcome)).
		Dur("duration", logging.RoundElapsed(time.Since(started)))
	if kind, found := selectedPermissionOptionKind(response.Outcome, request.Options); found {
		answer = answer.Str("option_kind", string(kind))
	}

	answer.Msg("permission request answered")

	return response, nil
}

func (c *workflowPermissionController) handleADK(ctx context.Context, request acpagent.PermissionRequest) (acpagent.PermissionDecision, error) {
	tool := request.ToolCall

	update := acp.ToolCallUpdate{
		ToolCallId: acp.ToolCallId(tool.ID),
		Title:      &tool.Title,
	}
	if tool.Kind != "" {
		update.Kind = acp.Ptr(acp.ToolKind(tool.Kind))
	}

	for _, item := range tool.Content {
		switch item.Kind {
		case acpagent.PermissionContentKindText:
			update.Content = append(update.Content, acp.ToolCallContent{Content: &acp.ToolCallContentContent{Content: acp.TextBlock(item.Text)}})
		case acpagent.PermissionContentKindDiff:
			update.Content = append(update.Content, acp.ToolCallContent{Diff: &acp.ToolCallContentDiff{Path: item.Path}})
		case acpagent.PermissionContentKindTerminal:
			update.Content = append(update.Content, acp.ToolCallContent{Terminal: &acp.ToolCallContentTerminal{TerminalId: item.TerminalID}})
		}
	}

	options := make([]acp.PermissionOption, 0, len(request.Options))
	for _, option := range request.Options {
		options = append(options, acp.PermissionOption{OptionId: acp.PermissionOptionId(option.ID), Name: option.Name, Kind: acp.PermissionOptionKind(option.Kind)})
	}

	response, err := c.Handle(ctx, acp.RequestPermissionRequest{SessionId: runtime.PermissionSession(ctx), ToolCall: update, Options: options})
	if err != nil {
		return acpagent.PermissionDecision{}, err
	}

	if selected := response.Outcome.Selected; selected != nil {
		return acpagent.PermissionDecision{OptionID: string(selected.OptionId)}, nil
	}

	return acpagent.PermissionDecision{Canceled: true}, nil
}

func (c *workflowPermissionController) respond(
	ctx context.Context,
	policy workflowPermissionPolicy,
	request acp.RequestPermissionRequest,
) (acp.RequestPermissionResponse, error) {
	switch policy.mode {
	case resource.PermissionModeAsk:
		return c.ask(ctx, request)
	case resource.PermissionModeAllow:
		return automaticPermissionResponse(policy, request.Options,
			acp.PermissionOptionKindAllowOnce,
			acp.PermissionOptionKindAllowAlways,
		)
	case resource.PermissionModeDeny:
		return automaticPermissionResponse(policy, request.Options,
			acp.PermissionOptionKindRejectOnce,
			acp.PermissionOptionKindRejectAlways,
		)
	default:
		return acp.RequestPermissionResponse{}, fmt.Errorf("agent %q has unsupported permission policy %q", policy.effectiveID, policy.mode)
	}
}

func (c *workflowPermissionController) ask(ctx context.Context, request acp.RequestPermissionRequest) (response acp.RequestPermissionResponse, resultErr error) {
	if len(request.Options) == 0 {
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}

	if c.interactor == nil || c.pauses == nil {
		return acp.RequestPermissionResponse{}, fmt.Errorf("permission selection requires an interactive run")
	}

	if err := c.pauses.Pause(ctx); err != nil {
		return acp.RequestPermissionResponse{}, err
	}
	defer func() {
		resultErr = errors.Join(resultErr, c.pauses.Resume(ctx))
	}()

	var choices strings.Builder
	choices.WriteString("Permission required:\n")
	choices.WriteString(permissionRequestTTYDetails(request))

	for index, option := range request.Options {
		_, _ = fmt.Fprintf(&choices, "%d) %s [%s]\n", index+1, option.Name, option.Kind)
	}

	if err := c.interactor.Display(strings.TrimSuffix(choices.String(), "\n")); err != nil {
		return acp.RequestPermissionResponse{}, err
	}

	answer, err := c.interactor.Prompt(ctx, "Select")
	if err != nil {
		return acp.RequestPermissionResponse{}, err
	}

	selection, err := strconv.Atoi(strings.TrimSpace(answer))
	if err != nil || selection < 1 || selection > len(request.Options) {
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}

	return acp.RequestPermissionResponse{
		Outcome: acp.NewRequestPermissionOutcomeSelected(request.Options[selection-1].OptionId),
	}, nil
}

func permissionRequestTTYDetails(request acp.RequestPermissionRequest) string {
	var details strings.Builder

	title := permissionRequestTitle(request)
	if title != "" {
		details.WriteString(title)
	} else {
		details.WriteString("Tool call")
	}

	if request.ToolCall.Kind != nil {
		_, _ = fmt.Fprintf(&details, " [%s]", *request.ToolCall.Kind)
	}

	details.WriteString("\n")

	content := permissionRequestContent(request.ToolCall.Content)
	if content != "" {
		details.WriteString("\n")
		details.WriteString(content)
		details.WriteString("\n")
	}

	details.WriteString("\n")

	return details.String()
}

func permissionRequestTitle(request acp.RequestPermissionRequest) string {
	if request.ToolCall.Title == nil {
		return ""
	}

	return strings.TrimSpace(*request.ToolCall.Title)
}

func permissionRequestContent(contents []acp.ToolCallContent) string {
	parts := make([]string, 0, len(contents))
	for _, content := range contents {
		part := permissionContentPart(content)
		if part != "" {
			parts = append(parts, part)
		}
	}

	return strings.Join(parts, "\n\n")
}

func permissionContentPart(content acp.ToolCallContent) string {
	switch {
	case content.Content != nil:
		block := content.Content.Content
		switch {
		case block.Text != nil:
			return strings.TrimSpace(block.Text.Text)
		case block.Image != nil:
			return fmt.Sprintf("[image: %s]", block.Image.MimeType)
		case block.Audio != nil:
			return fmt.Sprintf("[audio: %s]", block.Audio.MimeType)
		case block.ResourceLink != nil:
			return fmt.Sprintf("[resource: %s <%s>]", block.ResourceLink.Name, block.ResourceLink.Uri)
		case block.Resource != nil:
			return "[embedded resource]"
		default:
			return "[unsupported content]"
		}
	case content.Diff != nil:
		return fmt.Sprintf("[file diff: %s]", content.Diff.Path)
	case content.Terminal != nil:
		return fmt.Sprintf("[terminal: %s]", content.Terminal.TerminalId)
	default:
		return "[unsupported content]"
	}
}

func permissionOutcomeLabel(outcome acp.RequestPermissionOutcome) string {
	switch {
	case outcome.Selected != nil:
		return "selected"
	case outcome.Cancelled != nil:
		return "cancelled"
	default:
		return "unknown"
	}
}

func selectedPermissionOptionKind(
	outcome acp.RequestPermissionOutcome,
	options []acp.PermissionOption,
) (acp.PermissionOptionKind, bool) {
	if outcome.Selected == nil {
		return "", false
	}

	for _, option := range options {
		if option.OptionId == outcome.Selected.OptionId {
			return option.Kind, true
		}
	}

	return "", false
}

func automaticPermissionResponse(
	policy workflowPermissionPolicy,
	options []acp.PermissionOption,
	preferredKinds ...acp.PermissionOptionKind,
) (acp.RequestPermissionResponse, error) {
	for _, preferredKind := range preferredKinds {
		for _, option := range options {
			if option.Kind == preferredKind {
				return acp.RequestPermissionResponse{
					Outcome: acp.NewRequestPermissionOutcomeSelected(option.OptionId),
				}, nil
			}
		}
	}

	offeredKinds := make([]string, 0, len(options))
	for _, option := range options {
		offeredKinds = append(offeredKinds, string(option.Kind))
	}

	if len(offeredKinds) == 0 {
		offeredKinds = append(offeredKinds, "<none>")
	}

	return acp.RequestPermissionResponse{}, fmt.Errorf(
		"agent %q permission policy %q has no compatible ACP option (offered kinds: %s)",
		policy.effectiveID,
		policy.mode,
		strings.Join(offeredKinds, ", "),
	)
}

func agentTerminal() (io.ReadWriteCloser, *bufio.Reader, error) {
	terminal, err := openTerminal()
	if err != nil {
		return nil, nil, fmt.Errorf("interactive terminal is required: %w", err)
	}

	return terminal, bufio.NewReader(terminal), nil
}

func readLine(ctx context.Context, reader *bufio.Reader) (string, error) {
	type result struct {
		line string
		err  error
	}

	read := make(chan result, 1)

	go func() {
		line, err := reader.ReadString('\n')
		read <- result{line: line, err: err}
	}()

	select {
	case value := <-read:
		return value.line, value.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
