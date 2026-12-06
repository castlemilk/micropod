package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// Every flag a compose command declares is wired, honoured (with its
// reason) or refused: none is declared and silently ignored. A flag added
// without an entry in accountFlags fails here.
func TestEveryComposeFlagIsWiredHonouredOrRefused(t *testing.T) {
	group := (&CLI{}).composeCommand()
	check := func(cmd *cobra.Command, fs *pflag.FlagSet) {
		fs.VisitAll(func(f *pflag.Flag) {
			if f.Name == "help" {
				return
			}
			switch use := flagUse(f); {
			case use == "wired", use == "refused":
			case strings.HasPrefix(use, "honoured: ") && len(use) > len("honoured: "):
			default:
				t.Errorf("compose %s --%s is neither wired, honoured nor refused (add it to accountFlags)", cmd.Name(), f.Name)
			}
		})
	}
	check(group, group.LocalFlags())
	check(group, group.PersistentFlags())
	served := 0
	for _, sub := range group.Commands() {
		if sub.DisableFlagParsing {
			continue
		}
		served++
		check(sub, sub.LocalFlags())
	}
	if served < 25 {
		t.Fatalf("%d compose commands checked: the walk found too few", served)
	}
}

// A refused flag, given, is refused before the command does anything: no
// engine is asked (the one here is unreachable), and the message names the
// command and the flag.
func TestRefusedComposeFlagsSayNotSupportedYet(t *testing.T) {
	group := (&CLI{}).composeCommand()
	args := map[string][]string{"run": {"web"}, "exec": {"web", "true"}, "cp": {"web:/a", "/tmp/b"},
		"port": {"web", "80"}}
	type tc struct{ sub, flag string }
	var cases []tc
	group.PersistentFlags().VisitAll(func(f *pflag.Flag) {
		if flagUse(f) == "refused" {
			cases = append(cases, tc{"ps", f.Name})
		}
	})
	for _, sub := range group.Commands() {
		sub.LocalFlags().VisitAll(func(f *pflag.Flag) {
			if flagUse(f) == "refused" {
				cases = append(cases, tc{sub.Name(), f.Name})
			}
		})
	}
	if len(cases) < 10 {
		t.Fatalf("%d refused flags found", len(cases))
	}
	home := t.TempDir()
	env := map[string]string{"HOME": home, "DOCKER_CONFIG": filepath.Join(home, ".docker"),
		"DOCKER_HOST": "unix://" + filepath.Join(home, "no-engine.sock")}
	for _, c := range cases {
		flag := "--" + c.flag
		if f := group.PersistentFlags().Lookup(c.flag); f == nil {
			sub, _, _ := group.Find([]string{c.sub})
			if f = sub.Flags().Lookup(c.flag); f.Value.Type() != "bool" {
				flag += "=x"
			}
		}
		argv := append([]string{"docker", "compose", c.sub, flag}, args[c.sub]...)
		var out, errOut bytes.Buffer
		code := Main(context.Background(), argv, Streams{In: strings.NewReader(""), Out: &out, Err: &errOut},
			func(k string) string { return env[k] })
		want := "`docker compose " + c.sub + " --" + c.flag + "` is not supported yet"
		if code == 0 || !strings.Contains(errOut.String(), want) {
			t.Errorf("%v: exit %d, %q; want the refusal %q", argv[1:], code, errOut.String(), want)
		}
	}
}
