package cmd

import (
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// docsCommandsPath is the hand-maintained CLI reference. This test keeps it in
// step with the cobra tree: the document is written for humans, so it is not
// generated, but every command and every local flag must be there.
const docsCommandsPath = "../docs/commands.md"

var (
	// docHeading matches "## `vsno precheck`" and "### `vsno seed create`".
	docHeading = regexp.MustCompile("^#{2,3} `vsno ([^`]+)`$")
	// longFlag matches a long flag name inside a table row's first cell:
	// "| `--node <name>` |" or "| `-w`, `--watch` |".
	longFlag = regexp.MustCompile("--([a-z0-9-]+)")
	// docCodeSpan matches every inline code span, used to find a command
	// mentioned outside a heading (the Contents and Subcommand tables).
	docCodeSpan = regexp.MustCompile("`([^`]+)`")
)

func readDocsCommands(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(docsCommandsPath)
	if err != nil {
		t.Fatalf("reading %s: %v", docsCommandsPath, err)
	}
	return string(b)
}

// proseLines returns the document's lines outside fenced code blocks, which
// are examples, not documentation of flags or commands.
func proseLines(doc string) []string {
	var out []string
	inFence := false
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(line, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		out = append(out, line)
	}
	return out
}

// firstCell is the first cell of a Markdown table row, or "" for other lines.
func firstCell(line string) string {
	if !strings.HasPrefix(line, "|") {
		return ""
	}
	cells := strings.Split(line, "|")
	if len(cells) < 3 {
		return ""
	}
	return cells[1]
}

// isTableSeparator reports the |---|---| row under a table's header.
func isTableSeparator(cell string) bool {
	return strings.Trim(cell, "-: ") == ""
}

// documentedCommands maps every command path the document has a heading for to
// the set of flags its section documents.
func documentedCommands(doc string) map[string]map[string]bool {
	out := map[string]map[string]bool{}
	cur := ""
	for _, line := range proseLines(doc) {
		if m := docHeading.FindStringSubmatch(line); m != nil {
			cur = m[1]
			if out[cur] == nil {
				out[cur] = map[string]bool{}
			}
			continue
		}
		if strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "### ") {
			// A heading that is not a vsno command (Global flags, Contents,
			// Shell completion, a table of settings) ends the section.
			cur = ""
			continue
		}
		if cur == "" {
			continue
		}
		if cell := firstCell(line); cell != "" && !isTableSeparator(cell) {
			for _, m := range longFlag.FindAllStringSubmatch(cell, -1) {
				out[cur][m[1]] = true
			}
		}
	}
	return out
}

// mentionedCommands is every command path some inline code span names. A span
// such as "config get <key>" or "vsno cache add" names the command; the
// argument placeholders after it are dropped.
func mentionedCommands(doc string) map[string]bool {
	out := map[string]bool{}
	for _, line := range proseLines(doc) {
		for _, m := range docCodeSpan.FindAllStringSubmatch(line, -1) {
			var path []string
			for _, w := range strings.Fields(m[1]) {
				if strings.HasPrefix(w, "-") || strings.HasPrefix(w, "<") || strings.HasPrefix(w, "[") {
					break
				}
				path = append(path, w)
			}
			if len(path) == 0 {
				continue
			}
			if path[0] == "vsno" {
				path = path[1:]
				if len(path) == 0 {
					continue
				}
			}
			out[strings.Join(path, " ")] = true
		}
	}
	return out
}

// walkCommands visits every command in the tree except cobra's own help and
// completion plumbing, which vsno does not document.
func walkCommands(root *cobra.Command, fn func(*cobra.Command)) {
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c.Hidden {
			return
		}
		path := strings.TrimPrefix(c.CommandPath(), root.Name()+" ")
		switch {
		case path == "help", path == "completion",
			strings.HasPrefix(path, "completion "),
			strings.HasPrefix(path, "__complete"):
			return
		}
		fn(c)
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	for _, c := range root.Commands() {
		walk(c)
	}
}

// localFlags is a command's own non-persistent flags, which are the ones a
// section documents. The global flags are documented once, under "Global
// flags", so they are not compared per command. A deprecated flag is hidden
// from --help, so it is prose in the document, not a row.
func localFlags(c *cobra.Command) map[string]bool {
	out := map[string]bool{}
	c.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
		if f.Name == "help" || f.Deprecated != "" {
			return
		}
		out[f.Name] = true
	})
	return out
}

// TestCommandsDocumented is the one-way check: everything the document has a
// section for exists in the tree, with exactly the flags it documents.
func TestCommandsDocumented(t *testing.T) {
	doc := readDocsCommands(t)
	docs := documentedCommands(doc)
	if len(docs) == 0 {
		t.Fatalf("no `vsno <command>` headings parsed from %s", docsCommandsPath)
	}
	for path, docFlags := range docs {
		cmd := findCommand(rootCmd, path)
		if cmd == nil {
			t.Errorf("docs/commands.md documents `vsno %s`, which is not a command", path)
			continue
		}
		if cmd.Hidden {
			t.Errorf("docs/commands.md documents `vsno %s`, which is hidden", path)
		}
		got := localFlags(cmd)
		for f := range docFlags {
			if !got[f] {
				t.Errorf("`vsno %s` documents --%s, which the command does not have", path, f)
			}
		}
		for f := range got {
			if !docFlags[f] {
				t.Errorf("`vsno %s` has --%s, which docs/commands.md does not document", path, f)
			}
		}
	}
}

// TestCommandsAllMentioned is the other direction: a command added to the tree
// must be mentioned in the document, so it cannot ship undocumented. A command
// with no section must have no local flags of its own, or its flags have
// nowhere to be written.
func TestCommandsAllMentioned(t *testing.T) {
	doc := readDocsCommands(t)
	docs := documentedCommands(doc)
	mentioned := mentionedCommands(doc)
	walkCommands(rootCmd, func(c *cobra.Command) {
		path := strings.TrimPrefix(c.CommandPath(), rootCmd.Name()+" ")
		if !mentioned[path] {
			t.Errorf("`vsno %s` is not mentioned in docs/commands.md", path)
		}
		if docs[path] == nil {
			if flags := localFlags(c); len(flags) > 0 {
				names := make([]string, 0, len(flags))
				for f := range flags {
					names = append(names, "--"+f)
				}
				sort.Strings(names)
				t.Errorf("`vsno %s` has flags %s but no section in docs/commands.md", path, strings.Join(names, ", "))
			}
		}
	})
}

// findCommand resolves "seed create" under root.
func findCommand(root *cobra.Command, path string) *cobra.Command {
	cur := root
	for _, part := range strings.Fields(path) {
		var next *cobra.Command
		for _, c := range cur.Commands() {
			if c.Name() == part || slices.Contains(c.Aliases, part) {
				next = c
				break
			}
		}
		if next == nil {
			return nil
		}
		cur = next
	}
	return cur
}
