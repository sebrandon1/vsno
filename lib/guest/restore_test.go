package guest

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sebrandon1/vsno/lib/cluster"
	"github.com/sebrandon1/vsno/lib/manifests"
	"github.com/sebrandon1/vsno/lib/precheck"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// The root disk is a thin clone of the snapshot, made by the storage driver:
// a Block PVC whose data source is the VolumeSnapshot, not a CDI DataVolume.
func TestRootPVC(t *testing.T) {
	s := Spec{Namespace: ns, Name: "seed", Snapshot: "seed-snap", DiskGiB: 200}
	pvc := rootPVC(s)
	if pvc.Spec.DataSource == nil {
		t.Fatal("no data source: the driver would make an empty disk, not a clone")
	}
	var mode, class, apiGroup string
	if pvc.Spec.VolumeMode != nil {
		mode = string(*pvc.Spec.VolumeMode)
	}
	if pvc.Spec.StorageClassName != nil {
		class = *pvc.Spec.StorageClassName
	}
	if pvc.Spec.DataSource.APIGroup != nil {
		apiGroup = *pvc.Spec.DataSource.APIGroup
	}
	req := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
	for _, c := range []struct{ name, got, want string }{
		{"namespace", pvc.Namespace, ns},
		{"name", pvc.Name, "seed-root"},
		{"label " + LabelName, pvc.Labels[LabelName], "seed"},
		{"volume mode", mode, string(corev1.PersistentVolumeBlock)},
		{"storage class", class, manifests.DefaultStorageClass},
		{"storage request", req.String(), "200Gi"},
		{"data source kind", pvc.Spec.DataSource.Kind, "VolumeSnapshot"},
		{"data source name", pvc.Spec.DataSource.Name, "seed-snap"},
		{"data source group", apiGroup, "snapshot.storage.k8s.io"},
	} {
		if c.got != c.want {
			t.Errorf("%s = %q, want %q", c.name, c.got, c.want)
		}
	}
	if len(pvc.Spec.AccessModes) != 1 || pvc.Spec.AccessModes[0] != corev1.ReadWriteOnce {
		t.Errorf("access modes = %v, want ReadWriteOnce", pvc.Spec.AccessModes)
	}
	if pvc.Spec.DataSourceRef != nil {
		t.Error("DataSourceRef is set: that is CDI's copy, not the driver's clone")
	}
}

func TestRestoreCreatesTheRootDisk(t *testing.T) {
	w := newWorld(t)
	e := Env{Kube: w.kube, Progress: precheck.NoProgress()}
	s := Spec{Namespace: ns, Name: "seed", Snapshot: "seed-snap", DiskGiB: 200}
	if err := restore(context.Background(), e, s); err != nil {
		t.Fatal(err)
	}
	pvc, err := w.kube.CoreV1().PersistentVolumeClaims(ns).Get(context.Background(), "seed-root", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("root PVC: %v", err)
	}
	if pvc.Spec.DataSource == nil || pvc.Spec.DataSource.Name != "seed-snap" {
		t.Errorf("data source = %+v, want the snapshot", pvc.Spec.DataSource)
	}
	// A retry after an interrupted create finds its PVC and carries on.
	if err := restore(context.Background(), e, s); err != nil {
		t.Errorf("second restore: %v", err)
	}
	if w.runner != nil && len(w.runner.ran("inline")) != 0 {
		t.Error("the installer files were copied with no builder set")
	}
}

func TestRestoreRunsTheInstallerFileCopy(t *testing.T) {
	w := newWorld(t)
	e := Env{Kube: w.kube, Builder: w.runner, Progress: precheck.NoProgress()}
	s := Spec{Namespace: ns, Name: "seed", Snapshot: "seed-snap", DiskGiB: 200}
	if err := restore(context.Background(), e, s); err != nil {
		t.Fatal(err)
	}
	calls := w.runner.ran("inline")
	if len(calls) != 1 || len(calls[0].args) != 1 || calls[0].args[0] != "seed" {
		t.Fatalf("builder calls = %+v, want one for seed", calls)
	}
}

func TestRestoreReportsAFailedFileCopy(t *testing.T) {
	w := newWorld(t)
	w.runner.errs["inline"] = errors.New("boom")
	e := Env{Kube: w.kube, Builder: w.runner, Progress: precheck.NoProgress()}
	err := restore(context.Background(), e, Spec{Namespace: ns, Name: "seed", Snapshot: "seed-snap", DiskGiB: 200})
	if err == nil || !strings.Contains(err.Error(), "restoring the installer files: boom") {
		t.Errorf("err = %v, want the builder error wrapped", err)
	}
}

func TestRestoreReportsAFailedPVC(t *testing.T) {
	w := newWorld(t)
	w.kube.PrependReactor("create", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("no room for a clone")
	})
	e := Env{Kube: w.kube, Progress: precheck.NoProgress()}
	err := restore(context.Background(), e, Spec{Namespace: ns, Name: "seed", Snapshot: "seed-snap", DiskGiB: 200})
	if err == nil || !strings.Contains(err.Error(), "creating the root disk: no room for a clone") {
		t.Errorf("err = %v, want the create error wrapped", err)
	}
}

func snapObject(name, version string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("snapshot.storage.k8s.io/v1")
	u.SetKind("VolumeSnapshot")
	u.SetNamespace(ns)
	u.SetName(name)
	if version != "" {
		u.SetAnnotations(map[string]string{AnnVersion: version})
	}
	return u
}

func snapEnv(objs ...runtime.Object) Env {
	return Env{Dyn: dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{cluster.GVRVolumeSnapshot: "VolumeSnapshotList"}, objs...)}
}

func TestSnapVersion(t *testing.T) {
	e := snapEnv(snapObject("seed-snap", "4.20.46"))
	got, err := snapVersion(context.Background(), e, ns, "seed-snap")
	if err != nil || got != "4.20.46" {
		t.Errorf("snapVersion = %q, %v; want 4.20.46", got, err)
	}

	// Without the annotation a restore would silently install the wrong
	// version, so it is an error.
	e = snapEnv(snapObject("bare", ""))
	if _, err := snapVersion(context.Background(), e, ns, "bare"); err == nil || !strings.Contains(err.Error(), "has no version recorded") {
		t.Errorf("missing annotation: err = %v", err)
	}

	e = snapEnv()
	if _, err := snapVersion(context.Background(), e, ns, "absent"); err == nil || !strings.Contains(err.Error(), "reading snapshot absent") {
		t.Errorf("missing snapshot: err = %v", err)
	}
}
