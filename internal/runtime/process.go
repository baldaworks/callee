package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	resource "github.com/baldaworks/callee/internal/agent"
	acp "github.com/coder/acp-go-sdk"
	acpagent "github.com/metalagman/go-adk-acpagent/v2"
	"google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/session"
	"google.golang.org/genai"
)

// ProcessFactory starts one reusable provider transport process.
type ProcessFactory interface {
	Start(ctx context.Context, provider Provider) (ProviderProcess, error)
}

// ProviderProcess creates fresh Role visit sessions on one provider process.
type ProviderProcess interface {
	NewSession(ctx context.Context, role resource.Resource, effectiveID string) (AgentSession, error)
	Close() error
}

// CloseProviderProcess cleans up workflow-owned sessions before closing the provider.
func CloseProviderProcess(ctx context.Context, process ProviderProcess) error {
	closed := make(chan error, 1)

	go func() {
		var cleanupErr error
		if cleaner, ok := process.(interface {
			CleanupSessions(ctx context.Context) error
		}); ok {
			cleanupErr = cleaner.CleanupSessions(ctx)
		}

		closed <- errors.Join(cleanupErr, process.Close())
	}()

	select {
	case err := <-closed:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// AgentSession executes turns for one concrete Role visit.
type AgentSession interface {
	Prepare(ctx context.Context) error
	Turn(ctx context.Context, prompt string) (TurnResult, error)
}

// SessionConfiguration is the model and reasoning selection known for one
// Role session. Provider-reported values supersede the Role configuration.
type SessionConfiguration struct {
	Model     string
	Reasoning string
}

// Start initializes one reusable Norma-backed provider process.
func (f NormaFactory) Start(ctx context.Context, provider Provider) (ProviderProcess, error) {
	stderr, flush := f.diagnosticsWriter()

	agentInstance, closer, err := buildNormaAgent(ctx, provider, stderr, f.PermissionHandler)
	if err != nil {
		if flushErr := flush(); flushErr != nil {
			return nil, errors.Join(err, flushErr)
		}

		return nil, err
	}

	process, err := newNormaProcess(agentInstance, closer, flush, f.PermissionBinder)
	if err != nil {
		var cleanupErr error
		if closer != nil {
			cleanupErr = closer.Close()
		}

		cleanupErr = errors.Join(cleanupErr, flush())

		return nil, errors.Join(err, cleanupErr)
	}

	return process, nil
}

type remoteSession struct {
	id            acp.SessionId
	roleID        string
	deleteHistory bool
}

type acpSessionCleaner interface {
	CheckSessionDeletion(ctx context.Context) error
	CleanupSession(ctx context.Context, id acp.SessionId, deleteHistory bool) error
}

type normaProcess struct {
	cleaner          acpSessionCleaner
	remoteMu         sync.Mutex
	remoteSessions   []remoteSession
	runner           *runner.Runner
	sessions         session.Service
	closer           interface{ Close() error }
	flush            func() error
	permissionBinder func(acp.SessionId, resource.Resource)
}

func newNormaProcess(
	agentInstance agent.Agent,
	closer interface{ Close() error },
	flush func() error,
	permissionBinder func(acp.SessionId, resource.Resource),
) (*normaProcess, error) {
	sessions := session.InMemoryService()

	runtimeRunner, err := runner.New(runner.Config{AppName: "callee", Agent: agentInstance, SessionService: sessions})
	if err != nil {
		return nil, fmt.Errorf("create provider runner: %w", err)
	}

	cleaner, _ := agentInstance.(acpSessionCleaner)

	return &normaProcess{
		cleaner:          cleaner,
		runner:           runtimeRunner,
		sessions:         sessions,
		closer:           closer,
		flush:            flush,
		permissionBinder: permissionBinder,
	}, nil
}

func (p *normaProcess) NewSession(ctx context.Context, role resource.Resource, effectiveID string) (AgentSession, error) {
	deleteHistory := role.Spec.Provider != nil && role.Spec.Provider.DeleteSession
	if deleteHistory {
		if p.cleaner == nil {
			return nil, fmt.Errorf("agent %q: required ACP session deletion is unavailable", effectiveID)
		}

		if err := p.cleaner.CheckSessionDeletion(ctx); err != nil {
			return nil, fmt.Errorf("agent %q: %w", effectiveID, err)
		}
	}

	created, err := p.sessions.Create(ctx, &session.CreateRequest{
		AppName: "callee",
		UserID:  "callee",
		State:   agentSessionState(role),
	})
	if err != nil {
		return nil, fmt.Errorf("create agent %q session: %w", role.ID, err)
	}

	return &normaAgentSession{
		observeSession: func(id acp.SessionId) {
			p.remoteMu.Lock()
			defer p.remoteMu.Unlock()

			p.remoteSessions = append(p.remoteSessions, remoteSession{id: id, roleID: effectiveID, deleteHistory: deleteHistory})
		},
		runner:           p.runner,
		sessionID:        created.Session.ID(),
		role:             role,
		effectiveID:      effectiveID,
		configuration:    configuredSessionConfiguration(role),
		permissionBinder: p.permissionBinder,
	}, nil
}

// CleanupSessions releases sessions owned by this workflow before transport shutdown.
func (p *normaProcess) CleanupSessions(ctx context.Context) error {
	if p.cleaner == nil {
		return nil
	}

	p.remoteMu.Lock()
	sessions := p.remoteSessions
	p.remoteSessions = nil
	p.remoteMu.Unlock()

	var errs []error

	for _, session := range sessions {
		if err := p.cleaner.CleanupSession(ctx, session.id, session.deleteHistory); err != nil {
			errs = append(errs, fmt.Errorf("agent %q: clean up ACP session: %w", session.roleID, err))
		}
	}

	return errors.Join(errs...)
}

func (p *normaProcess) Close() error {
	var errs []error
	if p.closer != nil {
		errs = append(errs, p.closer.Close())
	}

	if p.flush != nil {
		errs = append(errs, p.flush())
	}

	return errors.Join(errs...)
}

type normaAgentSession struct {
	observeSession   func(acp.SessionId)
	runner           *runner.Runner
	sessionID        string
	remoteSessionID  acp.SessionId
	role             resource.Resource
	effectiveID      string
	configuration    SessionConfiguration
	permissionBinder func(acp.SessionId, resource.Resource)
}

type permissionSessionContextKey struct{}

// PermissionSession returns the remote session bound to an active role turn.
func PermissionSession(ctx context.Context) acp.SessionId {
	id, _ := ctx.Value(permissionSessionContextKey{}).(acp.SessionId)

	return id
}

// Configuration returns the current prepared ACP session selections.
func (s *normaAgentSession) Configuration() SessionConfiguration {
	return s.configuration
}

func (s *normaAgentSession) Turn(ctx context.Context, prompt string) (TurnResult, error) {
	var result TurnResult

	ctx = s.observe(ctx)

	ctx = context.WithValue(ctx, permissionSessionContextKey{}, s.remoteSessionID)
	for event, err := range s.runner.Run(ctx, "callee", s.sessionID, genai.NewContentFromText(prompt, genai.RoleUser), agent.RunConfig{}) {
		if err != nil {
			return result, err
		}

		if acpState, ok := event.Actions.StateDelta[acpagent.SessionStateKey]; ok {
			s.configuration = sessionConfigurationFromState(acpState, s.configuration)
		}

		if event.IsFinalResponse() {
			if event.UsageMetadata != nil {
				result.Usage = &TokenUsage{
					InputTokens:      int64(event.UsageMetadata.PromptTokenCount),
					OutputTokens:     int64(event.UsageMetadata.CandidatesTokenCount),
					TotalTokens:      int64(event.UsageMetadata.TotalTokenCount),
					CachedReadTokens: int64(event.UsageMetadata.CachedContentTokenCount),
				}
			}

			if event.Content != nil {
				for _, part := range event.Content.Parts {
					result.Content += part.Text
				}
			}
		}
	}

	if result.Content == "" {
		return result, fmt.Errorf("runtime returned no final text")
	}

	return result, nil
}

func (s *normaAgentSession) Prepare(ctx context.Context) error {
	const prepareInput = "callee prepare disposable ACP session"

	ctx = s.observe(ctx)

	// The Norma ACP adapter yields its session binding immediately after
	// session/new and before session/prompt. Returning from the iterator at that
	// event prepares and verifies remote session configuration without inference.
	for event, err := range s.runner.Run(ctx, "callee", s.sessionID, genai.NewContentFromText(prepareInput, genai.RoleUser), agent.RunConfig{}) {
		if err != nil {
			return err
		}

		acpState, ok := event.Actions.StateDelta[acpagent.SessionStateKey]
		if ok {
			s.configuration = sessionConfigurationFromState(acpState, s.configuration)

			if s.permissionBinder != nil {
				remoteSessionID, err := permissionSessionID(acpState)
				if err != nil {
					return fmt.Errorf("agent %q permission binding: %w", s.role.ID, err)
				}

				s.remoteSessionID = remoteSessionID
				roleOccurrence := s.role
				roleOccurrence.ID = s.effectiveID
				s.permissionBinder(remoteSessionID, roleOccurrence)
			}

			return nil
		}

		if event.IsFinalResponse() {
			return fmt.Errorf("provider produced a final response before ACP session binding")
		}
	}

	return fmt.Errorf("provider produced no ACP session binding")
}

func (s *normaAgentSession) observe(ctx context.Context) context.Context {
	if s.observeSession == nil {
		return ctx
	}

	return acpagent.WithNewSessionObserver(ctx, s.observeSession)
}

func configuredSessionConfiguration(role resource.Resource) SessionConfiguration {
	if role.Spec.Provider == nil {
		return SessionConfiguration{}
	}

	return SessionConfiguration{
		Model:     strings.TrimSpace(role.Spec.Provider.Model),
		Reasoning: strings.TrimSpace(role.Spec.Provider.Reasoning),
	}
}

func sessionConfigurationFromState(value any, fallback SessionConfiguration) SessionConfiguration {
	state, ok := value.(map[string]any)
	if !ok {
		return fallback
	}

	data, err := json.Marshal(state["config_values"])
	if err != nil {
		return fallback
	}

	var values []struct {
		ID    string `json:"id"`
		Value any    `json:"value"`
	}
	if err := json.Unmarshal(data, &values); err != nil {
		return fallback
	}

	configuration := fallback

	for _, value := range values {
		selected, ok := value.Value.(string)
		if !ok {
			continue
		}

		selected = strings.TrimSpace(selected)
		if selected == "" {
			continue
		}

		switch strings.TrimSpace(value.ID) {
		case "model":
			configuration.Model = selected
		case "reasoning", "reasoning_effort", "thought_level":
			configuration.Reasoning = selected
		}
	}

	return configuration
}

func permissionSessionID(value any) (acp.SessionId, error) {
	state, ok := value.(map[string]any)
	if !ok {
		return "", fmt.Errorf("ACP session state must be an object; got %T", value)
	}

	rawSessionID, ok := state["session_id"].(string)
	if !ok {
		return "", fmt.Errorf("ACP session state requires nonblank session_id")
	}

	sessionID := strings.TrimSpace(rawSessionID)
	if sessionID == "" {
		return "", fmt.Errorf("ACP session state requires nonblank session_id")
	}

	return acp.SessionId(sessionID), nil
}

func agentSessionState(role resource.Resource) map[string]any {
	provider := role.Spec.Provider
	if provider == nil {
		return nil
	}

	configValues := make([]acpagent.SessionConfigValue, 0, sessionConfigCapacity)
	if model := strings.TrimSpace(provider.Model); model != "" {
		configValues = append(configValues, acpagent.SelectSessionConfigValue("model", model))
	}

	if mode := strings.TrimSpace(provider.Mode); mode != "" {
		configValues = append(configValues, acpagent.SelectSessionConfigValue("mode", mode))
	}

	if reasoning := strings.TrimSpace(provider.Reasoning); reasoning != "" {
		configValues = append(configValues, acpagent.SelectSessionConfigValue("reasoning_effort", reasoning))
	}

	state := make(map[string]any)
	if len(configValues) > 0 {
		state["config_values"] = configValues
	}

	if provider.Type == "codex" {
		state["meta"] = map[string]any{"codex": map[string]any{"ephemeral": !provider.DeleteSession}}
	}

	if len(state) == 0 {
		return nil
	}

	return map[string]any{acpagent.SessionStateKey: state}
}
