package run

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sebrandon1/vsno/lib/builder"
	"github.com/sebrandon1/vsno/lib/cache"
	"github.com/sebrandon1/vsno/lib/cluster"
	"github.com/sebrandon1/vsno/lib/guest"
	"github.com/sebrandon1/vsno/lib/ibu"
	"github.com/sebrandon1/vsno/lib/precheck"
	"github.com/sebrandon1/vsno/lib/release"
	"github.com/sebrandon1/vsno/lib/seed"
	"github.com/sebrandon1/vsno/lib/snapshot"
	"github.com/sebrandon1/vsno/lib/state"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const ns = "vsno-test"

// listing answers registry.sh list with out.
type listing struct{ out string }

func (l listing) Run(_ context.Context, _ string, args []string, s builder.IO) error {
	if len(args) > 1 && args[1] == "list" {
		_, _ = io.WriteString(s.Stdout, l.out)
	}
	return nil
}

func testEnv(hostVersion string, stable ...string) Env {
	cv := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"desired": map[string]any{"version": hostVersion}}}}
	cv.SetAPIVersion("config.openshift.io/v1")
	cv.SetKind("ClusterVersion")
	cv.SetName("version")
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{precheck.GVRClusterVersion: "ClusterVersionList",
			cluster.GVRVirtualMachine: "VirtualMachineList"}, cv)
	kube := kfake.NewClientset(
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-0"}, Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{Architecture: "amd64"}}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "registry-auth"}, Data: map[string][]byte{"username": []byte("u"), "password": []byte("p")}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "registry-ca"}, Data: map[string][]byte{"ca.crt": []byte("CA")}},
	)
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	return Env{
		Env: seed.Env{Env: guest.Env{Kube: kube, Dyn: dyn, Builder: listing{}, Progress: precheck.NoProgress(), Poll: time.Millisecond,
			Now: func() time.Time { now = now.Add(time.Second); return now }}},
		Stable: func(_ context.Context, minor string) ([]string, error) {
			if minor != "4.22" {
				return nil, errors.New("unexpected minor " + minor)
			}
			return stable, nil
		},
	}
}

func TestPlanDefaults(t *testing.T) {
	e := testEnv("4.22.0-0.nightly-2026-11-03", "4.22.1", "4.22.2", "4.22.3")
	o := Options{Namespace: ns}
	o.defaults()
	p, err := makePlan(context.Background(), e, o)
	if err != nil {
		t.Fatal(err)
	}
	if p.TargetVersion != "4.22.2" || p.SeedVersion != "4.22.3" || p.Target != "target" || p.Seed != "seed" {
		t.Errorf("plan = %+v", p)
	}
	if want := []Stage{StageSetup, StageVSNOs, StageSeed, StageUpgrade}; !slices.Equal(p.Stages, want) {
		t.Errorf("stages = %v, want %v", p.Stages, want)
	}
	for _, want := range []string{"seed     vSNO seed at 4.22.3", "target   vSNO target at 4.22.2", "each vSNO's catalog", "leave the target in UpgradeCompleted"} {
		if !strings.Contains(p.String(), want) {
			t.Errorf("plan text lacks %q:\n%s", want, p)
		}
	}
}

func TestPlanChoices(t *testing.T) {
	ctx := context.Background()
	e := testEnv("4.22.0", "4.22.1", "4.22.2")
	for _, c := range []struct {
		name    string
		o       Options
		stages  []Stage
		wantErr string
	}{
		{"a seed image needs no seed vSNO", Options{SeedImage: "quay.io/me/seed:4.22.2", SeedVersion: "4.22.2", TargetVersion: "4.22.1"},
			[]Stage{StageSetup, StageVSNOs, StageUpgrade}, ""},
		{"delete afterwards", Options{TargetVersion: "4.22.1", SeedVersion: "4.22.2", Delete: true},
			[]Stage{StageSetup, StageVSNOs, StageSeed, StageUpgrade, StageDelete}, ""},
		{"target not older", Options{TargetVersion: "4.22.2", SeedVersion: "4.22.1"}, nil, "must be older than the seed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := c.o
			o.Namespace = ns
			o.defaults()
			p, err := makePlan(ctx, e, o)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want %q", err, c.wantErr)
				}
				return
			}
			if err != nil || !slices.Equal(p.Stages, c.stages) {
				t.Errorf("stages = %v, err = %v", p.Stages, err)
			}
		})
	}
	if _, err := makePlan(ctx, testEnv("4.22.0", "4.22.1"), Options{Namespace: ns}); err == nil || !strings.Contains(err.Error(), "needs two") {
		t.Errorf("one release: err = %v", err)
	}
}

func TestOptionsCheck(t *testing.T) {
	for _, c := range []struct {
		o    Options
		want string
	}{
		{Options{Finalize: true, Rollback: true}, "opposites"},
		{Options{Delete: true, Finalize: true}, "would be undone"},
		{Options{TargetName: "x", SeedName: "x"}, "name them apart"},
		{Options{TargetName: "x", SeedName: "x", SeedImage: "img"}, ""},
	} {
		o := c.o
		o.defaults()
		err := o.check()
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%+v: err = %v, want %q", c.o, err, c.want)
		}
	}
}

func TestMatches(t *testing.T) {
	for _, c := range []struct {
		g       guest.Guest
		version string
		ok      bool
	}{
		{guest.Guest{Name: "t", Version: "4.22.1"}, "4.22.1", true},
		{guest.Guest{Name: "t", Version: "4.22.1"}, "4.22", true},
		{guest.Guest{Name: "t", Requested: "4.22-nightly", Version: "4.22.0-0.nightly-x"}, "4.22-nightly", true},
		{guest.Guest{Name: "t"}, "4.22.1", true}, // its version isn't known yet
		{guest.Guest{Name: "t", Version: "4.21.9"}, "4.22.1", false},
	} {
		if err := matches(c.g, c.version); (err == nil) != c.ok {
			t.Errorf("%+v vs %s: err = %v", c.g, c.version, err)
		}
	}
}

// A seed image an earlier run made is used again instead of a new generation.
func TestEnsureVSNOsStartsAStoppedVSNO(t *testing.T) {
	e := testEnv("4.22.0")
	e.Timeout = 20 * time.Millisecond // the fake never reaches ready
	vm := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"runStrategy": "Halted"}}}
	vm.SetAPIVersion("kubevirt.io/v1")
	vm.SetKind("VirtualMachine")
	vm.SetNamespace(ns)
	vm.SetName("seed")
	vm.SetLabels(map[string]string{guest.LabelName: "seed"})
	vms := e.Dyn.Resource(cluster.GVRVirtualMachine).Namespace(ns)
	if _, err := vms.Create(context.Background(), vm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "seed"},
		Spec: corev1.ServiceSpec{ClusterIP: "172.30.0.1"}}
	if _, err := e.Kube.CoreV1().Services(ns).Create(context.Background(), svc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	p := &Plan{Seed: "seed", SeedVersion: "4.22.2"}
	existing := []guest.Guest{{Name: "seed", State: guest.Stopped}}
	// Seedgen stops the seed, so a resumed run must start it: waiting alone
	// never ends.
	if err := ensureVSNOs(context.Background(), e, Options{Namespace: ns}, p, []string{"seed"}, existing); err == nil {
		t.Fatal("expected the wait to fail: the fake never reaches ready")
	}
	got, err := vms.Get(context.Background(), "seed", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if s, _, _ := unstructured.NestedString(got.Object, "spec", "runStrategy"); s != "Always" {
		t.Errorf("runStrategy = %q, want Always", s)
	}
}

func TestEnsureSeedReusesTheImage(t *testing.T) {
	e := testEnv("4.22.0")
	e.Builder = listing{out: `{"repo":"seeds/seed","tag":"4.22.2","digest":"sha256:a","created":"2026-11-19T23:00:00Z","labels":{},"size":1}` + "\n"}
	p := &Plan{Seed: "seed", SeedVersion: "4.22.2"}
	if err := ensureSeed(context.Background(), e, Options{Namespace: ns}, p); err != nil {
		t.Fatal(err)
	}
	if p.SeedImage != "registry.vsno-test.svc.cluster.local:5000/seeds/seed:4.22.2" {
		t.Errorf("seed image = %q", p.SeedImage)
	}
}

// Stages a run finished are recorded, so the next plan says it resumes.
func TestRecordAndResume(t *testing.T) {
	ctx := context.Background()
	e := testEnv("4.22.0", "4.22.1", "4.22.2")
	if err := state.Save(ctx, e.Kube, ns, &state.State{}); err != nil {
		t.Fatal(err)
	}
	o := Options{Namespace: ns}
	o.defaults()
	p, err := makePlan(ctx, e, o)
	if err != nil {
		t.Fatal(err)
	}
	if p.key() != "target@4.22.1 from seed@4.22.2" {
		t.Errorf("key = %q", p.key())
	}
	record(ctx, e, ns, p.key(), StageSetup, nil)
	record(ctx, e, ns, p.key(), StageVSNOs, errors.New("boom"))
	if got := finished(ctx, e, ns, p.key()); !slices.Equal(got, []Stage{StageSetup}) {
		t.Errorf("finished = %v", got)
	}
	// A later failure at it doesn't undo the stage this plan finished.
	record(ctx, e, ns, p.key(), StageSetup, errors.New("boom"))
	if got := finished(ctx, e, ns, p.key()); !slices.Equal(got, []Stage{StageSetup}) {
		t.Errorf("after a failed retry, finished = %v", got)
	}
	p, err = makePlan(ctx, e, o)
	if err != nil || !strings.Contains(p.String(), "resuming: an earlier run finished [setup]") {
		t.Errorf("plan = %s, err = %v", p, err)
	}
	// Another plan (another target) resumes nothing of this one's.
	o.TargetName = "target2"
	if p, err = makePlan(ctx, e, o); err != nil || len(p.Done) != 0 {
		t.Errorf("another plan: done = %v, err = %v", p.Done, err)
	}
}

// A stage an earlier run of the same plan finished isn't run again: a
// delete-only resume goes straight to the delete stage.
func TestRunSkipsDoneStages(t *testing.T) {
	ctx := context.Background()
	e := testEnv("4.22.0", "4.22.1", "4.22.2")
	e.Timeout = 20 * time.Millisecond
	if err := state.Save(ctx, e.Kube, ns, &state.State{}); err != nil {
		t.Fatal(err)
	}
	o := Options{Namespace: ns, Yes: true}
	o.defaults()
	p, err := makePlan(ctx, e, o)
	if err != nil {
		t.Fatal(err)
	}
	record(ctx, e, ns, p.key(), StageSetup, nil)
	ran := false
	e.Setup = func(context.Context) error { ran = true; return nil }
	res, _ := Run(ctx, e, o) // the stages after setup may fail in the fakes
	if ran || res.Timings[StageSetup] != "" {
		t.Errorf("setup ran again: %v", res.Timings)
	}
}

// --restart drops what earlier runs recorded, so a repeat test re-runs them.
func TestRestartRunsFinishedStagesAgain(t *testing.T) {
	ctx := context.Background()
	e := testEnv("4.22.0", "4.22.1", "4.22.2")
	e.Timeout = 20 * time.Millisecond
	if err := state.Save(ctx, e.Kube, ns, &state.State{}); err != nil {
		t.Fatal(err)
	}
	o := Options{Namespace: ns, Yes: true}
	o.defaults()
	p, err := makePlan(ctx, e, o)
	if err != nil {
		t.Fatal(err)
	}
	record(ctx, e, ns, p.key(), StageSetup, nil)

	o.Restart = true
	if p, err = makePlan(ctx, e, o); err != nil || len(p.Done) != 0 {
		t.Fatalf("restart plan: done = %v, err = %v", p.Done, err)
	}
	ran := false
	e.Setup = func(context.Context) error { ran = true; return nil }
	res, _ := Run(ctx, e, o) // the stages after setup may fail in the fakes
	if !ran || res.Timings[StageSetup] == "" {
		t.Errorf("setup did not run again: %v", res.Timings)
	}
}

func TestRunNeedsConfirmation(t *testing.T) {
	e := testEnv("4.22.0", "4.22.1", "4.22.2")
	ran := false
	e.Setup = func(context.Context) error { ran = true; return nil }
	var asked string
	e.Confirm = func(q, _ string) bool { asked = q; return false }
	res, err := Run(context.Background(), e, Options{Namespace: ns})
	if err == nil || !strings.Contains(err.Error(), "not confirmed") || ran || res == nil || !strings.Contains(asked, "Plan for vsno-test") {
		t.Errorf("err = %v, ran = %v, asked = %q", err, ran, asked)
	}
}

// A failing stage stops the run, names the stage, and is recorded as failed.
func TestRunStopsAtAFailedStage(t *testing.T) {
	ctx := context.Background()
	e := testEnv("4.22.0", "4.22.1", "4.22.2")
	if err := state.Save(ctx, e.Kube, ns, &state.State{}); err != nil {
		t.Fatal(err)
	}
	e.Setup = func(context.Context) error { return errors.New("no bare-metal worker") }
	res, err := Run(ctx, e, Options{Namespace: ns, Yes: true})
	if err == nil || !strings.HasPrefix(err.Error(), "setup: no bare-metal worker") || res.Timings[StageSetup] == "" || res.Timings[StageVSNOs] != "" || res.Failed != StageSetup {
		t.Errorf("err = %v, timings = %v", err, res.Timings)
	}
	st, _, _ := state.Load(ctx, e.Kube, ns)
	if last, ok := st.Last("run:setup"); !ok || last.Status != state.Failed {
		t.Errorf("recorded = %+v %v", last, ok)
	}
}

// withNode adds the environment's node with allocatable memory, and the
// resources guest.List and the density check read.
func withNode(t *testing.T, e Env, memory string) Env {
	t.Helper()
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-0"}, Status: corev1.NodeStatus{
		NodeInfo: corev1.NodeSystemInfo{Architecture: "amd64"},
		Allocatable: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse(memory), corev1.ResourceCPU: resource.MustParse("104")}}}
	kube := kfake.NewClientset(n)
	if err := state.Save(context.Background(), kube, ns, &state.State{Node: "worker-0"}); err != nil {
		t.Fatal(err)
	}
	e.Kube = kube
	e.Dyn = dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		cluster.GVRVirtualMachine: "VirtualMachineList", guest.GVRDataVolume: "DataVolumeList", cluster.GVRVMI: "VirtualMachineInstanceList",
	})
	e.Defaults(ns) // as Run does
	return e
}

// Both vSNOs are created at once when the node has room for both; otherwise
// the seed alone, and the upgrade stage creates the target later.
func TestToCreate(t *testing.T) {
	ctx := context.Background()
	p := &Plan{Seed: "seed", SeedVersion: "4.22.2", Target: "target", TargetVersion: "4.22.1"}
	for _, c := range []struct {
		memory string
		want   []string
	}{
		{"90Gi", []string{"seed", "target"}}, // 2 × 17 GiB fit
		{"30Gi", []string{"seed"}},
	} {
		o := Options{Namespace: ns}
		o.defaults()
		e := withNode(t, testEnv("4.22.0"), c.memory)
		got, err := toCreate(ctx, e, o, p, nil) // nothing exists yet
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: %v %v, want %v", c.memory, got, err, c.want)
		}
	}
	// The seed exists (an earlier run): the target is created beside it,
	// and its own create checks the room.
	e := withNode(t, testEnv("4.22.0"), "30Gi")
	vm := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"runStrategy": "Always"}}}
	vm.SetAPIVersion("kubevirt.io/v1")
	vm.SetKind("VirtualMachine")
	vm.SetNamespace(ns)
	vm.SetName("seed")
	vm.SetLabels(map[string]string{guest.LabelName: "seed"})
	if _, err := e.Dyn.Resource(cluster.GVRVirtualMachine).Namespace(ns).Create(ctx, vm, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	o := Options{Namespace: ns}
	o.defaults()
	existing, err := guest.List(ctx, e.Env.Env, ns)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := toCreate(ctx, e, o, p, existing); err != nil || !slices.Equal(got, []string{"seed", "target"}) {
		t.Errorf("seed exists: %v %v", got, err)
	}
	// With a seed image there is only the target.
	if got, err := toCreate(ctx, withNode(t, testEnv("4.22.0"), "30Gi"), Options{Namespace: ns}, &Plan{Target: "target"}, nil); err != nil || !slices.Equal(got, []string{"target"}) {
		t.Errorf("seed image: %v %v", got, err)
	}
}

// volumeSnapshot is a ready VolumeSnapshot of a vSNO, as snapshot.Create
// leaves one.
func volumeSnapshot(name, version string, ready bool) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"readyToUse": ready}}}
	u.SetAPIVersion("snapshot.storage.k8s.io/v1")
	u.SetKind("VolumeSnapshot")
	u.SetNamespace(ns)
	u.SetName(name)
	u.SetLabels(map[string]string{cluster.ManagedByLabel: "vsno", snapshot.LabelVSNO: name})
	u.SetAnnotations(map[string]string{guest.AnnVersion: version})
	return u
}

// withDynamic swaps in a client holding objects, so the snapshot reads work.
func withDynamic(t *testing.T, e Env, objects ...runtime.Object) Env {
	t.Helper()
	e.Dyn = dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		precheck.GVRClusterVersion: "ClusterVersionList",
		cluster.GVRVirtualMachine:  "VirtualMachineList",
		cluster.GVRVolumeSnapshot:  "VolumeSnapshotList",
	}, objects...)
	return e
}

// A vSNO the plan would create is restored from its snapshot when there is one
// at the plan's version, and installed when there isn't.
func TestPlanRestoresFromSnapshots(t *testing.T) {
	ctx := context.Background()
	vmNamed := func(name string) *unstructured.Unstructured {
		vm := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"runStrategy": "Always"}}}
		vm.SetAPIVersion("kubevirt.io/v1")
		vm.SetKind("VirtualMachine")
		vm.SetNamespace(ns)
		vm.SetName(name)
		vm.SetLabels(map[string]string{guest.LabelName: name})
		return vm
	}
	for _, c := range []struct {
		name  string
		objs  []runtime.Object
		o     Options
		want  map[string]string
		plan  string // in the plan text, when set
		vmErr bool   // the VM read fails, as on an unreachable API
		errIs string
	}{
		{name: "the target's snapshot at its version",
			objs: []runtime.Object{volumeSnapshot("target", "4.22.1", true)},
			o:    Options{TargetVersion: "4.22.1", SeedVersion: "4.22.2"},
			want: map[string]string{"target": "target"},
			plan: "restored from snapshot target, upgraded to the seed's version"},
		{name: "a snapshot of another version is not the plan's vSNO",
			objs: []runtime.Object{volumeSnapshot("target", "4.22.0", true)},
			o:    Options{TargetVersion: "4.22.1", SeedVersion: "4.22.2"},
			want: map[string]string{}},
		{name: "a vSNO that exists is left as it is",
			objs: []runtime.Object{vmNamed("target"), volumeSnapshot("target", "4.22.1", true),
				volumeSnapshot("seed", "4.22.2", true)},
			o:    Options{TargetVersion: "4.22.1", SeedVersion: "4.22.2"},
			want: map[string]string{"seed": "seed"}},
		{name: "a snapshot still being taken is an error, not a silent install",
			objs:  []runtime.Object{volumeSnapshot("target", "4.22.1", false)},
			o:     Options{TargetVersion: "4.22.1", SeedVersion: "4.22.2"},
			errIs: "not ready yet"},
		{name: "a failed read is reported, not taken for a missing vSNO",
			vmErr: true,
			o:     Options{TargetVersion: "4.22.1", SeedVersion: "4.22.2"},
			errIs: "checking for vSNO seed: boom"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := withDynamic(t, testEnv("4.22.0"), c.objs...)
			if c.vmErr {
				e.Dyn.(*dynfake.FakeDynamicClient).PrependReactor("get", "virtualmachines",
					func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("boom") })
			}
			o := c.o
			o.Namespace = ns
			o.defaults()
			p, err := makePlan(ctx, e, o)
			if c.errIs != "" {
				if err == nil || !strings.Contains(err.Error(), c.errIs) {
					t.Fatalf("err = %v, want %q", err, c.errIs)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Restore) != len(c.want) {
				t.Fatalf("restore = %v, want %v", p.Restore, c.want)
			}
			for name, snap := range c.want {
				if p.Restore[name] != snap {
					t.Errorf("restore = %v, want %v", p.Restore, c.want)
				}
			}
			if c.plan != "" && !strings.Contains(p.String(), c.plan) {
				t.Errorf("plan text lacks %q:\n%s", c.plan, p)
			}
		})
	}
}

// Sizes left out are vsno create's defaults: guest.Create takes them as given.
func TestOptionsDefaults(t *testing.T) {
	o := Options{}
	o.defaults()
	if o.Cores != guest.DefaultCores || o.MemoryGiB != guest.DefaultMemoryGiB || o.SeedName != "seed" || o.TargetName != "target" {
		t.Errorf("%+v", o)
	}
	o = Options{Cores: 8, MemoryGiB: 24}
	o.defaults()
	if o.Cores != 8 || o.MemoryGiB != 24 {
		t.Errorf("given sizes changed: %+v", o)
	}
}

// One of Finalize, Rollback and Delete names what follows the upgrade, and
// each has the text the plan shows.
func TestAfter(t *testing.T) {
	for _, c := range []struct {
		o    Options
		want After
	}{{Options{}, AfterKeep}, {Options{Finalize: true}, AfterFinalize}, {Options{Rollback: true}, AfterRollback}, {Options{Delete: true}, AfterDelete}} {
		if got := c.o.after(); got != c.want || afterText[got] == "" {
			t.Errorf("%+v: %s %q, want %s", c.o, got, afterText[got], c.want)
		}
	}
}

// The plan names the LCA source the run will use.
func TestPlanLCAText(t *testing.T) {
	for _, c := range []struct {
		s    ibu.LCASource
		want string
	}{
		{ibu.LCASource{}, "each vSNO's catalog"},
		{ibu.LCASource{Ref: "release-4.21"}, "built from release-4.21"},
		{ibu.LCASource{Ref: "main", Image: "quay.io/x/lca:1"}, "image quay.io/x/lca:1"},
	} {
		if got := lcaText(c.s); got != c.want {
			t.Errorf("%+v = %q, want %q", c.s, got, c.want)
		}
	}
}

// Without the host's version there are no defaults to pick: the error says
// to pass the versions instead.
func TestPlanDefaultsNeedTheHostVersion(t *testing.T) {
	ctx := context.Background()
	e := testEnv("4.22.0", "4.22.1", "4.22.2")
	if err := e.Dyn.Resource(precheck.GVRClusterVersion).Delete(ctx, "version", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	o := Options{Namespace: ns}
	o.defaults()
	if _, err := makePlan(ctx, e, o); err == nil || !strings.Contains(err.Error(), "pass --target-version and --seed-version") {
		t.Errorf("err = %v", err)
	}
	// Given both versions, nothing is read.
	o.TargetVersion, o.SeedVersion = "4.22.1", "4.22.2"
	if _, err := makePlan(ctx, e, o); err != nil {
		t.Errorf("with versions: %v", err)
	}
}

// --delete's stage removes the target and the seed vSNO the plan names (the
// plan, which names them, was already approved), and only the target when a
// seed image stood in for the seed vSNO.
func TestRunStageDelete(t *testing.T) {
	ctx := context.Background()
	vmNamed := func(name string) *unstructured.Unstructured {
		vm := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"runStrategy": "Always"}}}
		vm.SetAPIVersion("kubevirt.io/v1")
		vm.SetKind("VirtualMachine")
		vm.SetNamespace(ns)
		vm.SetName(name)
		vm.SetLabels(map[string]string{guest.LabelName: name})
		return vm
	}
	for _, c := range []struct {
		name string
		plan Plan
		gone []string
		kept []string
	}{
		{"seed vSNO and target", Plan{Target: "target", Seed: "seed"}, []string{"target", "seed"}, []string{"other"}},
		{"seed image", Plan{Target: "target", SeedImage: "reg/seeds/s:4.22.2"}, []string{"target"}, []string{"seed", "other"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := withNode(t, testEnv("4.22.0"), "90Gi")
			vms := e.Dyn.Resource(cluster.GVRVirtualMachine).Namespace(ns)
			for _, n := range []string{"target", "seed", "other"} {
				if _, err := vms.Create(ctx, vmNamed(n), metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			p := c.plan
			if err := runStage(ctx, e, Options{Namespace: ns}, &p, StageDelete, &Result{}); err != nil {
				t.Fatal(err)
			}
			for _, n := range c.gone {
				if _, err := vms.Get(ctx, n, metav1.GetOptions{}); err == nil {
					t.Errorf("%s still exists", n)
				}
			}
			for _, n := range c.kept {
				if _, err := vms.Get(ctx, n, metav1.GetOptions{}); err != nil {
					t.Errorf("%s was deleted: %v", n, err)
				}
			}
		})
	}
}

// fakeResolver names an image after the version, so the tests can tell the
// releases apart.
type fakeResolver struct{}

func (fakeResolver) Resolve(_ context.Context, v string) (release.Release, error) {
	return release.Release{Requested: v, Version: v, Image: "quay.io/release:" + v}, nil
}

func (f fakeResolver) ResolveArch(ctx context.Context, v, _ string) (release.Release, error) {
	return f.Resolve(ctx, v)
}

// meetingCache records what it is asked to mirror; want of them must be in
// flight at once for any to return, so a sequential mirror fails instead of
// passing quietly.
type meetingCache struct {
	mu   sync.Mutex
	got  []string
	want int
	met  chan struct{}
}

func (c *meetingCache) Ensure(_ context.Context, _ string, rel release.Release, _ func(string)) (*cache.Prepared, error) {
	c.mu.Lock()
	c.got = append(c.got, rel.Requested)
	n := len(c.got)
	c.mu.Unlock()
	if n < c.want {
		select {
		case <-c.met:
		case <-time.After(2 * time.Second):
			return nil, errors.New("the mirrors did not run at once")
		}
		return &cache.Prepared{}, nil
	}
	close(c.met)
	return &cache.Prepared{}, nil
}

func (c *meetingCache) mirrored() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.got)
}

// A cold cache's two mirrors run at once, not one after the other.
func TestMirrorRunsTheReleasesAtOnce(t *testing.T) {
	e := testEnv("4.22.0")
	e.Resolver, e.Cache = fakeResolver{}, &meetingCache{want: 2, met: make(chan struct{})}
	p := &Plan{Seed: "seed", SeedVersion: "4.22.2", Target: "target", TargetVersion: "4.22.1"}
	if err := mirror(context.Background(), e, Options{Namespace: ns}, p, []string{"seed", "target"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := e.Cache.(*meetingCache).mirrored(); !slices.Equal(got, []string{"4.22.2", "4.22.1"}) &&
		!slices.Equal(got, []string{"4.22.1", "4.22.2"}) {
		t.Errorf("mirrored = %v", got)
	}
}

// A vSNO restored from a snapshot, or one that already exists, has no release
// to mirror, and two vSNOs of one release mirror it once.
func TestMirrorSkipsWhatNeedsNone(t *testing.T) {
	guests := func(names ...string) []guest.Guest {
		var out []guest.Guest
		for _, n := range names {
			out = append(out, guest.Guest{Name: n})
		}
		return out
	}
	for _, c := range []struct {
		name     string
		plan     Plan
		names    []string
		existing []guest.Guest
		want     []string
	}{
		{"a restored vSNO", Plan{Seed: "seed", SeedVersion: "4.22.2", Target: "target", TargetVersion: "4.22.1",
			Restore: map[string]string{"target": "target"}}, []string{"seed", "target"}, nil, []string{"4.22.2"}},
		{"one that exists", Plan{Seed: "seed", SeedVersion: "4.22.2", Target: "target", TargetVersion: "4.22.1"},
			[]string{"seed", "target"}, guests("seed"), []string{"4.22.1"}},
		{"the same release twice", Plan{Seed: "seed", SeedVersion: "4.22.2", Target: "target", TargetVersion: "4.22.2"},
			[]string{"seed", "target"}, nil, []string{"4.22.2"}},
		{"nothing to create", Plan{Seed: "seed", SeedVersion: "4.22.2", Target: "target", TargetVersion: "4.22.1"},
			[]string{"seed", "target"}, guests("seed", "target"), nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := testEnv("4.22.0")
			fc := &meetingCache{want: len(c.want), met: make(chan struct{})}
			if len(c.want) == 0 {
				fc.want = 1
			}
			e.Resolver, e.Cache = fakeResolver{}, fc
			if err := mirror(context.Background(), e, Options{Namespace: ns}, &c.plan, c.names, c.existing); err != nil {
				t.Fatal(err)
			}
			got := fc.mirrored()
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				t.Errorf("mirrored = %v, want %v", got, c.want)
			}
		})
	}
	// Without a cache there is nothing to mirror.
	e := testEnv("4.22.0")
	if err := mirror(context.Background(), e, Options{Namespace: ns}, &Plan{Target: "target", TargetVersion: "4.22.1"}, []string{"target"}, nil); err != nil {
		t.Errorf("no cache: %v", err)
	}
}

// failingCache refuses every mirror, as a registry without room does.
type failingCache struct{}

func (failingCache) Ensure(context.Context, string, release.Release, func(string)) (*cache.Prepared, error) {
	return nil, errors.New("the registry volume has no room")
}

func TestMirrorReportsAFailure(t *testing.T) {
	e := testEnv("4.22.0")
	e.Resolver, e.Cache = fakeResolver{}, failingCache{}
	p := &Plan{Target: "target", TargetVersion: "4.22.1"}
	err := mirror(context.Background(), e, Options{Namespace: ns}, p, []string{"target"}, nil)
	if err == nil || !strings.Contains(err.Error(), "no room") {
		t.Errorf("err = %v", err)
	}
}

// A release its channel has not published yet is named by its pullspec. The
// plan keeps the pullspec to install from and the version to compare, name and
// match — otherwise the pullspec string is compared with a version and the plan
// is refused.
func TestPlanPullspec(t *testing.T) {
	ctx := context.Background()
	const image = "quay.io/openshift-release-dev/ocp-release:4.22.23-x86_64"

	e := testEnv("4.22.0", "4.22.1", "4.22.2")
	var asked []string
	e.Version = func(_ context.Context, img string) (string, error) {
		asked = append(asked, img)
		return "4.22.23", nil
	}
	o := Options{Namespace: ns, TargetVersion: "4.22.2", SeedVersion: image}
	o.defaults()
	p, err := makePlan(ctx, e, o)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(asked, []string{image}) {
		t.Errorf("asked the builder for %q", asked)
	}
	if p.SeedVersion != "4.22.23" || p.SeedRef != image || p.TargetRef != "" {
		t.Errorf("plan = %+v", p)
	}
	if !strings.Contains(p.String(), "seed     vSNO seed at 4.22.23") {
		t.Errorf("plan text does not name the version:\n%s", p)
	}
	if got := p.refOf(p.Seed); got != image {
		t.Errorf("the seed installs from %q, want the pullspec", got)
	}
	if got := p.refOf(p.Target); got != "4.22.2" {
		t.Errorf("the target installs from %q, want its version", got)
	}

	// A target pullspec resolves the same way, and the two compare as versions.
	e = testEnv("4.22.0", "4.22.1", "4.22.2")
	e.Version = func(_ context.Context, _ string) (string, error) { return "4.22.1", nil }
	o = Options{Namespace: ns, TargetVersion: "quay.io/x/y:4.22.1", SeedVersion: "4.22.2"}
	o.defaults()
	if p, err = makePlan(ctx, e, o); err != nil || p.TargetVersion != "4.22.1" || p.TargetRef != "quay.io/x/y:4.22.1" {
		t.Errorf("plan = %+v, err = %v", p, err)
	}

	// Without a way to read the image the plan says so, rather than comparing a
	// pullspec with a version.
	o = Options{Namespace: ns, TargetVersion: "4.22.2", SeedVersion: image}
	o.defaults()
	if _, err := makePlan(ctx, testEnv("4.22.0", "4.22.1", "4.22.2"), o); err == nil || !strings.Contains(err.Error(), "needs the builder") {
		t.Errorf("err = %v", err)
	}
}
