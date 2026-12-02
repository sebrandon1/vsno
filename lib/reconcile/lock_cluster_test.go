//go:build cluster

package reconcile

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/sebrandon1/vsno/lib/kube"
)

// TestAcquireSerializesOnARealCluster exercises the advisory lock against a
// real coordination API. The unit tests feed acquire a fake clientset; only
// here does the second caller meet a Lease the first one actually wrote.
func TestAcquireSerializesOnARealCluster(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	c, err := kube.New("", "")
	if err != nil {
		t.Fatalf("connecting to the cluster: %v", err)
	}
	ns := testNamespace(t, c)
	now := time.Now()

	release, blocked, warning := acquire(ctx, c.Kube, ns, now)
	if release == nil || blocked != nil || warning != nil {
		t.Fatalf("first acquire: release set = %v, blocked = %+v, warning = %+v; want the lease",
			release != nil, blocked, warning)
	}
	l, err := c.Kube.CoordinationV1().Leases(ns).Get(ctx, leaseName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("reading the lease: %v", err)
	}
	if got := holderOf(l); got != holder() {
		t.Fatalf("lease holder = %q, want this process (%q)", got, holder())
	}

	second, blocked, warning := acquire(ctx, c.Kube, ns, now)
	if second != nil || blocked == nil || warning != nil {
		t.Fatalf("second acquire: release set = %v, blocked = %+v, warning = %+v; want blocked",
			second != nil, blocked, warning)
	}

	release()
	waitForNotFound(t, c, ns)

	third, blocked, warning := acquire(ctx, c.Kube, ns, now)
	if third == nil || blocked != nil || warning != nil {
		t.Fatalf("acquire after release: release set = %v, blocked = %+v, warning = %+v; want the lease",
			third != nil, blocked, warning)
	}
	third()
}

// testNamespace makes a namespace for one test and removes it afterwards.
func testNamespace(t *testing.T, c *kube.Clients) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("random suffix: %v", err)
	}
	name := "vsno-test-" + hex.EncodeToString(b)
	if _, err := c.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating namespace %s: %v", name, err)
	}
	t.Cleanup(func() {
		_ = c.Kube.CoreV1().Namespaces().Delete(context.Background(), name, metav1.DeleteOptions{})
	})
	return name
}

// waitForNotFound waits out the delete releaseLease issues.
func waitForNotFound(t *testing.T, c *kube.Clients, ns string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		_, err := c.Kube.CoordinationV1().Leases(ns).Get(context.Background(), leaseName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("the reconcile lease was not released")
}
