//go:build cluster

package cluster

import (
	"encoding/json"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	"github.com/sebrandon1/vsno/lib/apply"
	vsnocluster "github.com/sebrandon1/vsno/lib/cluster"
)

var configMapGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// TestReapplyKeepsOwnerReferencesFromTheOwnerManager is the contract a fake
// client cannot model, and that CLAUDE.md says was only ever checked by hand.
//
// setup renders and applies vsno's objects under the "vsno" field manager.
// guest.Own then writes an ownerReference onto some of them with a merge patch
// under "vsno-owner", so a VM deleted out of band collects its Service, ISO
// DataVolume and restored PVC. Reapplying the rendered object must keep that
// reference: the rendered manifest never carries one, and pruning only touches
// fields the applying manager owns.
func TestReapplyKeepsOwnerReferencesFromTheOwnerManager(t *testing.T) {
	ctx := ctxFor(t)
	c := newClients(t)
	ns := newNamespace(t, c)

	owner, err := c.Kube.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "vm-stand-in", Namespace: ns},
	}, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("creating the stand-in owner: %v", err)
	}

	ssa := apply.NewSSA(discoveryClient(t, c), c.Dyn)
	manifest := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      "vsno-owned",
				"namespace": ns,
				"labels":    map[string]any{vsnocluster.ManagedByLabel: "vsno"},
			},
			"data": map[string]any{"k": "v"},
		}}
	}

	changes, err := ssa.Apply(ctx, []*unstructured.Unstructured{manifest()})
	if err != nil {
		t.Fatalf("applying the rendered object: %v", err)
	}
	if len(changes) != 1 || changes[0].Action != apply.Created {
		t.Fatalf("first apply = %+v, want one created", changes)
	}

	// guest.Own's write: a merge patch under the owner manager, which owns
	// ownerReferences and nothing else on the object.
	refs := []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: owner.Name, UID: owner.UID}}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"ownerReferences": refs}})
	if err != nil {
		t.Fatalf("building the owner patch: %v", err)
	}
	if _, err := c.Dyn.Resource(configMapGVR).Namespace(ns).Patch(ctx, "vsno-owned", types.MergePatchType,
		patch, metav1.PatchOptions{FieldManager: "vsno-owner"}); err != nil {
		t.Fatalf("writing the owner reference: %v", err)
	}

	// setup reruns and reapplies the same manifest.
	changes, err = ssa.Apply(ctx, []*unstructured.Unstructured{manifest()})
	if err != nil {
		t.Fatalf("reapplying the rendered object: %v", err)
	}
	if len(changes) != 1 || changes[0].Action != apply.Unchanged {
		t.Fatalf("second apply = %+v, want one unchanged", changes)
	}

	got, err := c.Kube.CoreV1().ConfigMaps(ns).Get(ctx, "vsno-owned", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the object back: %v", err)
	}
	if len(got.OwnerReferences) != 1 || got.OwnerReferences[0].UID != owner.UID {
		t.Fatalf("reapplying under %s dropped or changed the owner reference: %#v",
			apply.FieldManager, got.OwnerReferences)
	}
}

// TestPlanSeesAManagedObject proves the dry-run planner's three answers on a
// real apiserver: create, reapply and take over are decided from managed
// fields, which a fake client does not have.
func TestPlanSeesAManagedObject(t *testing.T) {
	ctx := ctxFor(t)
	c := newClients(t)
	ns := newNamespace(t, c)

	ssa := apply.NewSSA(discoveryClient(t, c), c.Dyn)
	cm := func(name string, labels map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":      name,
				"namespace": ns,
				"labels":    labels,
			},
			"data": map[string]any{"k": "v"},
		}}
	}

	managed := map[string]any{vsnocluster.ManagedByLabel: "vsno"}
	foreign := map[string]any{vsnocluster.ManagedByLabel: "someone-else"}

	changes, err := ssa.Plan(ctx, []*unstructured.Unstructured{
		cm("absent", managed),
	})
	if err != nil {
		t.Fatalf("planning an absent object: %v", err)
	}
	if changes[0].Action != apply.Create {
		t.Fatalf("plan for an absent object = %s, want create", changes[0].Action)
	}

	if _, err := c.Kube.CoreV1().ConfigMaps(ns).Create(ctx, &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "theirs", Namespace: ns, Labels: map[string]string{vsnocluster.ManagedByLabel: "someone-else"}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating a foreign object: %v", err)
	}
	if _, err := ssa.Apply(ctx, []*unstructured.Unstructured{cm("ours", managed)}); err != nil {
		t.Fatalf("applying an object vsno manages: %v", err)
	}

	changes, err = ssa.Plan(ctx, []*unstructured.Unstructured{
		cm("ours", managed),
		cm("theirs", foreign),
	})
	if err != nil {
		t.Fatalf("planning over a real object: %v", err)
	}
	if changes[0].Action != apply.Reapply {
		t.Fatalf("plan for an object vsno applied = %s, want reapply", changes[0].Action)
	}
	if changes[1].Action != apply.TakeOver {
		t.Fatalf("plan for someone else's object = %s, want take over", changes[1].Action)
	}
}
