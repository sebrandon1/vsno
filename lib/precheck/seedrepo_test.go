package precheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// repoPrefix names the login host in the "no push credentials" hint, so a
// registry with a port must keep it and a tag must go.
func TestRepoPrefix(t *testing.T) {
	for _, tc := range []struct {
		repo, want string
	}{
		{"quay.io/me/ibu-seed:4.22", "quay.io/me/ibu-seed"},
		{"quay.io/me/ibu-seed", "quay.io/me/ibu-seed"},
		{"registry.example.com:5000/team/repo", "registry.example.com:5000/team/repo"},
		{"registry.example.com:5000/team/repo:v2", "registry.example.com:5000/team/repo"},
		{"localhost:5000/x", "localhost:5000/x"},
	} {
		if got := repoPrefix(tc.repo); got != tc.want {
			t.Errorf("repoPrefix(%q) = %q, want %q", tc.repo, got, tc.want)
		}
	}
}

// writeAuth writes a podman-style auth file whose key covers host.
func writeAuth(t *testing.T, host string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "auth.json")
	body := `{"auths":{"` + host + `":{"auth":"dTpw"}}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// checkSeedRepo's three outcomes: the in-cluster default, no credentials with
// the login host in the hint, and credentials found.
func TestCheckSeedRepo(t *testing.T) {
	t.Run("default registry", func(t *testing.T) {
		r := &Report{}
		e := &Env{}
		e.checkSeedRepo(r, Requirements{})
		if len(r.Results) != 1 {
			t.Fatalf("results = %+v", r.Results)
		}
		got := r.Results[0]
		if got.Check != "Seed registry" || got.Status != Info {
			t.Errorf("row = %+v, want an info row", got)
		}
		if !strings.Contains(got.Detail, "in-cluster registry") {
			t.Errorf("detail = %q", got.Detail)
		}
	})

	t.Run("missing credentials", func(t *testing.T) {
		r := &Report{}
		e := &Env{AuthFiles: []string{filepath.Join(t.TempDir(), "nothing.json")}}
		repo := "registry.example.com:5000/team/ibu-seed:4.22"
		e.checkSeedRepo(r, Requirements{SeedRepo: repo})
		if len(r.Results) != 1 {
			t.Fatalf("results = %+v", r.Results)
		}
		got := r.Results[0]
		if got.Status != Warn || !strings.Contains(got.Detail, repo) {
			t.Errorf("row = %+v, want a warning naming %s", got, repo)
		}
		// repoPrefix drops the tag and keeps the path and port, so the hint
		// names the repo it is about rather than the bare host.
		want := "podman login registry.example.com:5000/team/ibu-seed`"
		if !strings.Contains(got.Hint, want) {
			t.Errorf("hint = %q, want it to contain %q", got.Hint, want)
		}
	})

	t.Run("credentials found", func(t *testing.T) {
		file := writeAuth(t, "registry.example.com:5000")
		r := &Report{}
		e := &Env{AuthFiles: []string{file}}
		repo := "registry.example.com:5000/team/ibu-seed:4.22"
		e.checkSeedRepo(r, Requirements{SeedRepo: repo})
		if len(r.Results) != 1 {
			t.Fatalf("results = %+v", r.Results)
		}
		got := r.Results[0]
		if got.Status != Pass {
			t.Errorf("status = %s, want pass: %+v", got.Status, got)
		}
		for _, want := range []string{repo, "registry.example.com:5000", file} {
			if !strings.Contains(got.Detail, want) {
				t.Errorf("detail = %q, want it to contain %q", got.Detail, want)
			}
		}
	})
}
