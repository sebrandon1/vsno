//go:build cluster

package cluster

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sebrandon1/vsno/lib/status"
)

// TestStatusReportsAnUnconfiguredNamespace is the graceful-degradation
// contract. A namespace that exists but holds nothing vsno made is the state
// after `vsno setup` fails halfway, and after someone points vsno at a plain
// Kubernetes cluster: every component is missing. The command must say so as
// rows and exit non-zero, not panic, hang or print a traceback.
func TestStatusReportsAnUnconfiguredNamespace(t *testing.T) {
	c := newClients(t)
	ns := newNamespace(t, c)

	stdout, stderr, code := runVSNO(t, "-n", ns, "-o", "json", "status")
	if code == 0 {
		t.Fatalf("status exited 0 for a namespace with no components; stdout:\n%s", stdout)
	}
	var rep status.Report
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("status -o json did not write JSON to stdout: %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if rep.Namespace != ns {
		t.Fatalf("report namespace = %q, want %q", rep.Namespace, ns)
	}
	if !rep.Exists {
		t.Fatalf("report says namespace %s does not exist, but the test created it", ns)
	}
	if len(rep.Host) == 0 {
		t.Fatal("report has no host components; an unconfigured environment should list them as failing")
	}
	if strings.Contains(stdout, "→") {
		t.Fatalf("stdout of -o json carries human text:\n%s", stdout)
	}
}

// TestListOnAnEmptyCluster is the other read-only path a plain cluster should
// survive: no environments is an empty list, not an error.
func TestListOnAnEmptyCluster(t *testing.T) {
	c := newClients(t)
	// A namespace of its own, so a real environment on the cluster does not
	// change the assertion.
	ns := newNamespace(t, c)

	stdout, stderr, code := runVSNO(t, "-n", ns, "-o", "json", "list")
	if code != 0 {
		t.Fatalf("list exited %d on an empty environment\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	var rep struct {
		Namespace string            `json:"namespace"`
		VSNOs     []json.RawMessage `json:"vsnos"`
	}
	if err := json.Unmarshal([]byte(stdout), &rep); err != nil {
		t.Fatalf("list -o json did not write JSON to stdout: %v\nstdout:\n%s", err, stdout)
	}
	if rep.Namespace != ns {
		t.Fatalf("listing namespace = %q, want %q", rep.Namespace, ns)
	}
	if len(rep.VSNOs) != 0 {
		t.Fatalf("list reported %d vSNOs in a fresh namespace", len(rep.VSNOs))
	}
}
