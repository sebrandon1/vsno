//go:build cluster

package cluster

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	vsnocluster "github.com/sebrandon1/vsno/lib/cluster"
)

// TestCSVReadsOnAnOpenShiftCluster covers the OLM reads status, precheck and
// setup's update detection share. The unit tests build CSVs from fixtures;
// this reads the real ones the cluster's operators installed, so a change in
// the objects OLM actually writes shows up here.
func TestCSVReadsOnAnOpenShiftCluster(t *testing.T) {
	ctx := ctxFor(t)
	c := newClients(t)
	requireOpenShift(t, c)

	all, err := c.Dyn.Resource(vsnocluster.GVRCSV).List(ctx, metav1.ListOptions{})
	if err != nil {
		t.Fatalf("listing ClusterServiceVersions: %v", err)
	}
	if len(all.Items) == 0 {
		t.Skip("the cluster has no ClusterServiceVersions to read")
	}

	var succeeded *unstructured.Unstructured
	for i := range all.Items {
		if phase := vsnocluster.Phase(&all.Items[i]); phase == "" {
			t.Errorf("CSV %s/%s has no status.phase", all.Items[i].GetNamespace(), all.Items[i].GetName())
		} else if phase == "Succeeded" && succeeded == nil {
			succeeded = &all.Items[i]
		}
	}
	if succeeded == nil {
		t.Skip("no ClusterServiceVersion has succeeded on this cluster yet")
	}

	// CSVs filters by the prefix the operator's name starts with.
	op := vsnocluster.Operator{Namespace: succeeded.GetNamespace(), CSVPrefix: succeeded.GetName()}
	name, err := vsnocluster.SucceededCSV(ctx, c.Dyn, op)
	if err != nil {
		t.Fatalf("SucceededCSV(%s/%s): %v", op.Namespace, op.CSVPrefix, err)
	}
	if name != succeeded.GetName() {
		t.Fatalf("SucceededCSV = %q, want %q", name, succeeded.GetName())
	}

	phase, err := vsnocluster.CSVPhase(ctx, c.Dyn, op, succeeded.GetName())
	if err != nil {
		t.Fatalf("CSVPhase(%s): %v", succeeded.GetName(), err)
	}
	if phase != "Succeeded" {
		t.Fatalf("CSVPhase = %q, want Succeeded", phase)
	}

	// A name that does not exist is empty, not an error: an upgrade polls for
	// the new CSV before OLM creates it.
	phase, err = vsnocluster.CSVPhase(ctx, c.Dyn, op, "vsno-does-not-exist")
	if err != nil {
		t.Fatalf("CSVPhase for a missing CSV returned an error: %v", err)
	}
	if phase != "" {
		t.Fatalf("CSVPhase for a missing CSV = %q, want empty", phase)
	}
}

// TestSetupDryRunPlansAgainstRealReads runs the largest path that otherwise
// only ever sees a fake: setup renders every manifest and asks the apiserver
// what each object would do. It needs the operator CRDs installed, so it skips
// on a cluster without them rather than failing.
func TestSetupDryRunPlansAgainstRealReads(t *testing.T) {
	c := newClients(t)
	requireOpenShift(t, c)
	requireCRD(t, c, "hyperconvergeds.hco.kubevirt.io")
	requireCRD(t, c, "lvmclusters.lvm.topolvm.io")

	ns := newNamespace(t, c)
	stdout, stderr, code := runVSNO(t, "-n", ns, "--dry-run", "-o", "json", "setup")
	if code != 0 {
		t.Fatalf("setup --dry-run exited %d\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	if len(stdout) == 0 {
		t.Fatal("setup --dry-run wrote no plan")
	}
}
