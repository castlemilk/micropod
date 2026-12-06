package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Every flag of a compose command is accounted for, one of three ways:
//   - wired: the command reads it and does what docker compose does with it;
//   - honoured: what it asks for is what Micropod's compose always does (the
//     reason says why), so reading it would change nothing;
//   - refused: given, the command says it is not supported yet and does
//     nothing.
//
// A flag that is declared and silently ignored would be a quiet difference
// from docker compose: TestEveryComposeFlagIsWiredHonouredOrRefused walks
// the commands and fails on a flag that is none of the three.
const composeFlagUse = "micropod-compose-flag"

// wired marks flags of cmd the command reads.
func wired(cmd *cobra.Command, names ...string) { markFlags(cmd, "wired", names) }

// honoured marks flags whose request is Micropod's only behaviour.
func honoured(cmd *cobra.Command, reason string, names ...string) {
	if reason == "" {
		panic("honoured flags need their reason")
	}
	markFlags(cmd, "honoured: "+reason, names)
}

// refused marks flags the command refuses when they are given.
func refused(cmd *cobra.Command, names ...string) { markFlags(cmd, "refused", names) }

func markFlags(cmd *cobra.Command, use string, names []string) {
	for _, name := range names {
		f := cmd.Flags().Lookup(name)
		if f == nil {
			f = cmd.PersistentFlags().Lookup(name)
		}
		if f == nil {
			panic(fmt.Sprintf("compose %s: no flag --%s to mark %s", cmd.Name(), name, use))
		}
		if f.Annotations == nil {
			f.Annotations = map[string][]string{}
		}
		f.Annotations[composeFlagUse] = []string{use}
	}
}

// flagUse is how a flag is accounted for ("" when it is not).
func flagUse(f *pflag.Flag) string {
	if use := f.Annotations[composeFlagUse]; len(use) > 0 {
		return use[0]
	}
	return ""
}

// guardCompose makes every subcommand of group refuse its refused flags
// (and the group's) before it does anything, with docker compose's own
// environment defaults applied first.
func guardCompose(group *cobra.Command, o *composeFlags) {
	for _, sub := range group.Commands() {
		run := sub.RunE
		if run == nil {
			continue
		}
		sub.RunE = func(cmd *cobra.Command, args []string) error {
			var refusal error
			check := func(f *pflag.Flag) {
				if refusal == nil && flagUse(f) == "refused" {
					refusal = fmt.Errorf("`docker compose %s --%s` is not supported yet", cmd.Name(), f.Name)
				}
			}
			group.Flags().Visit(check)
			group.PersistentFlags().Visit(check)
			cmd.Flags().Visit(check)
			if refusal != nil {
				return refusal
			}
			if err := o.resolve(group); err != nil {
				return err
			}
			return run(cmd, args)
		}
	}
}

// resolve applies docker compose's environment defaults for the group's
// flags not given (COMPOSE_ENV_FILES, COMPOSE_PROGRESS, COMPOSE_ANSI) and
// checks --progress and --ansi as docker compose does. Micropod's compose
// prints plain progress and no colours: --progress json and --ansi always,
// which would ask for something else, are refused.
func (o *composeFlags) resolve(group *cobra.Command) error {
	env := map[string]string{}
	for _, kv := range Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, "COMPOSE_") {
			env[k] = v
		}
	}
	flags := group.Flags()
	if v, ok := env["COMPOSE_ENV_FILES"]; ok && !flags.Changed("env-file") {
		o.EnvFiles = strings.FieldsFunc(v, func(r rune) bool { return r == ',' })
	}
	if v, ok := env["COMPOSE_PROGRESS"]; ok && !flags.Changed("progress") {
		o.progress = v
	}
	if v, ok := env["COMPOSE_ANSI"]; ok && !flags.Changed("ansi") {
		o.ansi = v
	}
	switch o.progress {
	case "", "auto":
	case "tty":
		if o.ansi == "never" {
			return fmt.Errorf("can't use --progress tty while ANSI support is disabled")
		}
	case "plain":
		if o.ansi == "always" {
			return fmt.Errorf("can't use --progress plain while ANSI support is forced")
		}
	case "quiet", "none":
		o.progress = "quiet"
	case "json":
		return fmt.Errorf("`docker compose --progress json` is not supported yet")
	default:
		return fmt.Errorf("unsupported --progress value %q", o.progress)
	}
	if o.ansi == "always" {
		return fmt.Errorf("`docker compose --ansi always` is not supported yet")
	}
	if v, ok := env["COMPOSE_STATUS_STDOUT"]; ok {
		o.statusToStdout = slices.Contains([]string{"1", "t", "T", "TRUE", "true", "True"}, v)
	}
	return nil
}

const monochrome = "Micropod's compose prints no colours"

// accountFlags is the registry: how each compose command handles each of
// its flags. A flag added to a command must be added here, or
// TestEveryComposeFlagIsWiredHonouredOrRefused fails.
func accountFlags(group *cobra.Command) {
	wired(group, "file", "project-name", "project-directory", "env-file", "profile", "compatibility",
		"all-resources", "progress", "ansi")
	honoured(group, "Micropod's compose acts on one resource at a time, within every limit", "parallel")
	refused(group, "dry-run")
	for _, cmd := range group.Commands() {
		switch cmd.Name() {
		case "config":
			wired(cmd, "format", "quiet", "no-interpolate", "no-normalize", "no-path-resolution", "no-consistency",
				"no-env-resolution", "services", "volumes", "networks", "models", "profiles", "images", "hash",
				"variables", "environment", "output")
			refused(cmd, "resolve-image-digests", "lock-image-digests")
		case "version":
			wired(cmd, "format", "short")
		case "up":
			wired(cmd, "detach", "force-recreate", "no-recreate", "remove-orphans", "no-start", "build", "no-build",
				"pull", "timeout", "abort-on-container-exit", "abort-on-container-failure", "exit-code-from",
				"no-log-prefix", "wait", "wait-timeout", "no-deps", "scale", "always-recreate-deps",
				"renew-anon-volumes", "quiet-pull", "quiet-build", "menu")
			honoured(cmd, monochrome, "no-color")
			refused(cmd, "watch", "attach", "no-attach", "attach-dependencies", "timestamps", "yes")
		case "create":
			wired(cmd, "build", "force-recreate", "no-build", "no-recreate", "pull", "remove-orphans", "scale",
				"quiet-pull")
			refused(cmd, "yes")
		case "down":
			wired(cmd, "remove-orphans", "rmi", "timeout", "volumes")
		case "events":
			wired(cmd, "json", "since", "until")
		case "exec":
			wired(cmd, "detach", "env", "index", "interactive", "no-tty", "privileged", "user", "workdir")
		case "images":
			wired(cmd, "format", "quiet")
		case "kill":
			wired(cmd, "remove-orphans", "signal")
		case "logs":
			wired(cmd, "follow", "index", "no-log-prefix", "since", "tail", "timestamps", "until")
			honoured(cmd, monochrome, "no-color")
		case "ls":
			wired(cmd, "all", "filter", "format", "quiet")
		case "port":
			wired(cmd, "index", "protocol")
		case "ps":
			wired(cmd, "all", "format", "orphans", "quiet", "services", "status")
		case "pull":
			wired(cmd, "ignore-buildable", "ignore-pull-failures", "include-deps", "policy", "quiet")
		case "push":
			wired(cmd, "include-deps", "quiet")
			refused(cmd, "ignore-missing")
		case "restart":
			wired(cmd, "no-deps", "timeout")
		case "rm":
			wired(cmd, "force", "stop", "volumes")
		case "run":
			wired(cmd, "build", "detach", "entrypoint", "env", "interactive", "label", "name", "no-tty", "tty",
				"no-deps", "publish", "rm", "service-ports", "use-aliases", "user", "volume", "workdir", "cap-add",
				"cap-drop", "no-recreate", "pull", "quiet", "quiet-build", "quiet-pull", "remove-orphans")
			refused(cmd, "env-from-file")
		case "start":
			wired(cmd, "wait", "wait-timeout")
		case "stop":
			wired(cmd, "timeout")
		case "wait":
			wired(cmd, "down-project")
		case "cp":
			wired(cmd, "all", "archive", "follow-link", "index")
		case "build":
			wired(cmd, "no-cache", "pull", "quiet", "build-arg")
			refused(cmd, "builder", "check", "memory", "print", "provenance", "push", "sbom", "ssh",
				"with-dependencies")
		}
	}
}
