package release

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sebrandon1/go-toolbox/httpx"
)

// server fakes the update graph (stable-4.20 only) and the release controller (4.22 only).
func server(t *testing.T) Resolver {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/graph", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("channel") != "stable-4.20" || !slices.Contains([]string{"amd64", "arm64"}, r.URL.Query().Get("arch")) {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"nodes":[{"version":"4.20.9"},{"version":"4.20.46"},{"version":"4.20.10"},{"version":"4.19.30"},{"version":"4.20.0-rc.1"}]}`)
	})
	mux.HandleFunc("/streams/4.22.0-0.nightly/latest", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"name":"4.22.0-0.nightly-2026-11-10-072952","pullSpec":"registry.ci.openshift.org/ocp/release:4.22.0-0.nightly-2026-11-10-072952"}`)
	})
	mux.HandleFunc("/streams/4.23.0-0.nightly/latest", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{}`) })
	mux.HandleFunc("/streams/4.22.0-0.nightly-arm64/latest", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"name":"4.22.0-0.nightly-arm64-2026-11-30-124030","pullSpec":"registry.ci.openshift.org/ocp/release:4.22.0-0.nightly-arm64-2026-11-30-124030"}`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return Resolver{HTTP: srv.Client(), GraphURL: srv.URL + "/graph", NightlyURL: srv.URL + "/streams"}
}

func TestResolve(t *testing.T) {
	r := server(t)
	for _, c := range []struct {
		in   string
		want Release
	}{
		{"4.20", Release{Version: "4.20.46", Image: "quay.io/openshift-release-dev/ocp-release:4.20.46-x86_64"}},
		{"4.20.10", Release{Version: "4.20.10", Image: "quay.io/openshift-release-dev/ocp-release:4.20.10-x86_64"}},
		{"4.22-nightly", Release{Version: "4.22.0-0.nightly-2026-11-10-072952", Image: "registry.ci.openshift.org/ocp/release:4.22.0-0.nightly-2026-11-10-072952", Nightly: true}},
		{"4.22.0-0.nightly-2026-11-01-000000", Release{Version: "4.22.0-0.nightly-2026-11-01-000000", Image: "registry.ci.openshift.org/ocp/release:4.22.0-0.nightly-2026-11-01-000000", Nightly: true}},
		{"quay.io/example/release@sha256:abc", Release{Image: "quay.io/example/release@sha256:abc"}},
		{"registry.ci.openshift.org/ocp/release:4.22.0-ec.1", Release{Image: "registry.ci.openshift.org/ocp/release:4.22.0-ec.1", Nightly: true}},
	} {
		t.Run(c.in, func(t *testing.T) {
			got, err := r.Resolve(context.Background(), c.in)
			c.want.Requested = c.in
			if err != nil || got != c.want {
				t.Errorf("Resolve(%q) = %+v, %v; want %+v", c.in, got, err, c.want)
			}
		})
	}
}

func TestResolveErrors(t *testing.T) {
	r := server(t)
	for in, want := range map[string]string{
		"4.20.99":      "not in channel stable-4.20",
		"4.21":         "reading channel stable-4.21",
		"4.21.3":       "reading channel stable-4.21",
		"4.23-nightly": "no accepted 4.23.0-0.nightly",
		"4.24-nightly": "finding the latest 4.24.0-0.nightly",
		"latest":       "unrecognized --version",
		"4":            "unrecognized --version",
	} {
		if _, err := r.Resolve(context.Background(), in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Resolve(%q) err = %v, want %q", in, err, want)
		}
	}
}

func TestResolveOutsideChannelNamesThePullspec(t *testing.T) {
	r := server(t)
	_, err := r.Resolve(context.Background(), "4.20.99")
	if err == nil {
		t.Fatal("4.20.99 resolved, want an error")
	}
	want := "--version quay.io/openshift-release-dev/ocp-release:4.20.99-x86_64"
	if !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want it to contain %q", err, want)
	}
}

func TestResolveEmptyChannel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"nodes":[]}`) }))
	defer srv.Close()
	r := Resolver{GraphURL: srv.URL}
	if _, err := r.Resolve(context.Background(), "4.20"); err == nil || !strings.Contains(err.Error(), "no releases in channel stable-4.20") {
		t.Errorf("err = %v", err)
	}
}

func TestDefaults(t *testing.T) {
	var r Resolver
	if r.graphURL() != DefaultGraphURL || r.nightlyURL() != DefaultNightlyURL {
		t.Error("empty Resolver must use the public endpoints")
	}
	r.Arch = ArchARM64
	if r.nightlyURL() != DefaultNightlyURLARM64 {
		t.Errorf("arm64 Resolver's nightly URL = %q, want %q", r.nightlyURL(), DefaultNightlyURLARM64)
	}
}

func TestResolveARM64(t *testing.T) {
	r := server(t)
	r.Arch = ArchARM64
	for in, want := range map[string]string{
		"4.20":         "quay.io/openshift-release-dev/ocp-release:4.20.46-aarch64",
		"4.20.10":      "quay.io/openshift-release-dev/ocp-release:4.20.10-aarch64",
		"4.22-nightly": "registry.ci.openshift.org/ocp/release:4.22.0-0.nightly-arm64-2026-11-30-124030",
	} {
		got, err := r.Resolve(context.Background(), in)
		if err != nil || got.Image != want {
			t.Errorf("Resolve(%q) = %q, %v; want image %q", in, got.Image, err, want)
		}
	}
	// A version outside the channel still names the arm64 pullspec.
	_, err := r.Resolve(context.Background(), "4.20.99")
	if err == nil || !strings.Contains(err.Error(), "ocp-release:4.20.99-aarch64") {
		t.Errorf("err = %v, want it to name the aarch64 pullspec", err)
	}
}

func TestResolveArch(t *testing.T) {
	r := server(t)
	rel, err := r.ResolveArch(context.Background(), "4.20.10", ArchARM64)
	if err != nil || rel.Image != "quay.io/openshift-release-dev/ocp-release:4.20.10-aarch64" {
		t.Errorf("ResolveArch = %+v, %v", rel, err)
	}
	if r.Arch != "" {
		t.Errorf("ResolveArch changed the resolver's Arch to %q; it must resolve a copy", r.Arch)
	}
}

func TestResolveUnsupportedArch(t *testing.T) {
	r := server(t)
	r.Arch = "s390x"
	if _, err := r.Resolve(context.Background(), "4.20.46"); err == nil || !strings.Contains(err.Error(), `unsupported release architecture "s390x"`) {
		t.Errorf("err = %v, want an unsupported-architecture error", err)
	}
}

func TestPayloadArch(t *testing.T) {
	for arch, want := range map[string]string{"": "x86_64", ArchAMD64: "x86_64", ArchARM64: "aarch64"} {
		got, err := PayloadArch(arch)
		if err != nil || got != want {
			t.Errorf("PayloadArch(%q) = %q, %v; want %q", arch, got, err, want)
		}
	}
	if _, err := PayloadArch("ppc64le"); err == nil {
		t.Error("PayloadArch(\"ppc64le\") = nil error, want one")
	}
}

func TestMinor(t *testing.T) {
	for v, want := range map[string]string{"4.21.5": "4.21", "4.22.0-0.nightly-2026-11-03": "4.22", "5": "", "": ""} {
		if got := Minor(v); got != want {
			t.Errorf("Minor(%q) = %q, want %q", v, got, want)
		}
	}
}

// A failed request names the URL and keeps httpx's typed error.
func TestGetErrors(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		status int
		is     func(error) bool
		want   string
	}{
		{http.StatusInternalServerError, httpx.IsHTTPError, "http error 500"},
		{http.StatusNotFound, httpx.IsNotFound, "not found"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(c.status) }))
		r := Resolver{HTTP: srv.Client(), GraphURL: srv.URL + "/graph", RetryDelay: time.Millisecond}
		var out struct{}
		err := r.get(ctx, srv.URL+"/graph", &out)
		srv.Close()
		if err == nil || !c.is(err) || !strings.Contains(err.Error(), srv.URL+"/graph") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("HTTP %d: %v", c.status, err)
		}
	}
	// Nothing listening: a network error, still naming the URL.
	srv := httptest.NewServer(http.NotFoundHandler())
	u := srv.URL + "/graph"
	srv.Close()
	if err := (Resolver{RetryDelay: time.Millisecond}).get(ctx, u, &struct{}{}); err == nil || !httpx.IsNetworkError(err) || !strings.Contains(err.Error(), u) {
		t.Errorf("closed server: %v", err)
	}
}

// A malformed URL fails before any request, and a body past maxResponse is
// refused rather than read whole.
func TestGetBadURLAndOversizeBody(t *testing.T) {
	ctx := context.Background()
	if err := (Resolver{}).get(ctx, "http://bad host/graph", &struct{}{}); err == nil {
		t.Error("bad URL: want an error")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"nodes":[`))
		_, _ = w.Write(bytes.Repeat([]byte(" "), maxResponse))
		_, _ = w.Write([]byte(`]}`))
	}))
	defer srv.Close()
	var out struct{}
	if err := (Resolver{HTTP: srv.Client()}).get(ctx, srv.URL+"/graph", &out); err == nil || !strings.Contains(err.Error(), srv.URL+"/graph") {
		t.Errorf("oversize body: %v", err)
	}
}

// A request that fails in transit or with a 5xx is tried again, so a blip on
// the way to the update graph doesn't fail a create.
func TestGetRetries(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if n++; n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"nodes":[]}`)
	}))
	defer srv.Close()
	var out struct {
		Nodes []any `json:"nodes"`
	}
	if err := (Resolver{HTTP: srv.Client(), RetryDelay: time.Millisecond}).get(context.Background(), srv.URL+"/graph", &out); err != nil || n != 3 {
		t.Errorf("after two 503s: %v, %d request(s)", err, n)
	}
}

func TestIsPullspec(t *testing.T) {
	for _, c := range []struct {
		in   string
		want bool
	}{
		{"quay.io/openshift-release-dev/ocp-release:4.22.23-x86_64", true},
		{"registry.example.com:5000/release@sha256:abc", true},
		{"4.22.23", false},
		{"4.22", false},
		{"4.22-nightly", false},
		{"4.22.0-0.nightly-2026-11-03-073516", false},
	} {
		if got := IsPullspec(c.in); got != c.want {
			t.Errorf("IsPullspec(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// A copy-paste often carries a space or newline; the version still resolves.
func TestResolveTrimsWhitespace(t *testing.T) {
	r := server(t)
	for _, in := range []string{"4.20.10 ", " 4.20.10", "4.20.10\n", "\t4.20.10"} {
		got, err := r.Resolve(context.Background(), in)
		if err != nil || got.Version != "4.20.10" {
			t.Errorf("Resolve(%q) = %+v, %v", in, got, err)
		}
		if got.Requested != "4.20.10" {
			t.Errorf("Resolve(%q) kept the whitespace in Requested: %q", in, got.Requested)
		}
	}
}

// A version that cannot exist is refused before it becomes an image reference.
func TestResolveRefusesImpossibleVersions(t *testing.T) {
	r := server(t)
	for _, c := range []struct{ in, want string }{
		{"4.22.0-0.nightly-2026-13-99-999999", "is not a date"},
		{"4.22.0-0.nightly-2026-02-30-120000", "is not a date"},
		{"4.22.0-0.nightly-2026-11-10-999999", "is not a date"},
		{"4.22.022", "unrecognized --version"},
		{"4.022.2", "unrecognized --version"},
		{"4.22.023", "unrecognized --version"},
	} {
		if _, err := r.Resolve(context.Background(), c.in); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Resolve(%q) err = %v, want %q", c.in, err, c.want)
		}
	}
	// A real nightly still resolves.
	if rel, err := r.Resolve(context.Background(), "4.22.0-0.nightly-2026-11-01-000000"); err != nil || !rel.Nightly {
		t.Errorf("real nightly: %+v, %v", rel, err)
	}
}
