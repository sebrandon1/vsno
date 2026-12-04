package cmd

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sebrandon1/vsno/lib/builder"
	"github.com/sebrandon1/vsno/lib/guest"
	"github.com/spf13/cobra"
)

// withAccessFlags runs f with the access commands' globals set, and restores
// them after. The flag values live in package variables, so a test that sets
// them must put them back for the tests that run next.
func withAccessFlags(t *testing.T, cfg string, ctxName string) {
	t.Helper()
	old := kubeconfig
	t.Cleanup(func() { kubeconfig = old })
	kubeconfig = cfg

	oldCtx := kubeContext
	t.Cleanup(func() { kubeContext = oldCtx })
	kubeContext = ctxName
}

// A kubeconfig that cannot be loaded stops every access command before it
// reaches the cluster: no fake is consulted, and each command says why.
func TestAccessEnvError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-kubeconfig")

	for _, c := range []struct {
		name string
		run  func() error
	}{
		{"accessEnv", func() error { _, err := accessEnv(context.Background()); return err }},
		{"kubeconfig cmd", func() error {
			kubeconfigCmd.SetContext(t.Context())
			return kubeconfigCmd.RunE(kubeconfigCmd, []string{"seed"})
		}},
		{"oc cmd", func() error {
			ocCmd.SetContext(t.Context())
			return ocCmd.RunE(ocCmd, []string{"seed", "get", "nodes"})
		}},
		{"ssh cmd", func() error { sshCmd.SetContext(t.Context()); return sshCmd.RunE(sshCmd, []string{"seed", "uptime"}) }},
		{"screenshot cmd", func() error {
			screenshotCmd.SetContext(t.Context())
			return screenshotCmd.RunE(screenshotCmd, []string{"seed"})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			withAccessFlags(t, missing, "")

			err := c.run()
			if err == nil || !strings.Contains(err.Error(), "kubeconfig") {
				t.Errorf("err = %v, want a kubeconfig error", err)
			}
		})
	}
}

// A kubeconfig that loads but has no context in it stops the commands at the
// same place, and says which one.
func TestAccessEnvBadContext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte("apiVersion: v1\nkind: Config\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"kubeconfig", "screenshot"} {
		t.Run(name, func(t *testing.T) {
			withAccessFlags(t, path, "no-such-context")
			cmd := map[string]*cobra.Command{
				"kubeconfig": kubeconfigCmd, "screenshot": screenshotCmd,
			}[name]

			err := cmd.RunE(cmd, []string{"seed"})
			if err == nil || !strings.Contains(err.Error(), "no-such-context") {
				t.Errorf("err = %v, want it to name the missing context", err)
			}
		})
	}
}

// A kubeconfig that loads is enough for runAccess: the helper takes over from
// there and the command's job is only to hand it the arguments. The leading "--"
// belongs to vsno, not to oc or ssh, and goes before they see them; everything
// after it — including flags that would otherwise be parsed as vsno's own —
// reaches the helper intact.
func TestRunAccessArgumentSplitting(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home) // a real ~/.kube/config must not decide this test

	path := filepath.Join(home, "kubeconfig")
	const cfg = `apiVersion: v1
kind: Config
clusters:
- name: fake
  cluster:
    server: https://fake.test:6443
contexts:
- name: fake
  context:
    cluster: fake
    user: fake
current-context: fake
users:
- name: fake
  user: {}
`
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	oldNS := namespace
	t.Cleanup(func() { namespace = oldNS })
	namespace = "vsno"

	for _, c := range []struct {
		name     string
		args     []string
		wantArgs []string
	}{
		{"strips the separator", []string{"seed", "--", "get", "nodes"}, []string{"get", "nodes"}},
		{"no separator", []string{"seed", "get", "nodes"}, []string{"get", "nodes"}},
		{"flags after -- stay with oc", []string{"seed", "--", "-o", "wide", "get", "clusterversion"}, []string{"-o", "wide", "get", "clusterversion"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			withAccessFlags(t, path, "")

			var (
				wantName  string
				gotArgs   []string
				gotStdout io.Writer
			)
			spy := func(_ context.Context, _ guest.Env, _, name string, args []string, s builder.IO) error {
				wantName, gotArgs, gotStdout = name, args, s.Stdout
				return nil
			}

			cmd := ocCmd
			cmd.SetContext(t.Context())
			var out bytes.Buffer
			cmd.SetOut(&out)
			if err := runAccess(cmd, c.args, spy); err != nil {
				t.Fatal(err)
			}

			if wantName != "seed" || !reflect.DeepEqual(gotArgs, c.wantArgs) {
				t.Errorf("helper saw %q with args %v, want seed and %v", wantName, gotArgs, c.wantArgs)
			}
			if gotStdout != &out {
				t.Error("the command's stdout did not reach the helper")
			}
		})
	}
}

// The environment error must surface from runAccess itself, before any helper
// runs: a broken kubeconfig is the command's problem to report.
func TestRunAccessEnvError(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-kubeconfig")

	calls := 0
	spy := func(context.Context, guest.Env, string, string, []string, builder.IO) error {
		calls++
		return nil
	}

	cmd := sshCmd
	cmd.SetContext(t.Context())
	withAccessFlags(t, missing, "")
	err := runAccess(cmd, []string{"seed"}, spy)
	if err == nil || !strings.Contains(err.Error(), "kubeconfig") {
		t.Errorf("err = %v, want a kubeconfig error", err)
	}
	if calls != 0 {
		t.Errorf("the helper ran %d times after the environment failed", calls)
	}
}
