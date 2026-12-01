package report

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sebrandon1/vsno/lib/builder"
	"github.com/sebrandon1/vsno/lib/cache"
	"github.com/sebrandon1/vsno/lib/cluster"
	"github.com/sebrandon1/vsno/lib/guest"
	"github.com/sebrandon1/vsno/lib/precheck"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const ns = "vsno"

// errRunner is a builder that cannot run anything, so the parts that shell
// into it fail the way a downed builder makes them fail.
type errRunner struct{ err error }

func (r errRunner) Run(context.Context, string, []string, builder.IO) error { return r.err }

// collectEnv is the least environment Collect reads: a namespace and the
// dynamic list kinds status and guest.List use. builder is whatever the test
// wants the builder-side parts to hit.
func collectEnv(t *testing.T, kubeObjs []runtime.Object, rb builder.Runner) (Env, *kfake.Clientset, *dynfake.FakeDynamicClient) {
	t.Helper()
	k := kfake.NewClientset(kubeObjs...)
	kinds := map[schema.GroupVersionResource]string{}
	for _, gvr := range []schema.GroupVersionResource{
		cluster.GVRVirtualMachine, cluster.GVRVMI, cluster.GVRCSV, cluster.GVRSubscription,
		cluster.GVRInstallPlan, cluster.GVROperatorGroup, cluster.GVRPackageManifest,
		cluster.GVRHyperConverged, cluster.GVRDeployment, cluster.GVRVolumeSnapshot,
		cluster.GVRVolumeSnapshotClass, guest.GVRDataVolume, guest.GVRPersistentVolumeClaim,
		precheck.GVRLVMCluster, precheck.GVRClusterVersion, precheck.GVRNetwork,
	} {
		kinds[gvr] = "List"
	}
	d := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds)
	return Env{Env: guest.Env{Kube: k, Dyn: d, Builder: rb}}, k, d
}

func hasWarning(rep *Report, want string) bool {
	for _, w := range rep.Warnings {
		if strings.Contains(w, want) {
			return true
		}
	}
	return false
}

// A namespace that is not there is not an error: there is simply nothing to
// report yet, and no part is worth a warning.
func TestCollectMissingNamespace(t *testing.T) {
	env, _, _ := collectEnv(t, nil, errRunner{err: errors.New("no builder")})
	rep, err := Collect(context.Background(), env, ns)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status == nil || rep.Status.Exists {
		t.Errorf("status = %+v, want an absent namespace", rep.Status)
	}
	if len(rep.Warnings) != 0 {
		t.Errorf("warnings = %v, want none", rep.Warnings)
	}
}

// Every part that cannot be read becomes a warning naming it, and the report
// still comes back: a bug bundle is most needed when things are broken.
func TestCollectWarnsForEachUnreadablePart(t *testing.T) {
	env, k, d := collectEnv(t, []runtime.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
	}, errRunner{err: errors.New("the builder is down")})
	d.PrependReactor("list", "virtualmachines", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the API server is restarting")
	})
	k.PrependReactor("get", "configmaps", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if a.(k8stesting.GetAction).GetName() == cache.ConfigMap {
			return true, nil, errors.New("the cache record is unreadable")
		}
		return false, nil, nil
	})
	rep, err := Collect(context.Background(), env, ns)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"the vSNOs", "the release cache", "the seed images", "the builder's files"} {
		if !hasWarning(rep, want) {
			t.Errorf("warnings = %v, want one for %q", rep.Warnings, want)
		}
	}
	if rep.VSNOs != nil || rep.Cache != nil || rep.Seeds != nil || rep.ISOs != nil {
		t.Errorf("a failed part still populated: %+v", rep)
	}
}

// One broken part costs only itself: the rest of the report is still there.
func TestCollectKeepsThePartsThatRead(t *testing.T) {
	env, _, _ := collectEnv(t, []runtime.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}},
	}, errRunner{err: errors.New("the builder is down")})
	rep, err := Collect(context.Background(), env, ns)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Cache == nil {
		t.Error("the release cache did not survive the builder being down")
	}
	for _, want := range []string{"the seed images", "the builder's files"} {
		if !hasWarning(rep, want) {
			t.Errorf("warnings = %v, want one for %q", rep.Warnings, want)
		}
	}
	if hasWarning(rep, "the vSNOs") || hasWarning(rep, "the release cache") {
		t.Errorf("a readable part warned anyway: %v", rep.Warnings)
	}
}

// Reading the namespace is the one thing Collect cannot work around.
func TestCollectFailsOnANamespaceReadError(t *testing.T) {
	env, _, _ := collectEnv(t, nil, errRunner{err: errors.New("no builder")})
	env.Kube.(*kfake.Clientset).PrependReactor("get", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the API server is restarting")
	})
	rep, err := Collect(context.Background(), env, ns)
	if err == nil {
		t.Fatalf("want an error, got a report: %+v", rep)
	}
	if rep != nil {
		t.Errorf("a failed namespace read returned a report too: %+v", rep)
	}
}
