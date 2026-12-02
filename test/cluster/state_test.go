//go:build cluster

package cluster

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/sebrandon1/vsno/lib/state"
)

// TestStateMutateMergesConcurrentWriters is the merge contract `lib/state`
// exists for: writers that touch different fields must all survive. The unit
// tests simulate the conflict with a canned 409; a real apiserver derives
// resourceVersion itself, so only here does the retry loop meet a genuine
// conflict, including the race where several writers create the ConfigMap at
// once.
func TestStateMutateMergesConcurrentWriters(t *testing.T) {
	ctx := ctxFor(t)
	c := newClients(t)
	ns := newNamespace(t, c)

	const writers = 8
	names := make([]string, writers)
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := range writers {
		names[i] = fmt.Sprintf("writer-%02d", i)
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			errs <- state.Mutate(ctx, c.Kube, ns, func(st *state.State) {
				st.Record(name, state.Done, "", time.Now())
			})
		}(names[i])
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a concurrent Mutate failed: %v", err)
		}
	}

	st, found, err := state.Load(ctx, c.Kube, ns)
	if err != nil {
		t.Fatalf("loading the state: %v", err)
	}
	if !found {
		t.Fatal("the state ConfigMap does not exist after its writers finished")
	}
	for _, name := range names {
		if _, ok := st.Last(name); !ok {
			t.Errorf("%s lost its write; stages kept: %v", name, stageNames(st.Stages))
		}
	}
}

// TestStateSaveIsLastWriterWins is the other half of the contract: Save writes
// a whole state, so two of them do not merge.
func TestStateSaveIsLastWriterWins(t *testing.T) {
	ctx := ctxFor(t)
	c := newClients(t)
	ns := newNamespace(t, c)

	first := &state.State{Node: "node-a"}
	if err := state.Save(ctx, c.Kube, ns, first); err != nil {
		t.Fatalf("saving the first state: %v", err)
	}
	second := &state.State{Node: "node-b"}
	if err := state.Save(ctx, c.Kube, ns, second); err != nil {
		t.Fatalf("saving the second state: %v", err)
	}
	st, found, err := state.Load(ctx, c.Kube, ns)
	if err != nil || !found {
		t.Fatalf("loading the state: found=%v err=%v", found, err)
	}
	if st.Node != "node-b" {
		t.Fatalf("state.Node = %q, want the last Save to win (node-b)", st.Node)
	}
}

func stageNames(stages []state.Stage) []string {
	out := make([]string, 0, len(stages))
	for _, s := range stages {
		out = append(out, s.Name)
	}
	return out
}
