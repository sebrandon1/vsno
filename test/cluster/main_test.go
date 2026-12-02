//go:build cluster

// Package cluster tests vsno against a real API server. Every other test in
// this repository drives a fake client: fakes model objects well and
// server-side apply badly, because managed fields only exist on a real
// apiserver. These tests cover the contracts that need one.
//
// They are behind the "cluster" build tag so `go test ./...` and default CI
// stay cluster-free. Run them with `make test-cluster` against a kubeconfig in
// $KUBECONFIG (or ~/.kube/config). They work on a stock Kubernetes cluster
// (kind) and add OpenShift-only cases when the cluster answers for
// config.openshift.io/v1; a case that needs a CRD the cluster does not have
// skips with the reason instead of failing.
package cluster

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"

	"github.com/sebrandon1/vsno/lib/kube"
)

// testTimeout bounds every cluster test: a healthy apiserver answers in
// milliseconds, and a hung one should fail the run rather than the job.
const testTimeout = 2 * time.Minute

// crdGVR is where a CRD is read back from.
var crdGVR = schema.GroupVersionResource{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}

var (
	// vsno is the binary under test, built once by TestMain.
	vsno string
	// root is the repository root, the working directory for the build.
	root string
)

func TestMain(m *testing.M) {
	dir, code := build()
	if code == 0 {
		code = m.Run()
	}
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// build compiles the binary into a temp dir and returns that dir and the exit
// code to use when it cannot. It mirrors test/integration: the CLI contracts
// are only observable through a process.
func build() (string, int) {
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return "", 1
	}
	root = filepath.Clean(filepath.Join(wd, "..", ".."))
	dir, err := os.MkdirTemp("", "vsno-cluster-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return "", 1
	}
	vsno = filepath.Join(dir, "vsno")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", vsno, ".")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "building vsno: %v\n%s", err, out)
		return dir, 1
	}
	return dir, 0
}

// kubeconfigPath is the file the CLI is pointed at: $KUBECONFIG (first entry,
// as kubectl uses) or ~/.kube/config.
func kubeconfigPath() string {
	if p := os.Getenv("KUBECONFIG"); p != "" {
		return strings.Split(p, string(os.PathListSeparator))[0]
	}
	return filepath.Join(os.Getenv("HOME"), ".kube", "config")
}

// newClients connects to the cluster the tests run against.
func newClients(t *testing.T) *kube.Clients {
	t.Helper()
	c, err := kube.New(kubeconfigPath(), "")
	if err != nil {
		t.Fatalf("connecting to the cluster (KUBECONFIG=%s): %v", kubeconfigPath(), err)
	}
	return c
}

// ctxFor bounds one test, canceling when it ends.
func ctxFor(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	t.Cleanup(cancel)
	return ctx
}

// newNamespace creates a namespace for one test and deletes it afterwards.
func newNamespace(t *testing.T, c *kube.Clients) string {
	t.Helper()
	ctx := ctxFor(t)
	name := "vsno-test-" + randomSuffix(t)
	if _, err := c.Kube.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("creating namespace %s: %v", name, err)
	}
	t.Cleanup(func() {
		// The namespace may already be gone if a test deleted it.
		_ = c.Kube.CoreV1().Namespaces().Delete(context.Background(), name, metav1.DeleteOptions{})
	})
	return name
}

// discoveryClient is the discovery client the SSA applier needs.
func discoveryClient(t *testing.T, c *kube.Clients) discovery.DiscoveryInterface {
	t.Helper()
	d, err := discovery.NewDiscoveryClientForConfig(c.Config)
	if err != nil {
		t.Fatalf("creating discovery client: %v", err)
	}
	return d
}

// requireOpenShift skips the calling test on a cluster that is not OpenShift.
func requireOpenShift(t *testing.T, c *kube.Clients) {
	t.Helper()
	if _, err := discoveryClient(t, c).ServerResourcesForGroupVersion("config.openshift.io/v1"); err != nil {
		t.Skipf("not an OpenShift cluster: %v", err)
	}
}

// requireCRD skips the calling test when the cluster does not have the CRD, so
// a case that needs an operator stays honest about not having run.
func requireCRD(t *testing.T, c *kube.Clients, name string) {
	t.Helper()
	if _, err := c.Dyn.Resource(crdGVR).Get(context.Background(), name, metav1.GetOptions{}); err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
			t.Skipf("the cluster does not have the %s CRD", name)
		}
		t.Fatalf("reading the %s CRD: %v", name, err)
	}
}

// runVSNO runs the built binary and returns what it wrote and how it exited.
func runVSNO(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, vsno, args...)
	cmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfigPath(), "NO_COLOR=1")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exit):
		code = exit.ExitCode()
	default:
		t.Fatalf("running vsno %s: %v", strings.Join(args, " "), err)
	}
	return out.String(), errb.String(), code
}

// randomSuffix is a short hex string, so test namespaces do not collide even
// when two runs share a cluster.
func randomSuffix(t *testing.T) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("random suffix: %v", err)
	}
	return hex.EncodeToString(b)
}
