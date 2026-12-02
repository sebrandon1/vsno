// Package state stores a vSNO environment's settings and progress in the
// ConfigMap <namespace>/vsno-state, so later commands can find and resume it.
package state

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

const (
	// configMapName holds the state in the environment's namespace.
	configMapName = "vsno-state"
	key           = "state.json"
)

// StageStatus is the outcome of a recorded stage.
type StageStatus string

const (
	Running StageStatus = "running"
	Done    StageStatus = "done"
	Failed  StageStatus = "failed"
)

// Stage is one recorded step, e.g. "setup" succeeded at a time.
type Stage struct {
	Name   string      `json:"name"`
	Status StageStatus `json:"status"`
	Time   time.Time   `json:"time"`
	Detail string      `json:"detail,omitempty"`
}

// State is everything vsno remembers about an environment.
type State struct {
	Node    string `json:"node,omitempty"`
	Disk    string `json:"disk,omitempty"`
	HostDNS string `json:"hostDNS,omitempty"`
	// Services maps a support Service name to its ClusterIP.
	Services map[string]string `json:"services,omitempty"`
	// Versions maps a component (e.g. operator CSV) to its version.
	Versions map[string]string `json:"versions,omitempty"`
	Stages   []Stage           `json:"stages,omitempty"`
	// Syncs records when an image arrived in the environment's registry from
	// another one, by image reference.
	Syncs map[string]Sync `json:"syncs,omitempty"`
	// PreviousDensity is HyperConverged's density settings before setup
	// first changed them, which teardown puts back; nil when setup didn't.
	PreviousDensity *Density `json:"previousDensity,omitempty"`
}

// Sync is when an image came into the environment's registry from another one.
// The image's manifest keeps the upstream build time — rewriting it would
// change the digest — so without this a seed pulled in a minute ago would show
// the age of the image it was copied from.
type Sync struct {
	Ref      string    `json:"ref"`
	Digest   string    `json:"digest,omitempty"`
	SyncedAt time.Time `json:"syncedAt"`
}

// RecordSync notes when ref arrived. The most recent copy wins.
func (s *State) RecordSync(sync Sync) {
	if s.Syncs == nil {
		s.Syncs = map[string]Sync{}
	}
	sync.SyncedAt = sync.SyncedAt.UTC()
	s.Syncs[sync.Ref] = sync
}

// Synced returns when ref arrived, if it was copied in.
func (s *State) Synced(ref string) (Sync, bool) {
	sync, ok := s.Syncs[ref]
	return sync, ok
}

// DropSync forgets ref, once its image is gone.
func (s *State) DropSync(ref string) {
	delete(s.Syncs, ref)
}

// Density is how tightly OpenShift Virtualization packs VMs: memory
// overcommit (each VM's pod requests guest memory ÷ percent/100) and kernel
// samepage merging on one node.
type Density struct {
	// OvercommitPercent is memoryOvercommitPercentage; 0 means unset (100).
	OvercommitPercent int `json:"overcommitPercent,omitempty"`
	// KSMNode is the node KSM is limited to: "" means KSM is off, and
	// KSMEveryNode that it is on everywhere.
	KSMNode string `json:"ksmNode,omitempty"`
}

// KSMEveryNode is Density.KSMNode when KSM is on without a node selector.
const KSMEveryNode = "*"

// String is "memory overcommit 150%, KSM on <node>".
func (d Density) String() string {
	return fmt.Sprintf("memory overcommit %d%%, KSM %s", d.Percent(), d.KSMText())
}

// KSMText is "off", "on <node>", or "on (every node)".
func (d Density) KSMText() string {
	switch d.KSMNode {
	case "":
		return "off"
	case KSMEveryNode:
		return "on (every node)"
	}
	return "on " + d.KSMNode
}

// Percent is the overcommit percentage in effect: 100 when unset.
func (d Density) Percent() int {
	if d.OvercommitPercent <= 0 {
		return 100
	}
	return d.OvercommitPercent
}

// maxStages bounds the history kept in the ConfigMap.
const maxStages = 50

// Record appends a stage, keeping the most recent maxStages.
func (s *State) Record(name string, status StageStatus, detail string, now time.Time) {
	s.Stages = append(s.Stages, Stage{Name: name, Status: status, Time: now.UTC(), Detail: detail})
	if n := len(s.Stages); n > maxStages {
		s.Stages = s.Stages[n-maxStages:]
	}
}

// Last returns the most recent stage with this name, if any.
func (s *State) Last(name string) (Stage, bool) {
	for i := len(s.Stages) - 1; i >= 0; i-- {
		if s.Stages[i].Name == name {
			return s.Stages[i], true
		}
	}
	return Stage{}, false
}

// Load reads the state. A missing ConfigMap (or namespace) returns an empty
// State and found=false.
func Load(ctx context.Context, kube kubernetes.Interface, ns string) (*State, bool, error) {
	st, _, found, err := load(ctx, kube, ns)
	return st, found, err
}

// load reads the state and the ConfigMap it came from, so a writer can save
// back onto the object it read. A missing ConfigMap is an empty State.
func load(ctx context.Context, kube kubernetes.Interface, ns string) (st *State, cm *corev1.ConfigMap, found bool, err error) {
	cm, found, err = readConfigMap(ctx, kube, ns)
	if err != nil {
		return nil, nil, false, fmt.Errorf("reading %s/%s: %w", ns, configMapName, err)
	}
	if !found {
		return &State{}, nil, false, nil
	}
	if st, err = decode(cm); err != nil {
		return nil, nil, true, fmt.Errorf("parsing %s/%s: %w", ns, configMapName, err)
	}
	return st, cm, true, nil
}

// readConfigMap reads the state ConfigMap without decoding it. found is false
// when it does not exist yet.
func readConfigMap(ctx context.Context, kube kubernetes.Interface, ns string) (*corev1.ConfigMap, bool, error) {
	cm, err := kube.CoreV1().ConfigMaps(ns).Get(ctx, configMapName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return cm, true, nil
}

// decode parses the state a ConfigMap holds.
func decode(cm *corev1.ConfigMap) (*State, error) {
	st := &State{}
	if err := json.Unmarshal([]byte(cm.Data[key]), st); err != nil {
		return nil, err
	}
	return st, nil
}

// Save writes the state, creating the ConfigMap if needed. Two writers that
// each save a whole State still resolve last-writer-wins; a writer that edits
// fields another writer also touches must use Mutate.
func Save(ctx context.Context, kube kubernetes.Interface, ns string, st *State) error {
	return retry.OnError(retry.DefaultRetry, retriable, func() error {
		cm, found, err := readConfigMap(ctx, kube, ns)
		if err != nil {
			return wrap(err, ns)
		}
		return write(ctx, kube, ns, st, cm, found)
	})
}

// Mutate loads the state, lets change edit it, and saves it, retrying when
// another writer changed it in between. change runs on a freshly loaded State
// on every attempt, so it must be pure over State: capture anything else it
// needs (a time, a plan key) before calling.
func Mutate(ctx context.Context, kube kubernetes.Interface, ns string, change func(*State)) error {
	return retry.OnError(mutateBackoff, retriable, func() error {
		st, cm, found, err := load(ctx, kube, ns)
		if err != nil {
			return err
		}
		change(st)
		return write(ctx, kube, ns, st, cm, found)
	})
}

// mutateBackoff bounds the retry loop in Mutate. The state ConfigMap is one per
// environment, so concurrent writers converge in a few rounds; this only stops
// a pathological storm. DefaultRetry (five tries inside ~0.3s) is too short for
// a real apiserver: eight writers racing to create the ConfigMap exhaust it,
// and one of them reports a Conflict instead of merging.
var mutateBackoff = wait.Backoff{
	Duration: 10 * time.Millisecond,
	Factor:   1.5,
	Steps:    12,
	Cap:      time.Second,
}

// retriable covers the two ways a write loses a race: an Update on a stale
// resourceVersion (Conflict) and a Create that another writer won (AlreadyExists).
func retriable(err error) bool {
	return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
}

// write saves st onto the ConfigMap cm the caller read. Writing back onto that
// object is what makes Mutate's retry loop work: a fresh Get here would take a
// newer resourceVersion and then store state decoded from an older one, so the
// Update would succeed and silently drop the field another writer had added.
func write(ctx context.Context, kube kubernetes.Interface, ns string, st *State, cm *corev1.ConfigMap, found bool) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	cms := kube.CoreV1().ConfigMaps(ns)
	if !found {
		_, err = cms.Create(ctx, &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: configMapName, Namespace: ns, Labels: map[string]string{"app.kubernetes.io/managed-by": "vsno"}},
			Data:       map[string]string{key: string(b)},
		}, metav1.CreateOptions{})
		return wrap(err, ns)
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	cm.Data[key] = string(b)
	_, err = cms.Update(ctx, cm, metav1.UpdateOptions{})
	return wrap(err, ns)
}

func wrap(err error, ns string) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("writing %s/%s: %w", ns, configMapName, err)
}
