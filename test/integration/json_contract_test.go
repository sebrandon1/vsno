package integration

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// commandsWithoutJSON mirrors cmd/root.go's map: these hand a stream to the
// terminal or only report that they are done, so -o json is refused there.
// Keep this list in step with that one.
var commandsWithoutJSON = map[string]bool{
	"vsno oc":         true,
	"vsno ssh":        true,
	"vsno kubeconfig": true,
	"vsno screenshot": true,
	"vsno iso eject":  true,
}

// subcommandLine is one row of cobra's "Available Commands:" block: two spaces,
// the name, then at least two spaces before the short description.
var subcommandLine = regexp.MustCompile(`^  ([a-z][a-z0-9-]*)\s{2,}`)

// subcommands lists the child commands a help text offers.
func subcommands(help string) []string {
	var out []string
	in := false
	for _, line := range strings.Split(help, "\n") {
		if strings.TrimSpace(line) == "Available Commands:" {
			in = true
			continue
		}
		if !in {
			continue
		}
		if strings.TrimSpace(line) == "" {
			break
		}
		if m := subcommandLine.FindStringSubmatch(line); m != nil {
			out = append(out, m[1])
		}
	}
	return out
}

// commandPaths walks the command tree by asking the binary, so a new command
// is swept without editing this test. The root itself is not a command to run.
func commandPaths(t *testing.T) []string {
	t.Helper()
	var out []string
	var walk func(path string)
	walk = func(path string) {
		args := append(strings.Fields(path), "--help")
		help := run(t, "", args...).stdout
		if path != "" {
			out = append(out, path)
		}
		for _, name := range subcommands(help) {
			if name == "help" || name == "completion" {
				continue
			}
			walk(strings.TrimSpace(path + " " + name))
		}
	}
	walk("")
	return out
}

// TestJSONContract is the process-level rule the docs promise: with -o json, a
// command either refuses (nothing on stdout, the reason on stderr) or writes one
// JSON document. A human table on stdout under -o json breaks every script.
func TestJSONContract(t *testing.T) {
	host := newFakeHost(t)
	kubeconfig := host.kubeconfig(t)
	paths := commandPaths(t)
	if len(paths) < 20 {
		t.Fatalf("found %d commands; the help parser is probably broken", len(paths))
	}
	documents := 0
	for _, path := range paths {
		if commandsWithoutJSON["vsno "+path] {
			continue
		}
		t.Run(strings.ReplaceAll(path, " ", "_"), func(t *testing.T) {
			r := run(t, kubeconfig, append(strings.Fields(path), "-o", "json")...)
			out := strings.TrimSpace(r.stdout)
			if out == "" {
				return // refused, or failed before printing: stderr says why
			}
			if isHelp(out) {
				return // a parent with no Run prints its help, which is not output
			}
			if !json.Valid([]byte(out)) {
				t.Fatalf("stdout is not JSON (exit %d):\n%s", r.code, truncate(out, 300))
			}
			if c := out[0]; c != '{' && c != '[' {
				t.Fatalf("stdout is a JSON scalar, not a document (exit %d): %s", r.code, truncate(out, 120))
			}
			documents++
		})
	}
	// Without this the sweep could pass by every command refusing, which would
	// say nothing about the formatting it exists to check.
	if documents == 0 {
		t.Error("no command wrote a JSON document; the sweep tested nothing")
	}
	t.Logf("swept %d commands, %d wrote JSON", len(paths), documents)
}

// isHelp reports whether the output is cobra's help text.
func isHelp(out string) bool {
	return strings.Contains(out, "\nUsage:") && strings.Contains(out, "\nFlags:")
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

func TestSubcommandsParsesCobraHelp(t *testing.T) {
	help := "Some preamble.\n\nAvailable Commands:\n" +
		"  add          Mirror a release\n" +
		"  gc           Collect garbage\n\n" +
		"Flags:\n  -h, --help   help\n"
	got := subcommands(help)
	if len(got) != 2 || got[0] != "add" || got[1] != "gc" {
		t.Errorf("subcommands = %v, want [add gc]", got)
	}
	if got := subcommands("no commands here"); len(got) != 0 {
		t.Errorf("subcommands = %v, want none", got)
	}
}

func TestIsHelp(t *testing.T) {
	help := "Do a thing.\n\nUsage:\n  vsno thing [flags]\n\nFlags:\n  -h, --help\n"
	if !isHelp(help) {
		t.Error("cobra help not recognized")
	}
	if isHelp(`{"namespace":"vsno"}`) {
		t.Error("JSON mistaken for help")
	}
}
