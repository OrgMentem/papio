// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"papio/internal/config"
	"papio/internal/credential"
	"papio/internal/resolvers/libkey"
)

const libKeyEnvironmentKey = "PAPIO_LIBKEY_API_KEY"

func usesLibKeyEnvironment(ref string, windows bool) bool {
	name, ok := credential.EnvironmentName(ref)
	return ok && (name == libKeyEnvironmentKey || windows && strings.EqualFold(name, libKeyEnvironmentKey))
}

// Remove the setup key before init starts helpers. Never put it in argv.
func takeLibKeyEnvironmentKey(cfg config.Config) string {
	key := os.Getenv(libKeyEnvironmentKey)
	if key != "" {
		for _, binding := range cfg.CredentialBindings() {
			if usesLibKeyEnvironment(binding.Reference, runtime.GOOS == "windows") {
				// This is a runtime credential, not a setup input.
				return ""
			}
		}
	}
	_ = os.Unsetenv(libKeyEnvironmentKey)
	return strings.TrimSpace(key)
}

func readInitLibKey(in io.Reader, out io.Writer, scope string) (string, error) {
	file, ok := in.(*os.File)
	if !ok || !term.IsTerminal(int(file.Fd())) {
		return "", nil // Never fall back to an echoed prompt or read a piped answer as a key.
	}
	if _, err := fmt.Fprintf(out, "  › Third Iron %s key (hidden, blank to skip; saves in config.toml): ", scope); err != nil {
		return "", err
	}
	key, err := term.ReadPassword(int(file.Fd()))
	fmt.Fprintln(out)
	if err != nil {
		return "", errors.New("could not read the Third Iron key from the terminal")
	}
	return strings.TrimSpace(string(key)), nil
}

// Edit a single institution, then publish it with the rest of init's guarded save.
func (input *initOptions) configureAccess(cmd *cobra.Command, reader *bufio.Reader, out io.Writer, deps initDependencies, cfg *config.Config, inst *config.Institution, key string) error {
	guided := !input.nonInteractive && !input.skipBrowser && inst.OpenURLBase != ""
	for _, field := range []struct {
		flag, value, label string
		target             *string
	}{
		{"institution-name", input.institutionName, "Institution name for sign-in and library matching", &inst.InstitutionName},
		{"openathens-domain", input.openAthensDomain, "OpenAthens domain (blank to skip)", &inst.OpenAthensDomain},
		{"ezproxy-prefix", input.ezproxyPrefix, "EZproxy prefix or library link (blank to skip)", &inst.EZproxyPrefix},
	} {
		value := strings.TrimSpace(field.value)
		if !cmd.Flags().Changed(field.flag) {
			if !guided {
				continue
			}
			var err error
			value, err = initPrompt(reader, out, field.label, *field.target)
			if err != nil {
				return err
			}
		}
		if field.flag == "ezproxy-prefix" {
			prefix, err := config.EZproxyPrefixFromInput(value)
			if err != nil {
				return err
			}
			value = prefix
		}
		*field.target = value
	}
	if inst.OpenAthensDomain != "" && inst.EZproxyPrefix != "" {
		initLine(out, false, "Institution", "OpenAthens takes precedence over EZproxy. Use --openathens-domain= to use EZproxy instead.")
	}
	if err := input.configureLibKey(cmd, reader, out, deps, cfg, inst, key, guided); err != nil {
		return err
	}
	b := &cfg.Browser
	if input.resolver != "default" {
		if b.Resolvers == nil {
			b.Resolvers = make(map[string]config.Institution)
		}
		b.Resolvers[input.resolver] = *inst
		return nil
	}
	b.OpenURLBase, b.ShibbolethEntityID, b.ProquestAccountID = inst.OpenURLBase, inst.ShibbolethEntityID, inst.ProquestAccountID
	b.InstitutionName, b.OpenAthensDomain, b.EZproxyPrefix = inst.InstitutionName, inst.OpenAthensDomain, inst.EZproxyPrefix
	b.LibKeyMode, b.LibKeyLibraryID = inst.LibKeyMode, inst.LibKeyLibraryID
	b.LibKeyAPIKey, b.LibKeyCredentialRef = inst.LibKeyAPIKey, inst.LibKeyCredentialRef
	return nil
}

func (input *initOptions) configureLibKey(cmd *cobra.Command, reader *bufio.Reader, out io.Writer, deps initDependencies, cfg *config.Config, inst *config.Institution, key string, guided bool) error {
	mode := input.libkeyMode
	id := inst.LibKeyLibraryID
	if input.libkeySet {
		var err error
		id, err = libKeyLibraryIDFromInput(input.libkeyLibraryID)
		if err != nil {
			return err
		}
	}
	if mode == config.LibKeyModeOff || (input.libkeySet && id == 0) {
		if key != "" || (input.libkeySet && id > 0) || (mode != "" && mode != config.LibKeyModeOff) {
			return errors.New("cannot disable LibKey and supply a key, library id or active mode together")
		}
		inst.LibKeyLibraryID, inst.LibKeyMode = 0, config.LibKeyModeOff
		inst.LibKeyAPIKey, inst.LibKeyCredentialRef = "", ""
		return nil
	}
	if inst.LibKeyMode == config.LibKeyModeOff && mode == "" && !input.libkeySet && key == "" {
		return nil
	}
	source := cfg.Sources[config.SourceLibKey]
	own := inst.LibKeyAPIKey != "" || inst.LibKeyCredentialRef != ""
	shared := source.APIKey != "" || source.CredentialRef != ""
	profile := input.keyScope == "profile"
	if guided && key == "" && mode != config.LibKeyModeLink && !own && (!shared || profile) && deps.ReadLibKey != nil {
		var err error
		key, err = deps.ReadLibKey(cmd.InOrStdin(), out, input.keyScope)
		if err != nil {
			return err
		}
	}
	if key != "" {
		if (credential.Record{Kind: credential.KindLibKey, APIKey: key}).Validate() != nil {
			return errors.New("invalid Third Iron key")
		}
		if (profile && inst.LibKeyCredentialRef != "") || (!profile && source.CredentialRef != "") {
			return errors.New("this LibKey credential already uses a reference; unset PAPIO_LIBKEY_API_KEY or update it with papio config credentials set")
		}
		if profile {
			inst.LibKeyAPIKey, own = key, true
		} else {
			source.APIKey, shared = key, true
			cfg.Sources[config.SourceLibKey] = source
			if own {
				initLine(out, false, "LibKey", "This profile uses its own key instead of the shared key.")
			}
		}
		input.libkeyNote = "saved the " + input.keyScope + " key in config.toml; papio config credentials migrate moves it into the OS credential store"
	}
	if id == 0 && inst.OpenURLBase != "" && shared && !own && source.Enabled && mode != config.LibKeyModeLink && (guided || key != "" || mode == config.LibKeyModeAPI) {
		var err error
		id, err = discoverInitLibrary(cmd.Context(), reader, out, deps, *cfg, *inst, guided)
		if err != nil {
			return err
		}
	}
	if guided && !input.libkeySet && (id == 0 || inst.LibKeyLibraryID != 0) {
		raw, err := initPrompt(reader, out, "LibKey library id or BrowZine/LibKey.io URL (blank to keep)", libKeyPromptDefault(id))
		if err != nil {
			return err
		}
		id, err = libKeyLibraryIDFromInput(raw)
		if err != nil {
			return err
		}
	}
	if id == 0 {
		if key != "" || mode != "" {
			return errors.New("LibKey requires a library id; pass --libkey-library-id or omit the key and mode")
		}
		return nil
	}
	if mode == "" {
		mode = inst.LibKeyMode
		if key != "" || id != inst.LibKeyLibraryID {
			mode = config.LibKeyModeLink
			if own || shared {
				mode = config.LibKeyModeAPI
			}
		}
	}
	inst.LibKeyMode, inst.LibKeyLibraryID = mode, id
	return nil
}

func discoverInitLibrary(ctx context.Context, reader *bufio.Reader, out io.Writer, deps initDependencies, cfg config.Config, inst config.Institution, guided bool) (int64, error) {
	source := cfg.SourcePolicy(config.SourceLibKey)
	if source.CredentialRef != "" {
		// Resolve only the partner credential, never copy it into serializable config.
		binding := credential.Binding{Target: "sources.libkey", Reference: source.CredentialRef, Kinds: []credential.Kind{credential.KindLibKey}}
		resolved := credential.Resolve(ctx, []credential.Binding{binding}, credential.NewStore(), os.LookupEnv)
		record, ok := resolved.Record(binding.Target)
		if !ok {
			initLine(out, false, "LibKey", "Cannot read the shared credential. Enter the library id manually.")
			return 0, nil
		}
		source.APIKey = record.APIKey
	}
	libraries, err := deps.Libraries(ctx, cfg, source)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err != nil {
		initLine(out, false, "LibKey", "Cannot read the library list. Enter the library id manually.")
		return 0, nil
	}
	matches := libkey.MatchLibraries(libraries, inst.InstitutionName, inst.OpenURLBase)
	if len(matches) == 1 {
		fmt.Fprintf(out, "  LibKey matched %q (library id %d).\n", matches[0].Name, matches[0].ID)
		return matches[0].ID, nil
	}
	if len(matches) == 0 || !guided {
		return 0, nil
	}
	for i, match := range matches {
		fmt.Fprintf(out, "  %d. %q (library id %d)\n", i+1, match.Name, match.ID)
	}
	answer, err := initPrompt(reader, out, "Choose a library number or leave blank for manual entry", "")
	if err != nil || answer == "" {
		return 0, err
	}
	n, err := strconv.Atoi(answer)
	if err != nil || n < 1 || n > len(matches) {
		return 0, fmt.Errorf("choose a library number from 1 to %d", len(matches))
	}
	return matches[n-1].ID, nil
}
