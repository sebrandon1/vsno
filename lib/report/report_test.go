package report

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/sebrandon1/vsno/lib/cache"
	"github.com/sebrandon1/vsno/lib/cluster"
	"github.com/sebrandon1/vsno/lib/guest"
	"github.com/sebrandon1/vsno/lib/precheck"
	"github.com/sebrandon1/vsno/lib/registry"
	"github.com/sebrandon1/vsno/lib/seed"
	"github.com/sebrandon1/vsno/lib/status"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// The report holds no credentials, by type: a Registry, a Secret or a
// password-bearing struct cannot hide in it.
func TestReportCarriesNoCredentials(t *testing.T) {
	banned := []reflect.Type{
		reflect.TypeOf(registry.Registry{}),
		reflect.TypeOf(corev1.Secret{}),
		reflect.TypeOf(cache.Env{}),
	}
	seen := map[reflect.Type]bool{}
	var walk func(reflect.Type) bool
	walk = func(t reflect.Type) bool {
		if seen[t] {
			return false
		}
		seen[t] = true
		for _, b := range banned {
			if t == b {
				return true
			}
		}
		switch t.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array:
			return walk(t.Elem())
		case reflect.Map:
			return walk(t.Elem())
		case reflect.Struct:
			for i := 0; i < t.NumField(); i++ {
				f := t.Field(i)
				if f.Type == reflect.TypeOf(registry.Registry{}) || f.Name == "Password" || f.Name == "SecretKey" {
					return true
				}
				if walk(f.Type) {
					return true
				}
			}
		}
		return false
	}
	if walk(reflect.TypeOf(Report{})) {
		t.Fatal("Report's type graph reaches a credentials type")
	}
}

// Credential-shaped values never reach the marshaled document.
func TestReportMarshalHasNoSecrets(t *testing.T) {
	rep := &Report{
		Namespace: "vsno",
		Status:    &status.Report{Namespace: "vsno", Exists: true, Registry: "registry.vsno.svc:5000"},
		VSNOs:     []guest.Guest{{Name: "a", State: guest.Ready, IBU: "Upgrade", IBUCompleted: true}},
		Cache:     &cache.Report{Used: 1, Total: 2, Entries: []cache.Entry{{Version: "4.22.22", Repo: "ocp/release/aa"}}},
		Seeds:     []seed.Image{{Ref: "reg/seeds/a:4.22.22", From: "a", Tag: "4.22.22"}},
	}
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"password", "auths", "dockerconfigjson", "ca.crt", "secretKey", "accessKey"} {
		if strings.Contains(strings.ToLower(string(b)), bad) {
			t.Errorf("the document holds %q:\n%s", bad, b)
		}
	}
	if !strings.Contains(string(b), `"namespace":"vsno"`) {
		t.Errorf("the document lost the namespace:\n%s", b)
	}
}

// fakeEnv is the least environment Collect needs: a namespace and the dynamic
// list kinds guest.List and status read. No builder: those parts warn.
func fakeEnv(t *testing.T, objs ...runtime.Object) (Env, *dynfake.FakeDynamicClient) {
	t.Helper()
	k := kfake.NewClientset(append([]runtime.Object{
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "vsno"}},
	}, objs...)...)
	// status.Collect reads every operator and storage resource, so each GVR it
	// may list needs a list kind here.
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
	return Env{Env: guest.Env{Kube: k, Dyn: d}}, d
}

// A doctor read that fails is a warning, like every other part: the bundle is
// still worth attaching, and the failure names what could not be read.
func TestCollectWarnsWhenDoctorCannotList(t *testing.T) {
	env, d := fakeEnv(t)
	d.PrependReactor("list", "virtualmachines", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the API server is restarting")
	})
	rep, err := Collect(context.Background(), env, "vsno")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"the vSNOs", "the known broken states"} {
		found := false
		for _, w := range rep.Warnings {
			if strings.Contains(w, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("warnings = %v, want one for %q", rep.Warnings, want)
		}
	}
	if rep.Findings != nil {
		t.Errorf("findings = %+v, want none", rep.Findings)
	}
}

// What doctor knows about the environment reaches the bundle.
func TestCollectIncludesDoctorFindings(t *testing.T) {
	released := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-leak"},
		Spec: corev1.PersistentVolumeSpec{
			Capacity: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
			ClaimRef: &corev1.ObjectReference{Namespace: "vsno", Name: "pvc-a"},
		},
		Status: corev1.PersistentVolumeStatus{Phase: corev1.VolumeReleased},
	}
	env, _ := fakeEnv(t, released)
	rep, err := Collect(context.Background(), env, "vsno")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Findings) != 1 {
		t.Fatalf("findings = %+v, want the released volume", rep.Findings)
	}
	if !strings.Contains(rep.Findings[0].Detail, "pv-leak") {
		t.Errorf("finding = %+v", rep.Findings[0])
	}
}
