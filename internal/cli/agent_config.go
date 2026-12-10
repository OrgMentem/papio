// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"papio/internal/acquisitionagent"
	"papio/internal/agentcredential"
	"papio/internal/config"
	"papio/internal/credential"
)

// agentCredentialTarget is the one credential binding every key-bearing agent
// backend uses; its name predates the openai backend.
const agentCredentialTarget = "agent.typesafe"

// Retained only for reading pre-ADR-0030 profile-derived credentials. New writes
// use the common typed store through credentialConfigDependencies.
type agentCredentialStore interface {
	Load(context.Context, string) (string, error)
	Save(context.Context, string, string) error
	Delete(context.Context, string) error
}

type agentConfigDependencies = credentialConfigDependencies

// agentConfigResult never carries a secret: the endpoint appears only as its
// host and the command only as its program.
type agentConfigResult struct {
	Backend             string `json:"backend"`
	Model               string `json:"model,omitempty"`
	EndpointHost        string `json:"endpoint_host,omitempty"`
	Command             string `json:"command,omitempty"`
	Credential          string `json:"credential"`
	EnvironmentOverride string `json:"environment_override"`
	Reference           string `json:"reference,omitempty"`
	PreviousReference   string `json:"previous_reference,omitempty"`
	RestartRequired     *bool  `json:"restart_required,omitempty"`
}

// agentDisclosure states what one decision sends to recipient and what never
// leaves the machine. It is printed before any agent key is read.
func agentDisclosure(recipient string) string {
	return "Each decision sends the work's DOI and title, the page's host, path and title, up to 120 lines of visible page text, " +
		"control labels with link host and path, and the attempt's action history to " + recipient + ". " +
		"Query strings, fragments, cookies, password and card fields, and PDF bytes are never sent. " +
		"The model names only the source of a typed value (the institution name, DOI or title) and papio fills in the text, " +
		"but text the page shows back, such as an institution's name in its search results, is sent as page text."
}

// agentKeyRecipient names who receives observations once the agent key is
// bound: binding keeps an openai backend and otherwise selects TypeSafe.
func agentKeyRecipient(cfg config.Config) string {
	if cfg.Agent != nil && cfg.Agent.Backend == config.AgentBackendOpenAI {
		return "the endpoint at " + agentSummary(cfg.Agent).EndpointHost
	}
	return "TypeSafe"
}

// agentSetFlags are the non-secret settings of `config agent set`.
type agentSetFlags struct {
	backend, model, baseURL string
	command                 []string
	stdin                   bool
}

func newAgentConfigCommand(opt *options) *cobra.Command {
	return newAgentConfigCommandWithDependencies(opt, defaultCredentialConfigDependencies())
}

// These compatibility commands share storage, binding and publication with
// config credentials. Removal detaches enrollment; it never deletes a record
// that another profile may have deliberately bound.
func newAgentConfigCommandWithDependencies(opt *options, deps agentConfigDependencies) *cobra.Command {
	command := &cobra.Command{Use: "agent", Short: "Configure optional article-agent decisions", Annotations: map[string]string{"mcp:hidden": "true"}}
	var flags agentSetFlags
	set := &cobra.Command{Use: "set", Short: "Choose the article-agent backend; a key is saved in the OS credential store", Args: credentialArgs(0, 0), Long: "Enable article decisions for this configuration profile. --backend typesafe (the default for a profile without one) sends each decision's observation (the work's DOI and title, the page's host, path and title, up to 120 lines of visible page text, control labels with link host and path, and the action history; never query strings, fragments, cookies, password or card fields, or PDF bytes; a typed value is sent only where the page shows it back) to TypeSafe; openai sends it to the OpenAI-compatible endpoint at --base-url with --model; command runs the absolute program named by --command (repeat it for each argument) once for each decision, with no key. A key is stored as a shared-service typed credential with an explicit reference. Input is hidden; use --key-stdin for a secret-manager pipe. An openai endpoint on a loopback host may take an empty key. Without --backend the profile's current backend is kept, with its settings unless a flag replaces them. The running daemon keeps the old setting until it is stopped: run 'papio daemon stop' after changing it, and the next papio command starts the daemon with it.", RunE: func(cmd *cobra.Command, _ []string) error {
		result, prose, err := setAgent(cmd, opt, deps, flags)
		if err != nil {
			return err
		}
		return opt.printResult(result, "%s", prose)
	}}
	set.Flags().BoolVar(&flags.stdin, "key-stdin", false, "read the API key from standard input instead of a hidden terminal prompt")
	set.Flags().StringVar(&flags.backend, "backend", "", "decision backend: typesafe, openai or command")
	set.Flags().StringVar(&flags.model, "model", "", "model name (required for openai; overrides jev-latest for typesafe)")
	set.Flags().StringVar(&flags.baseURL, "base-url", "", "OpenAI-compatible API root, such as https://api.example.org/v1 (openai only)")
	set.Flags().StringArrayVar(&flags.command, "command", nil, "program and arguments of the command backend, one per flag; the first is an absolute path")
	status := &cobra.Command{Use: "status", Short: "Show agent configuration without revealing credentials", Args: credentialArgs(0, 0), Annotations: map[string]string{"mcp:read-only": "true"}, RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := opt.loadConfig()
		if err != nil {
			return credentialConfigLoadError(opt, cfg, err)
		}
		depsForCall, err := prepareCredentialEnvironment(deps, cfg, "")
		if err != nil {
			return err
		}
		binding, err := credentialBinding(cfg, agentCredentialTarget)
		if err != nil {
			return err
		}
		result := agentSummary(cfg.Agent)
		result.Reference = binding.Reference
		result.EnvironmentOverride = agentOverride(depsForCall, result.Backend, binding.Reference != "")
		result.Credential = "not_configured"
		if result.Backend == config.AgentBackendCommand {
			result.Credential = "not_used"
		} else if rows := credentialStatuses(cmd.Context(), cfg, []credential.Binding{binding}, depsForCall); len(rows) != 0 {
			result.Credential = rows[0].State
			if result.Credential == "ready" {
				result.Credential = "stored"
			}
			if rows[0].Source == "environment" && binding.Reference == "" && rows[0].State == "ready" {
				result.Credential = "environment"
			}
		}
		return opt.printResult(result, "Agent backend: %s%s; credential: %s; environment override: %s. This reports configuration, not the running daemon; run 'papio daemon stop' to apply changes.", result.Backend, agentDetails(result), result.Credential, result.EnvironmentOverride)
	}}
	remove := &cobra.Command{Use: "remove", Short: "Disable the configured agent while preserving stored credentials", Args: credentialArgs(0, 0), RunE: func(cmd *cobra.Command, _ []string) error {
		result, err := detachCredential(opt, deps, agentCredentialTarget)
		if err != nil {
			return err
		}
		restart := true
		return opt.printResult(agentConfigResult{Backend: "none", Credential: "detached", Reference: result.Reference, EnvironmentOverride: agentEnvironmentStatus(deps, false), RestartRequired: &restart}, "Agent disabled in config; stored credentials are unchanged. "+daemonStopStep+" Remove PAPIO_TYPESAFE_API_KEY from its launch environment too, if set. Use config credentials delete REFERENCE --yes to explicitly delete a shared record.%s", retainedCredentialNotice(result.Reference))
	}}
	command.AddCommand(set, status, remove)
	return command
}

// nextAgent derives the section `set` writes. A backend change starts from a
// clean section, keeping only the ceilings; the same backend keeps its
// settings unless a flag replaces them. The credential is set later.
func (f agentSetFlags) nextAgent(cmd *cobra.Command, current *config.Agent) config.Agent {
	backend := f.backend
	if backend == "" {
		backend = config.AgentBackendTypeSafe
		if current != nil && current.Backend != "" {
			backend = current.Backend
		}
	}
	next := config.Agent{Backend: backend}
	if current != nil {
		next.MaxDecisions, next.AttemptSeconds, next.RequestSeconds = current.MaxDecisions, current.AttemptSeconds, current.RequestSeconds
		if current.Backend == backend {
			next.Model, next.BaseURL, next.Command = current.Model, current.BaseURL, slices.Clone(current.Command)
		}
	}
	if cmd.Flags().Changed("model") {
		next.Model = f.model
	}
	if cmd.Flags().Changed("base-url") {
		next.BaseURL = f.baseURL
	}
	if cmd.Flags().Changed("command") {
		next.Command = slices.Clone(f.command)
	}
	return next
}

// setAgent writes the backend's settings and, for a key-bearing backend, a
// fresh credential record, in one configuration save. A new key is always
// asked for, so a key saved for one endpoint never follows a changed backend
// to another. Only references, settings and fixed messages are reported.
func setAgent(cmd *cobra.Command, opt *options, deps credentialConfigDependencies, flags agentSetFlags) (agentConfigResult, string, error) {
	cfg, snapshot, err := loadCredentialMutation(opt, deps)
	if err != nil {
		return agentConfigResult{}, "", err
	}
	deps, err = prepareCredentialEnvironment(deps, cfg, "")
	if err != nil {
		return agentConfigResult{}, "", err
	}
	binding, err := credentialBinding(cfg, agentCredentialTarget)
	if err != nil {
		return agentConfigResult{}, "", err
	}
	agent := flags.nextAgent(cmd, cfg.Agent)
	// Check the settings before any prompt or store write. Agent messages
	// name the key and never quote a value.
	if _, err := cfg.WithAgent(&agent); err != nil {
		return agentConfigResult{}, "", &usageError{err: err}
	}
	result := agentSummary(&agent)
	result.PreviousReference = binding.Reference
	restart := true
	result.RestartRequired = &restart
	result.Credential = "not_used"
	var record credential.Record
	keyed := false
	switch agent.Backend {
	case config.AgentBackendCommand:
		_, _ = fmt.Fprintln(opt.errOut, agentDisclosure("the command's standard input"))
	default:
		_, _ = fmt.Fprintln(opt.errOut, agentDisclosure(agentKeyRecipient(config.Config{Agent: &agent})))
		value, err := readAgentKey(cmd, opt, deps, flags.stdin)
		if err != nil {
			return agentConfigResult{}, "", err
		}
		loopback := false
		if agent.Backend == config.AgentBackendOpenAI {
			loopback, _ = acquisitionagent.ValidateBaseURL(agent.BaseURL)
		}
		if value == "" && loopback {
			result.Credential = "not_configured"
			break
		}
		record, err = credential.DecodeEnvironment(value, binding.Kinds)
		if err != nil || !credentialKindAllowed(record.Kind, binding.Kinds) {
			return agentConfigResult{}, "", credential.ErrInvalidRecord
		}
		if _, err := credential.Encode(record); err != nil {
			return agentConfigResult{}, "", credential.ErrInvalidRecord
		}
		keyed = true
	}
	if !keyed {
		next, err := cfg.WithAgent(&agent)
		if err != nil {
			return agentConfigResult{}, "", errors.New("agent configuration is invalid")
		}
		if err := deps.saveConfig(next, cfg.Path, snapshot); err != nil {
			return agentConfigResult{}, "", configSaveError(err, "original configuration was not replaced")
		}
		result.EnvironmentOverride = agentOverride(deps, agent.Backend, false)
		return result, agentSetProse(result), nil
	}
	ref, err := deps.newReference()
	if err != nil {
		return agentConfigResult{}, "", errors.New("credential reference could not be created")
	}
	staged := []credentialConfigResult{{Target: agentCredentialTarget, Reference: ref, Outcome: "staged"}}
	// Journal before the OS write: a kill between the vault mutation and the
	// config save must leave a discoverable reference, not a silent orphan.
	if err := journalPendingCredential(cfg.Path, ref, agentCredentialTarget); err != nil {
		return agentConfigResult{}, "", errors.New("credential staging could not be journaled; no credential was stored")
	}
	if err := stageCredential(cmd.Context(), deps, ref, record); err != nil {
		return agentConfigResult{}, "", stagedCredentialError(err, staged)
	}
	agent.CredentialRef = ref
	next, err := cfg.WithAgent(&agent)
	if err != nil {
		return agentConfigResult{}, "", stagedCredentialError(errors.New("credential configuration is invalid"), staged)
	}
	result.Reference, result.Credential = ref, "stored"
	result.EnvironmentOverride = agentOverride(deps, agent.Backend, true)
	if err := deps.saveConfig(next, cfg.Path, snapshot); err != nil {
		// An uncertain publication keeps the journal entry too: it is the only
		// record of the reference if the old configuration comes back.
		return agentConfigResult{}, "", stagedCredentialError(configSaveError(err, "original configuration was not replaced"), staged)
	}
	if err := clearPendingCredential(cfg.Path, ref); err != nil {
		return agentConfigResult{}, "", fmt.Errorf("configuration saved (%s), but the pending credential journal could not be updated; inspect %s before restarting.%s", ref, pendingCredentialPath(cfg.Path), retainedCredentialNotice(result.PreviousReference))
	}
	binding.Reference = ref
	binding.Legacy = credential.Record{}
	if actual, err := requireCredential(cmd.Context(), deps, binding); err != nil || actual != record {
		return agentConfigResult{}, "", fmt.Errorf("configuration saved (%s), but credential resolution could not be verified; inspect credentials status before restarting.%s", ref, retainedCredentialNotice(result.PreviousReference))
	}
	return result, agentSetProse(result), nil
}

// readAgentKey reads one key from stdin or a hidden prompt, without its
// line ending. The caller decides whether an empty key is acceptable.
func readAgentKey(cmd *cobra.Command, opt *options, deps credentialConfigDependencies, stdin bool) (string, error) {
	var raw []byte
	var err error
	if stdin {
		raw, err = io.ReadAll(io.LimitReader(cmd.InOrStdin(), 2051))
	} else {
		_, _ = fmt.Fprint(opt.errOut, "API key (hidden): ")
		raw, err = deps.readSecret(cmd.InOrStdin())
		_, _ = fmt.Fprintln(opt.errOut)
	}
	defer clear(raw)
	if err != nil {
		return "", errors.New("credential input could not be read")
	}
	return strings.TrimSuffix(strings.TrimSuffix(string(raw), "\n"), "\r"), nil
}

func agentSetProse(result agentConfigResult) string {
	var prose string
	switch result.Backend {
	case config.AgentBackendTypeSafe:
		prose = "TypeSafe key saved and bound to this profile (" + result.Reference + "). " + daemonStopStep + " This explicit reference takes precedence over PAPIO_TYPESAFE_API_KEY."
	case config.AgentBackendOpenAI:
		if result.Reference != "" {
			prose = "OpenAI-compatible backend saved; its key is bound to this profile (" + result.Reference + "). " + daemonStopStep
		} else {
			prose = "OpenAI-compatible backend saved without a key, for its loopback endpoint. " + daemonStopStep
		}
	default:
		prose = "Command backend saved; it uses no key. " + daemonStopStep
	}
	return prose + retainedCredentialNotice(result.PreviousReference)
}

// agentSummary reports the section's non-secret settings.
func agentSummary(agent *config.Agent) agentConfigResult {
	result := agentConfigResult{Backend: "none"}
	if agent == nil || agent.Backend == "" {
		return result
	}
	result.Backend, result.Model = agent.Backend, agent.Model
	if u, err := url.Parse(agent.BaseURL); err == nil && agent.BaseURL != "" {
		result.EndpointHost = u.Host
	}
	if len(agent.Command) != 0 {
		result.Command = agent.Command[0]
	}
	return result
}

func agentDetails(result agentConfigResult) string {
	var details []string
	if result.Model != "" {
		details = append(details, "model "+result.Model)
	}
	if result.EndpointHost != "" {
		details = append(details, "endpoint host "+result.EndpointHost)
	}
	if result.Command != "" {
		details = append(details, "command "+result.Command)
	}
	if len(details) == 0 {
		return ""
	}
	return " (" + strings.Join(details, ", ") + ")"
}

// agentOverride reports the legacy TypeSafe variable as this profile's
// backend sees it: openai and command never read it.
func agentOverride(deps credentialConfigDependencies, backend string, hasReference bool) string {
	if backend == config.AgentBackendOpenAI || backend == config.AgentBackendCommand {
		if _, present := deps.lookupEnv("PAPIO_TYPESAFE_API_KEY"); present {
			return "ignored"
		}
		return "unset"
	}
	return agentEnvironmentStatus(deps, hasReference)
}

func agentEnvironmentStatus(deps credentialConfigDependencies, hasReference bool) string {
	value, present := deps.lookupEnv("PAPIO_TYPESAFE_API_KEY")
	if !present {
		return "unset"
	}
	if hasReference {
		return "ignored"
	}
	if strings.TrimSpace(value) == "" {
		return "disabled"
	}
	if agentcredential.ValidateKey(strings.TrimSpace(value)) != nil {
		return "invalid"
	}
	return "enabled"
}
