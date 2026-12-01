package cmd

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/sebrandon1/vsno/lib/doctor"
	"github.com/sebrandon1/vsno/lib/kube"
	"github.com/sebrandon1/vsno/lib/report"
	"github.com/sebrandon1/vsno/lib/units"
	"github.com/spf13/cobra"
)

var rpMarkdown bool

var reportCmd = &cobra.Command{
	Use:   "report",
	Short: "Write everything a bug report or a demo needs, in one document",
	Long: `report reads the environment once and writes it as one JSON document: the
status, the vSNOs, the release cache, the seed images, the builder's
leftovers and what vsno doctor finds, plus a warnings list for whatever could
not be read.

It is JSON unless --markdown asks for prose and tables. Nothing it writes
carries credentials: registry logins, S3 keys and the pull secret are named,
never quoted.

  vsno report > vsno-report.json
  vsno report --markdown > vsno-report.md`,
	Args: cobra.NoArgs,
	RunE: runReport,
}

func init() {
	reportCmd.Flags().BoolVar(&rpMarkdown, "markdown", false, "write Markdown tables instead of JSON")
	rootCmd.AddCommand(reportCmd)
}

func runReport(cmd *cobra.Command, _ []string) error {
	// report has no table view; the global -o's default is table, so only an
	// explicit -o table is a mistake worth naming.
	if fl := cmd.Flags().Lookup("output"); fl != nil && fl.Changed && outputFormat != formatJSON {
		return fmt.Errorf("report writes JSON; use --markdown for Markdown, or -o json")
	}
	c, err := kube.New(kubeconfig, kubeContext)
	if err != nil {
		return err
	}
	if err := useEnvironment(cmd.Context(), c.Kube); err != nil {
		return err
	}
	env, err := guestEnv(cmd.Context(), c, 0)
	if err != nil {
		return err
	}
	rep, err := report.Collect(cmd.Context(), report.Env{Env: env, Config: c.Config}, namespace)
	if err != nil {
		return err
	}
	w := cmd.OutOrStdout()
	if rpMarkdown {
		return renderReportMarkdown(w, rep, time.Now())
	}
	return writeJSON(w, rep)
}

// renderReportMarkdown writes the report as headings and tables, for pasting
// into an issue.
func renderReportMarkdown(w io.Writer, rep *report.Report, now time.Time) error {
	fmt.Fprintf(w, "# vsno report: %s\n\n", rep.Namespace)
	if rep.Status != nil {
		fmt.Fprintf(w, "- healthy: %v\n", rep.Status.Healthy())
		if rep.Status.Next != "" {
			fmt.Fprintf(w, "- next: %s\n", rep.Status.Next)
		}
	}
	if len(rep.Warnings) > 0 {
		fmt.Fprint(w, "\n## Warnings\n\n")
		for _, warn := range rep.Warnings {
			fmt.Fprintf(w, "- %s\n", warn)
		}
	}
	renderDiagnosis(w, rep.Findings)
	if len(rep.VSNOs) > 0 {
		fmt.Fprint(w, "\n## vSNOs\n\n| NAME | STATE | VERSION | AGE |\n|---|---|---|---|\n")
		for _, g := range rep.VSNOs {
			fmt.Fprintf(w, "| %s | %s | %s | %s |\n", g.Name, g.State, orDash(g.ShownVersion()), ageSince(now, g.Created))
		}
	}
	if rep.Cache != nil && len(rep.Cache.Entries) > 0 {
		fmt.Fprint(w, "\n## Release cache\n\n| VERSION | STATE | SIZE |\n|---|---|---|\n")
		for _, e := range rep.Cache.Entries {
			fmt.Fprintf(w, "| %s | %s | %s |\n", orDash(e.Version), e.State, units.Bytes(e.SizeBytes))
		}
		fmt.Fprintf(w, "\nregistry volume: %s of %s used\n", units.Bytes(rep.Cache.Used), units.Bytes(rep.Cache.Total))
	}
	if len(rep.Seeds) > 0 {
		fmt.Fprint(w, "\n## Seed images\n\n| IMAGE | VERSION | SIZE |\n|---|---|---|\n")
		for _, s := range rep.Seeds {
			fmt.Fprintf(w, "| %s | %s | %s |\n", s.Ref, orDash(s.Version), units.Bytes(s.SizeBytes))
		}
	}
	return nil
}

// renderDiagnosis writes doctor's findings as one table, naming the command or
// hint that clears each. A healthy environment gets no section.
func renderDiagnosis(w io.Writer, findings []doctor.Finding) {
	if len(findings) == 0 {
		return
	}
	fmt.Fprint(w, "\n## Diagnosis\n\n| STATUS | VSNO | DETAIL | FIX |\n|---|---|---|---|\n")
	for _, f := range findings {
		who := f.VSNo
		if who == "" {
			who = "environment"
		}
		fix := f.Fix
		if fix == "" {
			fix = f.Hint
		}
		fmt.Fprintf(w, "| %s | %s | %s | %s |\n", f.Status, mdCell(who), mdCell(f.Detail), mdCell(fix))
	}
}

// mdCell keeps a value inside one Markdown table cell: a pipe would end the
// cell, and a newline would end the row.
func mdCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	return strings.Join(strings.Fields(s), " ")
}
