package cmd

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/sebrandon1/vsno/lib/cache"
	"github.com/sebrandon1/vsno/lib/ibu"
	"github.com/sebrandon1/vsno/lib/kube"
	"github.com/sebrandon1/vsno/lib/manifests"
	"github.com/sebrandon1/vsno/lib/precheck"
	"github.com/sebrandon1/vsno/lib/run"
	"github.com/sebrandon1/vsno/lib/seed"
	"github.com/sebrandon1/vsno/lib/setup"
	"github.com/sebrandon1/vsno/lib/ui"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"sigs.k8s.io/yaml"
)

var (
	rnFile    string
	rnTimeout time.Duration
	rnOpts    run.Options
)

var runCmd = &cobra.Command{
	Use:   "run",
	Short: "Do a whole Image Based Upgrade from only a kubeconfig",
	Long: `run does an Image Based Upgrade end to end:
  1. setup: OpenShift Virtualization, storage and the environment, as vsno setup
  2. vsnos: a seed and a target vSNO, both started before waiting for either
  3. seed: a seed image made from the seed vSNO (stopped afterwards)
  4. upgrade: the target upgraded with it, as vsno upgrade

By default the seed is the newest stable release of the host's OpenShift minor
and the target the one before it; --seed-version and --target-version take
anything vsno create does. --seed-image upgrades to an existing seed image
instead of making one. The plan is shown and confirmed first, unless --yes.

Each stage reuses what's there: a vSNO at the right version, the seed image
made earlier, an upgrade part way. So when a run stops, running it again
carries on. Stages are recorded in the environment's state (vsno status);
--restart runs all of them again, which is what a repeat test wants when the
same target is upgraded, rolled back, and upgraded again.

-f vsno.yaml takes the same settings as the flags, by their JSON names
(targetVersion, seedName, lca: {ref: ...}); flags override the file.`,
	Args: cobra.NoArgs,
	RunE: runRun,
}

func init() {
	f := runCmd.Flags()
	f.StringVarP(&rnFile, "file", "f", "", "settings file (YAML) with the same settings as the flags")
	f.StringVar(&rnOpts.TargetVersion, "target-version", "", "the target's OpenShift version (default: the release before the seed's)")
	f.StringVar(&rnOpts.SeedVersion, "seed-version", "", "the seed's OpenShift version (default: the newest stable release of the host's minor)")
	f.StringVar(&rnOpts.TargetName, "target-name", "", "the target vSNO's name (default target)")
	f.StringVar(&rnOpts.SeedName, "seed-name", "", "the seed vSNO's name (default seed)")
	f.StringVar(&rnOpts.SeedImage, "seed-image", "", "upgrade to this existing seed image instead of making one")
	f.StringVar(&rnOpts.SeedRepo, "seed-repo", "", "push the seed image to <repo>:<version> instead of the environment's registry")
	f.StringVar(&rnOpts.Node, "node", "", "worker for the vSNOs (default: setup's)")
	f.StringVar(&rnOpts.Disk, "device", "", "disk for LVM Storage on the node, as vsno setup --device (default: precheck's pick)")
	// As in setup: --disk here is a device, and a size on create.
	f.StringVar(&rnOpts.Disk, "disk", "", "deprecated: use --device")
	_ = f.MarkDeprecated("disk", "use --device")
	f.IntVar(&rnOpts.Cores, "cores", 0, "vCPUs per vSNO (default as vsno create)")
	f.Int64Var(&rnOpts.MemoryGiB, "memory", 0, "GiB of memory per vSNO (default as vsno create)")
	f.BoolVar(&rnOpts.Finalize, "finalize", false, "finalize the upgrade afterwards")
	f.BoolVar(&rnOpts.Rollback, "rollback", false, "roll the upgrade back afterwards")
	f.BoolVar(&rnOpts.Delete, "delete", false, "delete both vSNOs afterwards")
	f.BoolVar(&rnOpts.Restart, "restart", false, "run every stage again instead of skipping the ones an earlier run of this plan finished")
	f.BoolVar(&rnOpts.Yes, "yes", false, "run the plan without asking (for CI)")
	f.BoolVar(&rnOpts.ForceDisk, "force-disk", false, "erase a disk the probe cannot prove is blank (as vsno setup --force-disk)")
	f.DurationVar(&rnTimeout, "timeout", 20*time.Minute, "how long the setup stage may take")
	addRunLCAFlags(f)
	_ = runCmd.RegisterFlagCompletionFunc("node", completeNodes)
	rootCmd.AddCommand(runCmd)
}

// addRunLCAFlags binds the --lca-* flags to the run's LCA source.
func addRunLCAFlags(f *pflag.FlagSet) {
	f.StringVar(&rnOpts.LCA.Ref, "lca-ref", "", "build LCA from this ref and use it on both vSNOs (see vsno prepare)")
	f.StringVar(&rnOpts.LCA.Repo, "lca-repo", "", "the git repository --lca-ref is in")
	f.StringVar(&rnOpts.LCA.Image, "lca-image", "", "use this prebuilt LCA image on both vSNOs")
}

// runOptions are the settings file's, with the flags given on top.
// runFileAliases are the spellings people write for a setting whose JSON name
// differs from its flag: --memory is memoryGiB, and --device is disk.
var runFileAliases = map[string]string{"memory": "memoryGiB", "device": "disk"}

// decodeRunFile reads -f's file into o: aliases are applied first, then the
// keys are checked against the struct's own JSON names, so an unknown one is
// refused with the name to use rather than sigs.k8s.io/yaml's bare "unknown
// field".
func decodeRunFile(path string, b []byte, o *run.Options) error {
	var m map[string]any
	if err := yaml.Unmarshal(b, &m); err != nil {
		return fmt.Errorf("parsing %s: %w", path, err)
	}
	for from, to := range runFileAliases {
		v, ok := m[from]
		if !ok {
			continue
		}
		if _, taken := m[to]; !taken {
			m[to] = v
		}
		delete(m, from)
	}
	keys := runFileKeys()
	for _, k := range slices.Sorted(maps.Keys(m)) {
		if !slices.Contains(keys, k) {
			msg := fmt.Sprintf("%q is not a setting in %s", k, path)
			if near := closestKey(k, keys); near != "" {
				msg += fmt.Sprintf("; did you mean %q?", near)
			}
			return fmt.Errorf("%s (the settings are %s)", msg, strings.Join(keys, ", "))
		}
	}
	clean, err := yaml.Marshal(m)
	if err != nil {
		return fmt.Errorf("parsing %s: %w", path, err)
	}
	if err := yaml.UnmarshalStrict(clean, o); err != nil {
		return fmt.Errorf("parsing %s: %w", path, err)
	}
	return nil
}

// runFileKeys is the file's settings, from the struct's JSON names, so the list
// cannot drift from what is decoded.
func runFileKeys() []string {
	t := reflect.TypeOf(run.Options{})
	out := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// closestKey is the known key sharing the longest prefix with k, if any shares
// a plausible one.
func closestKey(k string, keys []string) string {
	best, bestN := "", 0
	for _, want := range keys {
		n := 0
		for n < len(k) && n < len(want) && strings.EqualFold(k[n:n+1], want[n:n+1]) {
			n++
		}
		if n > bestN {
			best, bestN = want, n
		}
	}
	if bestN < 3 {
		return ""
	}
	return best
}

func runOptions(cmd *cobra.Command) (run.Options, error) {
	var o run.Options
	if rnFile != "" {
		b, err := os.ReadFile(rnFile) // #nosec G304 -- the user names the file with -f
		if err != nil {
			return o, err
		}
		if err := decodeRunFile(rnFile, b, &o); err != nil {
			return o, err
		}
	}
	f := rnOpts
	over := map[string]func(){
		"target-version": func() { o.TargetVersion = f.TargetVersion },
		"seed-version":   func() { o.SeedVersion = f.SeedVersion },
		"target-name":    func() { o.TargetName = f.TargetName },
		"seed-name":      func() { o.SeedName = f.SeedName },
		"seed-image":     func() { o.SeedImage = f.SeedImage },
		"seed-repo":      func() { o.SeedRepo = f.SeedRepo },
		"node":           func() { o.Node = f.Node },
		"device":         func() { o.Disk = f.Disk },
		"cores":          func() { o.Cores = f.Cores },
		"memory":         func() { o.MemoryGiB = f.MemoryGiB },
		"finalize":       func() { o.Finalize = f.Finalize },
		"rollback":       func() { o.Rollback = f.Rollback },
		"delete":         func() { o.Delete = f.Delete },
		"restart":        func() { o.Restart = f.Restart },
		"yes":            func() { o.Yes = f.Yes },
		"lca-ref":        func() { o.LCA.Ref = f.LCA.Ref },
		"lca-repo":       func() { o.LCA.Repo = f.LCA.Repo },
		"lca-image":      func() { o.LCA.Image = f.LCA.Image },
	}
	flags := cmd.Flags()
	flags.Visit(func(fl *pflag.Flag) {
		name := fl.Name
		if name == "disk" {
			name = "device" // the old name for --device, and it still wins
		}
		if fn, ok := over[name]; ok {
			fn()
		}
	})
	if o.Namespace == "" || flags.Changed("namespace") {
		o.Namespace = namespace
	}
	return o, nil
}

func runRun(cmd *cobra.Command, _ []string) error {
	o, err := runOptions(cmd)
	if err != nil {
		return err
	}
	c, err := kube.New(kubeconfig, kubeContext)
	if err != nil {
		return err
	}
	ge, err := guestEnvFor(c, o.Namespace, 0)
	if err != nil {
		return err
	}
	se, err := setupEnv(cmd, c, true, rnTimeout, precheck.DefaultRequirements(), precheck.DefaultProbeImage)
	if err != nil {
		return err
	}
	resolver, err := archResolver(cmd.Context(), c)
	if err != nil {
		return err
	}
	env := run.Env{
		Env: seed.Env{Env: ge},
		Setup: func(ctx context.Context) error {
			_, err := setup.Run(ctx, se, setup.Options{Namespace: o.Namespace, Settings: precheck.Suggested{Node: o.Node, Disk: o.Disk},
				Yes: o.Yes, ForceDisk: o.ForceDisk, Images: manifests.DefaultImages()})
			return err
		},
		Stable: resolver.Stable,
		// A version given as a pullspec — a release its channel has not
		// published yet — is read from the image, so the plan can compare it
		// with the other version and name it.
		Version: func(ctx context.Context, image string) (string, error) {
			return cache.Version(ctx, cache.Env{Kube: c.Kube, Builder: ge.Builder}, image)
		},
		Confirm: confirmOnTerminal(os.Stdin, cmd.ErrOrStderr()),
	}
	res, err := run.Run(cmd.Context(), env, o)
	w, pal := cmd.OutOrStdout(), palette(cmd.OutOrStdout())
	if outputFormat == formatJSON {
		if res != nil {
			if jerr := writeJSON(w, res); jerr != nil && err == nil {
				err = jerr
			}
		}
		return err
	}
	if res != nil {
		renderRun(w, res, pal)
		if err == nil && len(res.Timings) == 0 {
			fmt.Fprintf(w, "\n%s\n", pal.Dim("every stage is recorded done for this plan; pass --restart to run it again"))
		}
	}
	return err
}

// renderRun prints the stages' timings and the upgrade's report.
func renderRun(w io.Writer, res *run.Result, pal ui.Palette) {
	fmt.Fprintf(w, "\n%s\n", pal.Bold("Run"))
	var t ui.Table
	for _, s := range res.Plan.Stages {
		took, ok := res.Timings[s]
		icon := pal.Green("✓")
		switch {
		case !ok:
			icon, took = pal.Dim("="), "not run"
		case s == res.Failed:
			icon, took = pal.Red("✗"), took+" failed"
		case slices.Contains(res.Plan.Done, s):
			took += pal.Dim(" (resumed)")
		}
		t.Row("  "+icon, string(s), took)
	}
	t.Write(w)
	if res.Upgrade != nil {
		renderUpgrade(w, res.Upgrade, ibu.UpgradeOptions{Seed: res.Plan.SeedImage}, pal)
	}
}
