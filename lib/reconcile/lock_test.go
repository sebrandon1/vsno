package reconcile

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	kfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/sebrandon1/vsno/lib/precheck"
)

// leaseAt is a Lease held by who, renewed at renew.
func leaseAt(who string, renew time.Time) *coordinationv1.Lease {
	at := metav1.NewMicroTime(renew)
	secs := int32(leaseSeconds)
	l := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: LeaseName},
		Spec:       coordinationv1.LeaseSpec{LeaseDurationSeconds: &secs, RenewTime: &at},
	}
	if who != "" {
		l.Spec.HolderIdentity = &who
	}
	return l
}

func getLease(t *testing.T, k *kfake.Clientset) (*coordinationv1.Lease, error) {
	t.Helper()
	return k.CoordinationV1().Leases(ns).Get(context.Background(), LeaseName, metav1.GetOptions{})
}

func TestAcquireCreatesAndReleasesTheLease(t *testing.T) {
	k := kfake.NewClientset()
	release, blocked, warning := acquire(context.Background(), k, ns, t0)
	if blocked != nil || warning != nil || release == nil {
		t.Fatalf("acquire = release %v, blocked %+v, warning %+v", release != nil, blocked, warning)
	}
	l, err := getLease(t, k)
	if err != nil {
		t.Fatal(err)
	}
	if l.Spec.HolderIdentity == nil || *l.Spec.HolderIdentity == "" {
		t.Errorf("holder identity = %v", l.Spec.HolderIdentity)
	}
	if l.Spec.LeaseDurationSeconds == nil || *l.Spec.LeaseDurationSeconds != leaseSeconds {
		t.Errorf("lease duration = %v, want %d", l.Spec.LeaseDurationSeconds, leaseSeconds)
	}
	release()
	if _, err := getLease(t, k); !apierrors.IsNotFound(err) {
		t.Errorf("after release the lease still exists: %v", err)
	}
}

// A fresh lease held elsewhere blocks this sweep and names the other holder.
func TestAcquireIsBlockedByAFreshHolder(t *testing.T) {
	k := kfake.NewClientset(leaseAt("elsewhere:1", t0))
	release, blocked, warning := acquire(context.Background(), k, ns, t0)
	if release != nil || warning != nil {
		t.Fatalf("acquire = release %v, warning %+v", release != nil, warning)
	}
	if blocked == nil || blocked.Check != checkLease || blocked.Status != precheck.Info {
		t.Fatalf("blocked = %+v", blocked)
	}
	if l, err := getLease(t, k); err != nil || l.Spec.HolderIdentity == nil || *l.Spec.HolderIdentity != "elsewhere:1" {
		t.Errorf("the other holder's lease changed: %+v, %v", l, err)
	}
}

// A lease whose holder stopped renewing is taken over, not waited out.
func TestAcquireTakesOverAnExpiredLease(t *testing.T) {
	k := kfake.NewClientset(leaseAt("crashed:1", t0.Add(-2*leaseSeconds*time.Second)))
	release, blocked, warning := acquire(context.Background(), k, ns, t0)
	if blocked != nil || warning != nil || release == nil {
		t.Fatalf("acquire = release %v, blocked %+v, warning %+v", release != nil, blocked, warning)
	}
	l, err := getLease(t, k)
	if err != nil {
		t.Fatal(err)
	}
	if l.Spec.HolderIdentity == nil || *l.Spec.HolderIdentity == "crashed:1" {
		t.Errorf("the expired holder still owns the lease: %+v", l.Spec.HolderIdentity)
	}
}

// A lease nobody holds (a crash between create and update) is taken over.
func TestAcquireTakesOverAnUnheldLease(t *testing.T) {
	k := kfake.NewClientset(leaseAt("", t0))
	release, blocked, warning := acquire(context.Background(), k, ns, t0)
	if blocked != nil || warning != nil || release == nil {
		t.Fatalf("acquire = release %v, blocked %+v, warning %+v", release != nil, blocked, warning)
	}
}

// Losing the update race reads as the other sweep getting there first.
func TestAcquireReportsAConflictAsTaken(t *testing.T) {
	k := kfake.NewClientset(leaseAt("", t0))
	k.PrependReactor("update", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(
			schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}, LeaseName,
			errors.New("the object has been modified"))
	})
	release, blocked, warning := acquire(context.Background(), k, ns, t0)
	if release != nil || warning != nil {
		t.Fatalf("acquire = release %v, warning %+v", release != nil, warning)
	}
	if blocked == nil || blocked.Detail == "" {
		t.Fatalf("blocked = %+v", blocked)
	}
	if want := "took the lease first"; !strings.Contains(blocked.Detail, want) {
		t.Errorf("detail = %q, want it to contain %q", blocked.Detail, want)
	}
}

// A user who cannot use leases at all still sweeps, with an advisory item.
func TestAcquireWarnsWhenLeasesAreForbidden(t *testing.T) {
	k := kfake.NewClientset()
	forbidden := apierrors.NewForbidden(schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"}, LeaseName, errors.New("no leases for you"))
	k.PrependReactor("get", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbidden
	})
	release, blocked, warning := acquire(context.Background(), k, ns, t0)
	if release != nil || blocked != nil || warning == nil {
		t.Fatalf("acquire = release %v, blocked %+v, warning %+v", release != nil, blocked, warning)
	}
	if warning.Check != checkLease {
		t.Errorf("warning check = %q", warning.Check)
	}
}

// A create that fails for any other reason is advisory too: the sweep is
// idempotent, so carrying on unlocked beats stopping.
func TestAcquireWarnsWhenCreatingTheLeaseFails(t *testing.T) {
	k := kfake.NewClientset()
	k.PrependReactor("create", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the API server is read-only")
	})
	release, blocked, warning := acquire(context.Background(), k, ns, t0)
	if release != nil || blocked != nil || warning == nil {
		t.Fatalf("acquire = release %v, blocked %+v, warning %+v", release != nil, blocked, warning)
	}
}

// An update that fails for a reason other than a conflict is advisory, not a
// false "someone else got there first".
func TestAcquireWarnsWhenTakingOverFails(t *testing.T) {
	k := kfake.NewClientset(leaseAt("", t0))
	k.PrependReactor("update", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("the API server is restarting")
	})
	release, blocked, warning := acquire(context.Background(), k, ns, t0)
	if release != nil || blocked != nil || warning == nil {
		t.Fatalf("acquire = release %v, blocked %+v, warning %+v", release != nil, blocked, warning)
	}
}

func TestHeldByOther(t *testing.T) {
	custom := int32(30)
	customLease := leaseAt("them:1", t0.Add(-45*time.Second))
	customLease.Spec.LeaseDurationSeconds = &custom
	for _, tc := range []struct {
		name string
		l    *coordinationv1.Lease
		want bool
	}{
		{"no holder", leaseAt("", t0), false},
		{"fresh", leaseAt("them:1", t0.Add(-10*time.Second)), true},
		{"expired", leaseAt("them:1", t0.Add(-2*leaseSeconds*time.Second)), false},
		{"exactly at the duration", leaseAt("them:1", t0.Add(-time.Duration(leaseSeconds)*time.Second)), false},
		{"no renew time", &coordinationv1.Lease{Spec: coordinationv1.LeaseSpec{HolderIdentity: ptr("them:1")}}, false},
		{"its own shorter duration", customLease, false},
	} {
		if got := heldByOther(tc.l, t0); got != tc.want {
			t.Errorf("%s: heldByOther = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLeaseSpecNamesThisProcess(t *testing.T) {
	me := holder()
	l := leaseSpec(me, t0)
	if l.HolderIdentity == nil || *l.HolderIdentity != me || me == "" {
		t.Errorf("holder = %v, want %q", l.HolderIdentity, me)
	}
	if l.LeaseDurationSeconds == nil || *l.LeaseDurationSeconds != leaseSeconds {
		t.Errorf("duration = %v", l.LeaseDurationSeconds)
	}
	if l.RenewTime == nil || !l.RenewTime.Time.Equal(t0) {
		t.Errorf("renew time = %v, want %v", l.RenewTime, t0)
	}
}

func TestHolderOfFallsBackWhenAnonymous(t *testing.T) {
	if got := holderOf(&coordinationv1.Lease{}); got != "unknown" {
		t.Errorf("holderOf = %q, want unknown", got)
	}
}

func ptr[T any](v T) *T { return &v }
