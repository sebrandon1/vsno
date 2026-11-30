package precheck

import (
	"context"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/sebrandon1/vsno/lib/cluster"
	"github.com/sebrandon1/vsno/lib/release"
	"github.com/sebrandon1/vsno/lib/state"
	authv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// GVRs of the OpenShift / operator resources precheck reads.
var (
	GVRClusterVersion = schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "clusterversions"}
	GVRNetwork        = schema.GroupVersionResource{Group: "config.openshift.io", Version: "v1", Resource: "networks"}
	GVRLVMCluster     = schema.GroupVersionResource{Group: "lvm.topolvm.io", Version: "v1alpha1", Resource: "lvmclusters"}
)

const (
	cnvNS      = "openshift-cnv"
	storageNS  = "openshift-storage"
	ztpAgentNS = "open-cluster-management-agent"
	vsnoSC     = "lvms-vg-vsno"
)

// Prober collects NodeHardware from nodes. The real implementation runs a
// short-lived privileged pod per node; tests use fixtures.
// onDone, if non-nil, is called as each node finishes (from any goroutine).
type Prober interface {
	Probe(ctx context.Context, nodes []string, onDone func(node string, err error)) (map[string]NodeHardware, map[string]error)
}

// Env is everything the checks need.
type Env struct {
	Kube      kubernetes.Interface
	Dyn       dynamic.Interface
	Prober    Prober // nil skips the hardware probe
	Namespace string // vsno namespace, used to detect an existing environment
	AuthFiles []string
	Progress  Progress // nil = silent
}

func (e *Env) progress() Progress {
	if e.Progress == nil {
		return noopProgress{}
	}
	return e.Progress
}

func (e *Env) checkClusterAdmin(ctx context.Context, r *Report) bool {
	ssar := &authv1.SelfSubjectAccessReview{Spec: authv1.SelfSubjectAccessReviewSpec{
		ResourceAttributes: &authv1.ResourceAttributes{Verb: "*", Group: "*", Resource: "*"},
	}}
	res, err := e.Kube.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, ssar, metav1.CreateOptions{})
	switch {
	case err != nil:
		r.add(Result{Check: "Cluster access", Status: Fail, Detail: err.Error(),
			Hint: "Check KUBECONFIG / --kubeconfig and that the API is reachable."})
		return false
	case !res.Status.Allowed:
		r.add(Result{Check: "Cluster access", Status: Fail, Detail: "current user is not cluster-admin",
			Hint: "vsno installs operators and runs privileged pods; log in as cluster-admin."})
		return false
	}
	r.add(Result{Check: "Cluster access", Status: Pass, Detail: "cluster-admin"})
	return true
}

// HostMinor is the host cluster's OpenShift minor ("4.22"), or "" when it can't
// be read.
func HostMinor(ctx context.Context, dyn dynamic.Interface) string {
	cv, err := dyn.Resource(GVRClusterVersion).Get(ctx, "version", metav1.GetOptions{})
	if err != nil {
		return ""
	}
	v, _, _ := unstructured.NestedString(cv.Object, "status", "desired", "version")
	return release.Minor(v)
}

func (e *Env) checkHostVersion(ctx context.Context, r *Report) {
	cv, err := e.Dyn.Resource(GVRClusterVersion).Get(ctx, "version", metav1.GetOptions{})
	if err != nil {
		r.add(Result{Check: "OpenShift version", Status: Fail, Detail: err.Error(),
			Hint: "vsno needs an OpenShift cluster (ClusterVersion 'version' not found)."})
		return
	}
	v, _, _ := unstructured.NestedString(cv.Object, "status", "desired", "version")
	r.Suggested.HostVersion = v
	r.add(Result{Check: "OpenShift version", Status: Pass, Detail: v})
}

func (e *Env) checkNetworks(ctx context.Context, r *Report, req Requirements) {
	nw, err := e.Dyn.Resource(GVRNetwork).Get(ctx, "cluster", metav1.GetOptions{})
	if err != nil {
		r.add(Result{Check: "Network overlap", Status: Warn, Detail: "cannot read network.config/cluster: " + err.Error()})
		return
	}
	var host []string
	cn, _, _ := unstructured.NestedSlice(nw.Object, "spec", "clusterNetwork")
	for _, c := range cn {
		if m, ok := c.(map[string]interface{}); ok {
			if cidr, ok := m["cidr"].(string); ok {
				host = append(host, cidr)
			}
		}
	}
	sn, _, _ := unstructured.NestedStringSlice(nw.Object, "spec", "serviceNetwork")
	host = append(host, sn...)

	guest := []string{req.GuestMachineCIDR, req.GuestClusterCIDR, req.GuestServiceCIDR}
	conflicts, err := FindCIDRConflicts(guest, host)
	switch {
	case err != nil:
		r.add(Result{Check: "Network overlap", Status: Warn, Detail: err.Error()})
	case len(conflicts) > 0:
		var parts []string
		for _, c := range conflicts {
			parts = append(parts, fmt.Sprintf("guest %s overlaps host %s", c.Guest, c.Host))
		}
		r.add(Result{Check: "Network overlap", Status: Fail, Detail: strings.Join(parts, "; "),
			Hint: "Guests must not reuse the host's pod/service ranges, or they cannot reach host Services (DNS, S3) through NAT. Pick different guest CIDRs."})
	default:
		r.add(Result{Check: "Network overlap", Status: Pass,
			Detail: fmt.Sprintf("host %s vs guest %s", strings.Join(host, ","), strings.Join(guest, ","))})
	}
}

func (e *Env) checkHostDNS(ctx context.Context, r *Report) {
	svc, err := e.Kube.CoreV1().Services("openshift-dns").Get(ctx, "dns-default", metav1.GetOptions{})
	if err != nil {
		r.add(Result{Check: "Host DNS service", Status: Warn, Detail: err.Error(),
			Hint: "dnsmasq forwards non-vSNO names to the host DNS Service; set it manually."})
		return
	}
	r.Suggested.HostDNS = svc.Spec.ClusterIP
	r.add(Result{Check: "Host DNS service", Status: Pass, Detail: "openshift-dns/dns-default " + svc.Spec.ClusterIP})
}

// pickChannel returns the channel to use for pkg, the package's default channel
// and all its channel names. With a minor version, it picks LVMS's
// stable-<minor> channel when the catalog lists it.
func pickChannel(ctx context.Context, dyn dynamic.Interface, pkg, minor string) (picked, def string, names []string, err error) {
	pm, err := dyn.Resource(cluster.GVRPackageManifest).Namespace(cluster.MarketplaceNamespace).Get(ctx, pkg, metav1.GetOptions{})
	if err != nil {
		return "", "", nil, err
	}
	def, _, _ = unstructured.NestedString(pm.Object, "status", "defaultChannel")
	chs, _, _ := unstructured.NestedSlice(pm.Object, "status", "channels")
	for _, c := range chs {
		if m, ok := c.(map[string]interface{}); ok {
			if n, ok := m["name"].(string); ok {
				names = append(names, n)
			}
		}
	}
	picked = def
	if want := "stable-" + minor; minor != "" && slices.Contains(names, want) {
		picked = want
	}
	return picked, def, names, nil
}

// Channels returns the channels precheck would pick for this cluster: the CNV
// package's default channel, and the LVMS channel matching the host's minor
// version. Either is "" when it can't be read, so a caller falls back to the
// operator's current channel.
func Channels(ctx context.Context, dyn dynamic.Interface) (cnv, lvms string) {
	minor := HostMinor(ctx, dyn)
	cnv, _, _, _ = pickChannel(ctx, dyn, cluster.CNV.Package, "")
	lvms, _, _, _ = pickChannel(ctx, dyn, cluster.LVMS.Package, minor)
	return cnv, lvms
}

func (e *Env) checkCatalog(ctx context.Context, r *Report) {
	ch, def, names, err := pickChannel(ctx, e.Dyn, cluster.CNV.Package, "")
	if err != nil {
		r.add(Result{Check: "Catalog: OpenShift Virtualization", Status: Fail, Detail: err.Error(),
			Hint: "kubevirt-hyperconverged must be available in openshift-marketplace (redhat-operators catalog)."})
	} else {
		r.Suggested.CNVChannel = ch
		r.add(Result{Check: "Catalog: OpenShift Virtualization", Status: Pass,
			Detail: fmt.Sprintf("%s (default %s; %s)", cluster.CNV.Package, def, strings.Join(names, ","))})
	}

	minor := release.Minor(r.Suggested.HostVersion)
	ch, def, _, err = pickChannel(ctx, e.Dyn, cluster.LVMS.Package, minor)
	if err != nil {
		r.add(Result{Check: "Catalog: LVM Storage", Status: Fail, Detail: err.Error(),
			Hint: "lvms-operator must be available in openshift-marketplace (redhat-operators catalog)."})
		return
	}
	r.Suggested.LVMSChannel = ch
	want := "stable-" + minor
	status, detail := Pass, fmt.Sprintf("%s channel %s", cluster.LVMS.Package, ch)
	if ch != want && minor != "" {
		status = Warn
		detail = fmt.Sprintf("no %s channel; falling back to default %s", want, def)
	}
	r.add(Result{Check: "Catalog: LVM Storage", Status: status, Detail: detail})
}

// existing reports what is already installed. Returns true if LVMS already provides vsno storage.
func (e *Env) checkExisting(ctx context.Context, r *Report) (lvmsReady bool) {
	e.existingOperator(ctx, r, cluster.CNV, r.Suggested.CNVChannel, "Existing: OpenShift Virtualization")
	e.existingOperator(ctx, r, cluster.LVMS, r.Suggested.LVMSChannel, "Existing: LVM Storage operator")
	if d, err := cluster.ReadDensity(ctx, e.Dyn); err == nil && d != (state.Density{}) {
		r.add(Result{Check: "Existing: VM density", Status: Info, Detail: d.String() + "; vsno create counts capacity with it"})
	}
	if lc, err := e.Dyn.Resource(GVRLVMCluster).Namespace(storageNS).List(ctx, metav1.ListOptions{}); err == nil && len(lc.Items) > 0 {
		r.add(Result{Check: "Existing: LVM Storage", Status: Info,
			Detail: fmt.Sprintf("%d LVMCluster(s) present (%s)", len(lc.Items), lc.Items[0].GetName())})
	}
	if _, err := e.Kube.StorageV1().StorageClasses().Get(ctx, vsnoSC, metav1.GetOptions{}); err == nil {
		lvmsReady = true
		r.add(Result{Check: "Existing: vsno storage", Status: Info, Detail: "StorageClass " + vsnoSC + " exists; no new disk needed"})
	}
	if e.Namespace != "" {
		if _, err := e.Kube.CoreV1().Namespaces().Get(ctx, e.Namespace, metav1.GetOptions{}); err == nil {
			r.add(Result{Check: "Existing: vsno environment", Status: Info,
				Detail: "namespace " + e.Namespace + " exists; use `vsno status` to inspect it"})
		}
	}
	return lvmsReady
}

// existingOperator adds check's row: up to date, or an update setup can apply.
func (e *Env) existingOperator(ctx context.Context, r *Report, op cluster.Operator, channel, check string) {
	u, err := cluster.OperatorUpdate(ctx, e.Dyn, op, channel)
	switch {
	case err != nil:
		r.add(Result{Check: check, Status: Warn, Detail: "cannot tell whether it is up to date: " + err.Error()})
	case u != nil:
		r.add(Result{Check: check, Status: Warn, Detail: UpdateDetail(u),
			Hint: "run `vsno setup` to upgrade it"})
	default:
		if csv, err := cluster.SucceededCSV(ctx, e.Dyn, op); err == nil && csv != "" {
			r.add(Result{Check: check, Status: Info, Detail: "up to date (" + csv + ")"})
		}
	}
}

// UpdateDetail is "update available (<installed> → <available>)", naming a
// channel change when the update installs a different CSV.
func UpdateDetail(u *cluster.Update) string {
	detail := "update available (" + u.String() + ")"
	if u.Suggested != "" && !u.SameCSV() {
		detail += fmt.Sprintf(", channel %s → %s", u.Channel, u.Suggested)
	}
	return detail
}

func (e *Env) checkZTP(ctx context.Context, r *Report) {
	_, err := e.Kube.CoreV1().Namespaces().Get(ctx, ztpAgentNS, metav1.GetOptions{})
	if err == nil {
		r.HubManaged = true
		r.add(Result{Check: "Hub-managed cluster", Status: Warn,
			Detail: "ACM klusterlet present (" + ztpAgentNS + ")",
			Hint:   "Hub policies may flag or revert operators vsno installs. Check the cluster's policies before running setup."})
	} else if !apierrors.IsNotFound(err) {
		r.add(Result{Check: "Hub-managed cluster", Status: Warn, Detail: err.Error()})
	}
}

func (e *Env) checkSeedRepo(r *Report, req Requirements) {
	if req.SeedRepo == "" {
		r.add(Result{Check: "Seed registry", Status: Info,
			Detail: "in-cluster registry (default); pass --seed-repo to push to an external registry instead"})
		return
	}
	file, key, err := FindRegistryAuth(req.SeedRepo, e.AuthFiles)
	if err != nil {
		r.add(Result{Check: "Seed registry", Status: Warn, Detail: "no push credentials for " + req.SeedRepo,
			Hint: "Run `podman login " + repoPrefix(req.SeedRepo) + "` with an account that can push there."})
		return
	}
	r.add(Result{Check: "Seed registry", Status: Pass, Detail: fmt.Sprintf("%s (key %q in %s)", req.SeedRepo, key, file)})
}

func repoPrefix(repo string) string {
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		return repo[:i]
	}
	return repo
}

// candidateWorkers returns Ready, schedulable nodes with the worker role.
func candidateWorkers(nodes []corev1.Node) []corev1.Node {
	var out []corev1.Node
	for _, n := range nodes {
		if _, ok := n.Labels["node-role.kubernetes.io/worker"]; !ok || n.Spec.Unschedulable {
			continue
		}
		ready := false
		for _, c := range n.Status.Conditions {
			if c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue {
				ready = true
			}
		}
		noSchedule := false
		for _, t := range n.Spec.Taints {
			if t.Effect == corev1.TaintEffectNoSchedule || t.Effect == corev1.TaintEffectNoExecute {
				noSchedule = true
			}
		}
		if ready && !noSchedule {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// freeMemory returns node allocatable memory minus the memory requests of its
// running pods, and separately how much of those requests belong to pods in the
// vsno namespace (an existing environment that vsno would replace or reuse).
func (e *Env) freeMemory(ctx context.Context, node corev1.Node) (free, heldByVsno int64, err error) {
	alloc := node.Status.Allocatable.Memory().Value()
	pods, err := e.Kube.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + node.Name})
	if err != nil {
		return 0, 0, err
	}
	var used int64
	for _, p := range pods.Items {
		if p.Spec.NodeName != node.Name || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		var req int64
		for _, c := range p.Spec.Containers {
			if q, ok := c.Resources.Requests[corev1.ResourceMemory]; ok {
				req += q.Value()
			}
		}
		used += req
		if e.Namespace != "" && p.Namespace == e.Namespace {
			heldByVsno += req
		}
	}
	return alloc - used, heldByVsno, nil
}

// hasTopoLVM reports whether LVMS (TopoLVM CSI) serves storage on this node.
func (e *Env) hasTopoLVM(ctx context.Context, node string) bool { return HasTopoLVM(ctx, e.Kube, node) }

// HasTopoLVM reports whether the node's CSINode lists the TopoLVM driver.
func HasTopoLVM(ctx context.Context, kube kubernetes.Interface, node string) bool {
	csi, err := kube.StorageV1().CSINodes().Get(ctx, node, metav1.GetOptions{})
	if err != nil {
		return false
	}
	for _, d := range csi.Spec.Drivers {
		if d.Name == "topolvm.io" {
			return true
		}
	}
	return false
}

// NodeVerdict is the evaluation of one worker.
type NodeVerdict struct {
	Node     string
	Results  []Result
	Eligible bool
	Disk     *Disk // best empty disk, if any
	Score    int
}

// EvaluateNode applies the requirements to one node's hardware and free memory.
// It is pure so it can be tested against captured fixtures.
func EvaluateNode(node string, hw NodeHardware, freeMemBytes int64, req Requirements, storageReady bool) NodeVerdict {
	v := &NodeVerdict{Node: node, Eligible: true}
	v.evalVirt(hw)
	v.evalCPU(hw, req)
	v.evalMemory(freeMemBytes, req)
	v.evalDisk(hw, req, storageReady)
	return *v
}

func (v *NodeVerdict) add(check string, st Status, detail, hint string) {
	v.Results = append(v.Results, Result{Node: v.Node, Check: check, Status: st, Detail: detail, Hint: hint})
	if st == Fail {
		v.Eligible = false
	}
}

// insertAfter puts res right after the last row for check, or at the end.
func (v *NodeVerdict) insertAfter(check string, res Result) {
	i := len(v.Results)
	for j, r := range v.Results {
		if r.Check == check {
			i = j + 1
		}
	}
	v.Results = slices.Insert(v.Results, i, res)
}

func (v *NodeVerdict) evalVirt(hw NodeHardware) {
	switch {
	case !hw.KVM:
		v.add("virtualization", Fail, fmt.Sprintf("no /dev/kvm (virt=%s, %s)", hw.Virt, hw.Product),
			"Needs a bare-metal node, or a VM with nested virtualization enabled.")
	case hw.BareMetal():
		v.Score += 100
		v.add("virtualization", Pass, fmt.Sprintf("bare metal (%s), /dev/kvm present", hw.Product), "")
	default:
		v.add("virtualization", Warn, fmt.Sprintf("node is itself a VM (virt=%s) with nested KVM", hw.Virt),
			"Works, but nested guests are much slower. Prefer a bare-metal worker.")
	}
}

func (v *NodeVerdict) evalCPU(hw NodeHardware, req Requirements) {
	needThreads := req.VMs * req.VMCores
	switch {
	case hw.Threads >= needThreads:
		v.Score += 10
		v.add("cpu", Pass, fmt.Sprintf("%d threads (need %d for %d VMs)", hw.Threads, needThreads, req.VMs), "")
	case hw.Threads >= req.VMCores:
		v.add("cpu", Warn, fmt.Sprintf("%d threads: enough for one %d-core VM at a time", hw.Threads, req.VMCores),
			"Halt the seed VM after seed generation before creating the target, or lower --vm-cores.")
	default:
		v.add("cpu", Fail, fmt.Sprintf("%d threads; one VM needs %d", hw.Threads, req.VMCores), "")
	}
}

func (v *NodeVerdict) evalMemory(freeMemBytes int64, req Requirements) {
	perVM := (req.VMMemGiB + vmOverheadGiB) << 30
	freeGiB := freeMemBytes >> 30
	switch {
	case freeMemBytes >= int64(req.VMs)*perVM:
		v.Score += 10
		v.add("memory", Pass, fmt.Sprintf("%d GiB schedulable (need %d GiB)", freeGiB, int64(req.VMs)*(perVM>>30)), "")
	case freeMemBytes >= perVM:
		v.add("memory", Warn, fmt.Sprintf("%d GiB schedulable: enough for one VM at a time", freeGiB),
			"Halt the seed VM after seed generation, or lower --vm-memory.")
	default:
		v.add("memory", Fail, fmt.Sprintf("%d GiB schedulable; one VM needs %d GiB", freeGiB, perVM>>30), "")
	}
}

// pickDisk returns the largest empty disk of at least minGB, plus the names of
// disks that were too small or already LVM members, and the disks that were
// rejected as not provably empty, with the reason (for the report).
func pickDisk(disks []Disk, minGB int64) (best *Disk, tooSmall, lvm, rejected []string) {
	for i := range disks {
		d := disks[i]
		switch {
		case d.LVMMember():
			lvm = append(lvm, d.Name)
		case d.SizeGB() < minGB:
			// Too small to matter, whatever is on it.
			tooSmall = append(tooSmall, fmt.Sprintf("%s %dGB", d.Name, d.SizeGB()))
		case len(d.Problems()) > 0:
			rejected = append(rejected, fmt.Sprintf("%s %dGB (%s)", d.Name, d.SizeGB(), strings.Join(d.Problems(), ", ")))
		case best == nil || d.SizeBytes > best.SizeBytes:
			best = &disks[i]
		}
	}
	return best, tooSmall, lvm, rejected
}

// summarizeList keeps a node's disk row readable when many disks are listed.
func summarizeList(items []string) string {
	const max = 3
	if len(items) <= max {
		return strings.Join(items, "; ")
	}
	return strings.Join(items[:max], "; ") + fmt.Sprintf("; and %d more", len(items)-max)
}

// pvUse is what a local PersistentVolume says about one device path.
type pvUse struct {
	name  string
	bound bool
}

// localPVUsers maps each local PV's device path (its basename, which is the
// by-id name or the kernel name) to the PV.
func (e *Env) localPVUsers(ctx context.Context) map[string]pvUse {
	users := map[string]pvUse{}
	pvs, err := e.Kube.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return users
	}
	for _, pv := range pvs.Items {
		if pv.Spec.Local == nil {
			continue
		}
		users[path.Base(pv.Spec.Local.Path)] = pvUse{
			name:  pv.Name,
			bound: pv.Status.Phase == corev1.VolumeBound || pv.Spec.ClaimRef != nil,
		}
	}
	return users
}

// annotatePVs marks the disks a local PV references, so a raw block PV keeps a
// disk from being called empty when nothing else shows it is used.
func annotatePVs(disks []Disk, users map[string]pvUse) {
	for i := range disks {
		d := &disks[i]
		keys := append([]string{d.Name}, d.ByID...)
		for _, k := range keys {
			if u, ok := users[k]; ok {
				d.PVName, d.PVBound = u.name, u.bound
				break
			}
		}
	}
}

func (v *NodeVerdict) evalDisk(hw NodeHardware, req Requirements, storageReady bool) {
	best, tooSmall, lvm, rejected := pickDisk(hw.Disks, req.MinDiskGB)
	switch {
	case best != nil:
		v.Disk = best
		id := best.PreferredByID()
		if id == "" {
			id = "/dev/" + best.Name + " (no stable by-id name found)"
		}
		detail := fmt.Sprintf("%s %dGB empty: %s", best.Name, best.SizeGB(), id)
		if len(rejected) > 0 {
			detail += "; in use: " + summarizeList(rejected)
		}
		v.add("disk", Pass, detail, "")
	case storageReady:
		v.add("disk", Info, fmt.Sprintf("no free disk, but StorageClass %s already exists (LVM members: %s)", vsnoSC, strings.Join(lvm, ",")), "")
	default:
		detail := "no empty disk"
		if len(tooSmall) > 0 {
			detail += fmt.Sprintf(" of at least %dGB (too small: %s)", req.MinDiskGB, summarizeList(tooSmall))
		}
		if len(lvm) > 0 {
			detail += "; LVM members: " + strings.Join(lvm, ",")
		}
		if len(rejected) > 0 {
			detail += "; in use: " + summarizeList(rejected)
		}
		v.add("disk", Fail, detail, "LVMS erases the whole disk. A disk is only suggested when the probe shows it is blank: no partitions, filesystem, signature, holders or mount, and no data in its first MiB or last 4 KiB.")
	}
}

// platformResult judges the host platform from the cluster's nodes as one row.
// vsno resolves and builds one payload per cluster, so the nodes must report
// one architecture it can install for, and Linux. A single control-plane node
// is not refused — guests can share it — but the report says so, because that
// node is the only one.
func platformResult(nodes []corev1.Node) Result {
	const check = "Host platform"
	const hint = "vsno installs amd64 or arm64 payloads on Linux nodes; host requirements are in docs/getting-started.md#requirements."
	if len(nodes) == 0 {
		return Result{Check: check, Status: Info, Detail: "the cluster lists no nodes"}
	}
	byArch := map[string][]string{}
	for _, n := range nodes {
		arch := n.Status.NodeInfo.Architecture
		if arch == "" {
			arch = "unknown"
		}
		byArch[arch] = append(byArch[arch], n.Name)
	}
	archs := make([]string, 0, len(byArch))
	for arch := range byArch {
		archs = append(archs, arch)
	}
	slices.Sort(archs)
	switch {
	case len(archs) > 1:
		parts := make([]string, 0, len(archs))
		for _, arch := range archs {
			names := byArch[arch]
			slices.Sort(names)
			parts = append(parts, fmt.Sprintf("%s (%s)", arch, strings.Join(names, ", ")))
		}
		return Result{Check: check, Status: Fail, Detail: "nodes report more than one architecture: " + strings.Join(parts, ", "), Hint: hint}
	case archs[0] != "amd64" && archs[0] != "arm64":
		return Result{Check: check, Status: Fail, Detail: fmt.Sprintf("host architecture %q", archs[0]), Hint: hint}
	}
	for _, n := range nodes {
		if osName := n.Status.NodeInfo.OperatingSystem; osName != "" && osName != "linux" {
			return Result{Check: check, Status: Fail, Detail: fmt.Sprintf("node %s runs %s, not Linux", n.Name, osName), Hint: hint}
		}
	}
	if len(nodes) == 1 && nodeIsControlPlane(nodes[0]) {
		return Result{Check: check, Status: Warn,
			Detail: "single-node cluster: the only node is the control plane",
			Hint:   "Works, but that node runs the control plane and any vSNOs. Prefer a cluster with workers."}
	}
	return Result{Check: check, Status: Pass, Detail: fmt.Sprintf("architecture %s", archs[0])}
}

// nodeIsControlPlane reports whether n carries a control-plane or master role.
func nodeIsControlPlane(n corev1.Node) bool {
	_, controlPlane := n.Labels["node-role.kubernetes.io/control-plane"]
	_, master := n.Labels["node-role.kubernetes.io/master"]
	return controlPlane || master
}
