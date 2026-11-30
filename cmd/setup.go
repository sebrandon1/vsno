package cmd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/sebrandon1/go-toolbox/cliout"
	"github.com/sebrandon1/vsno/lib/apply"
	"github.com/sebrandon1/vsno/lib/cluster"
	"github.com/sebrandon1/vsno/lib/kube"
	"github.com/sebrandon1/vsno/lib/manifests"
	"github.com/sebrandon1/vsno/lib/precheck"
	"github.com/sebrandon1/vsno/lib/setup"
	"github.com/sebrandon1/vsno/lib/teardown"
	"github.com/sebrandon1/vsno/lib/ui"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/client-go/discovery"
	"sigs.k8s.io/yaml"
)

var (
	suNode       string
	suDisk       string
	suConfig     string
	suYes        bool
	suForceDisk  bool
	suForce      bool
	suUpgrade    bool
	suChannels   []string
	suDryRun     bool
	suManifests  bool
	suNoProbe    bool
	suTimeout    time.Duration
	suRegSize    string
	suOvercommit int
	suKSM        bool
	// suReq and suProbeImage are the precheck settings setup evaluates with:
	// the same flags as `vsno precheck`, so a layout precheck approved is not
	// refused by setup.
	suReq        = precheck.DefaultRequirements()
	suProbeImage string
)

var setupCmd = &cobra.Command{
	Use:   "setup",
	Short: "Install what vSNOs need on the host cluster",
	Long: `setup prepares the host cluster for vSNO VMs:

  - OpenShift Virtualization and LVM Storage (reused if already installed)
  - an LVMCluster on the chosen worker's disk, unless StorageClass
    lvms-vg-vsno already serves that worker
  - the vsno namespace with DNS (dnsmasq), a builder pod, S3 (SeaweedFS) and
    a TLS registry with generated credentials

It runs precheck first. Cluster-level failures stop setup; CPU and memory
shortfalls on the node only warn. Settings come from flags, then --config (the
file 'vsno precheck --write-config' writes), then the precheck's suggestion.

Taking over a disk asks you to type the node name, unless --yes. Just before
applying the LVMCluster it re-probes the disk and refuses one it cannot prove
is blank -- no partitions, filesystem, signature, holder or mount, and zeros in
its first MiB and last 4 KiB -- because LVMS erases it. A raw block volume such
as a Ceph OSD is refused. --force-disk overrides that; --yes does not. A dry run
or --no-probe skips the re-check. Reruns reuse generated credentials and report
"unchanged" for objects that didn't change.

Before the operator steps, setup lists the operators it manages (OpenShift
Virtualization and LVM Storage) that OLM can update: a newer CSV in the
channel, a Manual Subscription waiting for approval, or a channel older than
this OCP version's. For each it asks "Upgrade <operator> from <installed> to
<available>?"; --upgrade-operators says yes to all, while --yes only approves
the disk. Upgrading OpenShift Virtualization restarts it, so the running VMs it
would affect are named first. Without a terminal, setup warns and keeps the
installed version. A rerun reports the operators as reused.

setup asks before taking over an existing namespace it didn't create (no
app.kubernetes.io/managed-by=vsno label and no vsno-state ConfigMap), because it
would overwrite objects there; --force takes it over without asking. A
namespace that holds vSNOs isn't even asked about: setup would fight the VMs in
it, so only --force takes it over.

--dry-run lists what setup would do and changes nothing: each step, and each
object it would create, reapply (vsno applied it before) or take over (it
exists but vsno didn't create it, so setup would overwrite it). Add
--manifests to also print the manifests, with Secret values redacted.`,
	Args: cobra.NoArgs,
	RunE: runSetup,
}

func init() {
	f := setupCmd.Flags()
	f.StringVar(&suNode, "node", "", "worker that will run the VMs (default: precheck's suggestion)")
	f.StringVar(&suDisk, "device", "", "disk for LVMS, a /dev/disk/by-id path (default: precheck's suggestion)")
	// --disk meant a device here and a size on create; one of them had to move.
	// The old name keeps working, and warns, for a release.
	f.StringVar(&suDisk, "disk", "", "deprecated: use --device")
	_ = f.MarkDeprecated("disk", "use --device")
	f.StringVar(&suConfig, "config", "", "settings file written by 'vsno precheck --write-config'")
	f.BoolVar(&suYes, "yes", false, "approve taking over the LVMS disk without asking (does not skip the blank-disk check)")
	f.BoolVar(&suForceDisk, "force-disk", false, "erase a disk the probe cannot prove is blank (it has data, signatures, holders or a mount)")
	f.BoolVar(&suForce, "force", false, "take over an existing namespace vsno didn't create without asking, overwriting objects in it")
	f.BoolVar(&suUpgrade, "upgrade-operators", false, "upgrade operators that have an update available without asking")
	f.StringArrayVar(&suChannels, "operator-channel", nil, "move an operator to a channel without asking, as <cnv|lvms>=<channel>; repeatable")
	f.BoolVar(&suDryRun, "dry-run", false, "list what setup would do and change nothing")
	f.BoolVar(&suManifests, "manifests", false, "with --dry-run, also print the manifests (Secret values redacted); implies --dry-run")
	f.BoolVar(&suNoProbe, "no-probe", false, "skip the precheck hardware probe (then --node is required)")
	f.IntVar(&suReq.VMs, "vms", suReq.VMs, "VMs that must run at the same time (seed + target)")
	f.IntVar(&suReq.VMCores, "vm-cores", suReq.VMCores, "vCPUs per VM")
	f.Int64Var(&suReq.VMMemGiB, "vm-memory", suReq.VMMemGiB, "guest memory per VM, GiB")
	f.StringVar(&suProbeImage, "probe-image", precheck.DefaultProbeImage, "image for the probe pod (needs bash + chroot)")
	f.DurationVar(&suTimeout, "timeout", 20*time.Minute, "how long to wait for each component")
	f.IntVar(&suOvercommit, "memory-overcommit", 0, "OpenShift Virtualization's memory overcommit in percent, e.g. 150, to fit more vSNOs (changes every VM on the cluster; asks unless --yes)")
	f.BoolVar(&suKSM, "ksm", false, "turn on kernel samepage merging for the vSNO node (changes OpenShift Virtualization; asks unless --yes)")
	f.StringVar(&suRegSize, "registry-size", manifests.DefaultRegistrySize,
		"size of the in-cluster registry's volume, which holds mirrored releases (it only grows)")
	_ = setupCmd.RegisterFlagCompletionFunc("node", completeNodes)
	rootCmd.AddCommand(setupCmd)
}

// checkOvercommit accepts --memory-overcommit: 0 (leave it) or 100 to 1000.
func checkOvercommit(pct int) error {
	if pct != 0 && (pct < 100 || pct > 1000) {
		return fmt.Errorf("--memory-overcommit takes a percentage from 100 to 1000, not %d", pct)
	}
	return nil
}

func runSetup(cmd *cobra.Command, _ []string) error {
	if suManifests {
		suDryRun = true
	}
	settings, err := setupSettings()
	if err != nil {
		return err
	}
	if err := checkOvercommit(suOvercommit); err != nil {
		return err
	}
	if _, err := resource.ParseQuantity(suRegSize); err != nil {
		return fmt.Errorf("invalid --registry-size %q: %w", suRegSize, err)
	}
	channels, err := operatorChannels(suChannels)
	if err != nil {
		return err
	}
	c, err := kube.New(kubeconfig, kubeContext)
	if err != nil {
		return err
	}
	// As every other command does: without -n, work in the environment that is
	// already here rather than making a second one beside it.
	if err := useEnvironment(cmd.Context(), c.Kube); err != nil {
		return err
	}
	env, err := setupEnv(cmd, c, !suNoProbe, suTimeout, suReq, suProbeImage)
	if err != nil {
		return err
	}
	if outputFormat != formatJSON {
		fmt.Fprint(cmd.ErrOrStderr(), envNote(cmd.Context(), c.Kube, namespace))
		fmt.Fprintf(cmd.ErrOrStderr(), "Setting up %s in %s (context %q)...\n\n", namespace, c.Config.Host, c.Context)
	}
	res, err := setup.Run(cmd.Context(), env, setup.Options{
		Namespace: namespace, Settings: settings, Yes: suYes, ForceDisk: suForceDisk, Force: suForce,
		UpgradeOperators: suUpgrade, Channels: channels, DryRun: suDryRun, Images: manifests.DefaultImages(),
		RegistrySize: suRegSize, MemoryOvercommit: suOvercommit, KSM: suKSM,
	})
	if outputFormat != formatJSON {
		fmt.Fprintln(cmd.ErrOrStderr())
	}
	if rerr := renderSetup(cmd.OutOrStdout(), res, suDryRun, palette(cmd.OutOrStdout())); rerr != nil && err == nil {
		err = rerr
	}
	return err
}

// setupEnv wires setup to the cluster: server-side apply, a precheck (with
// the hardware probe when probe is true) that evaluates req, confirmation on
// the terminal, and progress on stderr.
func setupEnv(cmd *cobra.Command, c *kube.Clients, probe bool, timeout time.Duration, req precheck.Requirements, probeImage string) (setup.Env, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(c.Config)
	if err != nil {
		return setup.Env{}, err
	}
	progress := precheckProgress{newProgress()}
	var prober precheck.Prober
	if probe {
		prober = &precheck.PodProber{Kube: c.Kube, Image: probeImage, Timeout: 3 * time.Minute}
	}
	env := setup.Env{
		Kube: c.Kube, Dyn: c.Dyn, Applier: apply.NewSSA(dc, c.Dyn),
		Precheck: setupPrecheck(c, progress, prober, req),
		Confirm:  confirmOnTerminal(os.Stdin, cmd.ErrOrStderr()),
		Progress: progress,
		Timeout:  timeout,
	}
	if prober != nil {
		env.VerifyDisk = func(ctx context.Context, node, disk string) (precheck.Disk, error) {
			return precheck.VerifyDisk(ctx, prober, node, disk)
		}
	}
	return env, nil
}

// setupPrecheck is the precheck setup runs: one pass over the environment with
// the requirements the command was given, limited to node when it is set.
func setupPrecheck(c *kube.Clients, progress precheck.Progress, prober precheck.Prober, req precheck.Requirements) func(ctx context.Context, node string) *precheck.Report {
	return func(ctx context.Context, node string) *precheck.Report {
		pe := &precheck.Env{Kube: c.Kube, Dyn: c.Dyn, Namespace: namespace, Progress: progress, Prober: prober}
		return precheck.Run(ctx, pe, req, precheck.Options{Node: node})
	}
}

// setupSettings reads --config and applies --node/--disk over it.
func setupSettings() (precheck.Suggested, error) {
	var s precheck.Suggested
	if suConfig != "" {
		b, err := os.ReadFile(suConfig) // #nosec G304 -- the user names the file with --config
		if err != nil {
			return s, err
		}
		if err := yaml.UnmarshalStrict(b, &s); err != nil {
			return s, fmt.Errorf("parsing %s: %w", suConfig, err)
		}
	}
	if suNode != "" && suNode != s.Node {
		s.Node, s.Disk, s.DiskSizeGB = suNode, "", 0 // the config's disk belongs to its node
	}
	if suDisk != "" {
		s.Disk = suDisk
	}
	return s, nil
}

// operatorChannels parses --operator-channel values into operator key → channel.
func operatorChannels(vals []string) (map[string]string, error) {
	m := make(map[string]string, len(vals))
	for _, v := range vals {
		op, ch, ok := strings.Cut(v, "=")
		if !ok || ch == "" || (op != cluster.CNV.Key && op != cluster.LVMS.Key) {
			return nil, fmt.Errorf("--operator-channel wants <cnv|lvms>=<channel>, got %q", v)
		}
		m[op] = ch
	}
	return m, nil
}

// confirmOnTerminal asks on w and reads the answer from in. It never approves
// when in is not a terminal, so scripts must pass --yes.
func confirmOnTerminal(in *os.File, w io.Writer) func(question, answer string) bool {
	return func(question, answer string) bool {
		if !term.IsTerminal(int(in.Fd())) { // #nosec G115 -- fd fits in int
			fmt.Fprintln(w, question+": no terminal to ask on")
			return false
		}
		return confirm(in, w, question, answer)
	}
}

// confirm asks question and approves when the answer is one answer allows.
// answer is "|"-separated: the first is the one asked for, the rest are what the
// prompt used before it changed, so a script written against the old prompt
// keeps working.
func confirm(in io.Reader, w io.Writer, question, answer string) bool {
	wanted := strings.Split(answer, "|")
	fmt.Fprintf(w, "%s [%s]: ", question, wanted[0])
	line, _ := bufio.NewReader(in).ReadString('\n')
	return slices.Contains(wanted, strings.TrimSpace(line))
}

// stepIcon marks a setup or teardown step: = left alone (reused, kept,
// already gone), ✓ done (applied, deleted), ~ planned.
func stepIcon(pal ui.Palette, outcome string) string {
	switch outcome {
	case string(setup.Reused), string(teardown.Kept), string(teardown.Gone):
		return pal.Dim("=")
	case string(setup.Applied), string(setup.Upgraded), string(teardown.Deleted):
		return pal.Green("✓")
	default:
		return pal.Yellow("~")
	}
}

// renderSteps prints the step table of setup or teardown.
func renderSteps(w io.Writer, pal ui.Palette, rows [][3]string) {
	var t ui.Table
	for _, r := range rows {
		t.Row(stepIcon(pal, r[1]), r[0], r[1], r[2])
	}
	t.Write(w)
}

// renderSetup prints the setup report, or the dry-run manifests.
func renderSetup(w io.Writer, res *setup.Result, dryRun bool, pal ui.Palette) error {
	if res == nil {
		return nil
	}
	if outputFormat == formatJSON {
		return cliout.PrintJSON(w, res)
	}
	if dryRun && suManifests {
		for _, o := range res.Objects {
			b, err := yaml.Marshal(o.Object)
			if err != nil {
				return err
			}
			fmt.Fprintf(w, "---\n%s", b)
		}
		fmt.Fprintln(w)
	}
	for _, warn := range res.Warnings {
		fmt.Fprintf(w, "%s %s\n", pal.Icon("!"), warn)
	}
	rows := make([][3]string, 0, len(res.Steps))
	for _, s := range res.Steps {
		rows = append(rows, [3]string{s.Name, string(s.Outcome), s.Detail})
	}
	renderSteps(w, pal, rows)
	if len(res.Steps) == 0 {
		return nil
	}
	if dryRun {
		renderPlan(w, res, pal)
		return nil
	}
	ch := res.Changes
	fmt.Fprintf(w, "\nnode %s, %d object(s): %d created, %d updated, %d unchanged\n", res.Settings.Node, len(ch),
		apply.Count(ch, apply.Created), apply.Count(ch, apply.Updated), apply.Count(ch, apply.Unchanged))
	if res.Registry != "" {
		fmt.Fprintf(w, "registry %s (credentials in secret %s/registry-auth, CA in %s/registry-ca)\n", res.Registry, res.Namespace, res.Namespace)
	}
	return nil
}

// renderPlan lists each object a dry run would apply and what would happen
// to it, and warns about objects setup would take over.
func renderPlan(w io.Writer, res *setup.Result, pal ui.Palette) {
	renderObjects(w, res.Changes, pal)
	fmt.Fprintf(w, "\nnode %s, %d object(s): %s. Dry run: nothing was changed.\n", res.Settings.Node, len(res.Changes), setup.PlanDetail(res.Changes))
	if n := apply.Count(res.Changes, apply.TakeOver); n > 0 {
		fmt.Fprintf(w, "%s %s\n", pal.Icon("!"), pal.Yellow(fmt.Sprintf(
			"%d object(s) exist but were not created by vsno; setup would overwrite them. To keep them, use another namespace (-n).", n)))
	}
}

// renderObjects lists objects with what setup or teardown does to them.
func renderObjects(w io.Writer, changes []apply.Change, pal ui.Palette) {
	fmt.Fprintf(w, "\n%s\n", pal.Bold("Objects"))
	var t ui.Table
	for _, c := range changes {
		name := c.Name
		if c.Namespace != "" {
			name = c.Namespace + "/" + c.Name
		}
		t.Row("  "+planAction(pal, c.Action), c.Kind, name)
	}
	t.Write(w)
}

// planAction colors an object's action: create and deleted green, delete
// red, take over yellow, reapply and absent dim.
func planAction(pal ui.Palette, a apply.Action) string {
	switch a {
	case apply.Create, apply.Removed:
		return pal.Green(string(a))
	case apply.Delete:
		return pal.Red(string(a))
	case apply.TakeOver:
		return pal.Yellow(string(a))
	default:
		return pal.Dim(string(a))
	}
}
