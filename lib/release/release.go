// Package release turns the --version a user types into an OpenShift release
// image: a released version, a minor (its latest stable z-stream), a nightly,
// the latest nightly of a minor, or a release image pullspec.
package release

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sebrandon1/go-toolbox/httpx"
	"github.com/sebrandon1/go-toolbox/retry"
)

// Public endpoints; Resolver fields override them in tests.
const (
	DefaultGraphURL   = "https://api.openshift.com/api/upgrades_info/v1/graph"
	DefaultNightlyURL = "https://amd64.ocp.releases.ci.openshift.org/api/v1/releasestream"
	// DefaultNightlyURLARM64 is the arm64 release controller. Its streams carry
	// an -arm64 suffix: 4.22.0-0.nightly-arm64, not 4.22.0-0.nightly.
	DefaultNightlyURLARM64 = "https://arm64.ocp.releases.ci.openshift.org/api/v1/releasestream"
	releaseRepo            = "quay.io/openshift-release-dev/ocp-release"
	nightlyRepo            = "registry.ci.openshift.org/ocp/release"
	// CIRegistry hosts nightlies; pulling them needs credentials for it.
	CIRegistry = "registry.ci.openshift.org"
)

// Architectures vsno can install a vSNO for.
const (
	ArchAMD64 = "amd64"
	ArchARM64 = "arm64"
)

// DefaultArch is the architecture an empty Resolver.Arch means: every host
// before vsno read one.
const DefaultArch = ArchAMD64

// PayloadArch maps a node architecture to the suffix of the release payload's
// tag (and of the agent ISO's file name). Anything else is refused: vsno
// builds amd64 and arm64 payloads only.
func PayloadArch(arch string) (string, error) {
	switch arch {
	case "", ArchAMD64:
		return "x86_64", nil
	case ArchARM64:
		return "aarch64", nil
	}
	return "", fmt.Errorf("unsupported release architecture %q (vsno builds amd64 and arm64 payloads)", arch)
}

// Release is a resolved --version.
type Release struct {
	// Requested is what the user typed.
	Requested string `json:"requested"`
	// Version is the OpenShift version, or "" for a pullspec (known after install).
	Version string `json:"version,omitempty"`
	Image   string `json:"image"`
	Nightly bool   `json:"nightly,omitempty"`
}

// Resolver looks versions up in the OpenShift update graph and the CI release
// controller.
type Resolver struct {
	HTTP       *http.Client
	GraphURL   string
	NightlyURL string
	// Arch is the host node architecture to resolve for — amd64 or arm64; empty
	// means amd64. The payload tag, the update graph's query and the nightly
	// release stream all follow it.
	Arch string
	// RetryDelay is the first backoff before retrying a request that failed
	// in transit or with a 429 or 5xx; 0 is retry's default (1s).
	RetryDelay time.Duration
}

var (
	// A release number has no leading zero: 4.22.022 is not a version.
	reVersion      = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$`)
	reMinor        = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)$`)
	reLatestNightl = regexp.MustCompile(`^(\d+\.\d+)-nightly$`)
	reNightly      = regexp.MustCompile(`^\d+\.\d+\.\d+-0\.nightly-(\d{4}-\d{2}-\d{2}-\d{6})$`)
)

// Forms lists the accepted --version forms, for help and errors.
const Forms = "4.20.46 (a release), 4.20 (its latest stable z-stream), 4.22-nightly (the latest accepted nightly), " +
	"4.22.0-0.nightly-2026-11-10-072952 (a nightly) or a release image pullspec"

// Resolve turns v into a release image.
func (r Resolver) Resolve(ctx context.Context, v string) (Release, error) {
	// A copy-paste often carries a trailing space or newline; it is not part of
	// the version, and "unrecognized --version \"4.22.23 \"" helps nobody.
	v = strings.TrimSpace(v)
	rel := Release{Requested: v}
	arch := r.arch()
	payload, err := PayloadArch(arch)
	if err != nil {
		return rel, err
	}
	switch {
	case strings.ContainsAny(v, "/@"):
		rel.Image = v
		rel.Nightly = strings.HasPrefix(v, CIRegistry+"/")
	case reNightly.MatchString(v):
		// The shape is a nightly's, but "2026-13-99-999999" is not a date: it
		// would resolve to an image that cannot exist, and fail at the pull.
		stamp := reNightly.FindStringSubmatch(v)[1]
		if _, err := time.Parse("2006-01-02-150405", stamp); err != nil {
			return rel, fmt.Errorf("%q is not a nightly: %s is not a date", v, stamp)
		}
		rel.Version, rel.Image, rel.Nightly = v, nightlyRepo+":"+v, true
	case reLatestNightl.MatchString(v):
		name, pullSpec, err := r.latestNightly(ctx, reLatestNightl.FindStringSubmatch(v)[1])
		if err != nil {
			return rel, err
		}
		rel.Version, rel.Image, rel.Nightly = name, pullSpec, true
	case reMinor.MatchString(v):
		versions, err := r.Stable(ctx, v)
		if err != nil {
			return rel, err
		}
		if len(versions) == 0 {
			return rel, fmt.Errorf("no releases in channel stable-%s", v)
		}
		rel.Version = versions[len(versions)-1]
		rel.Image = releaseImage(rel.Version, payload)
	case reVersion.MatchString(v):
		m := reVersion.FindStringSubmatch(v)
		versions, err := r.Stable(ctx, m[1]+"."+m[2])
		if err != nil {
			return rel, err
		}
		if !slices.Contains(versions, v) {
			return rel, fmt.Errorf("%s is not in channel stable-%s.%s; install it from its release image with --version %s",
				v, m[1], m[2], releaseImage(v, payload))
		}
		rel.Version, rel.Image = v, releaseImage(v, payload)
	default:
		return rel, fmt.Errorf("unrecognized --version %q; use %s", v, Forms)
	}
	return rel, nil
}

// IsPullspec reports whether v is a release image reference rather than a
// version Resolve can look up: the form a release that is not in its channel
// yet has to be given as.
func IsPullspec(v string) bool { return strings.ContainsAny(v, "/@") }

// Minor is "4.21" of "4.21.5" or "4.21.0-0.nightly-...", or "" when v has
// no minor.
func Minor(v string) string {
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return ""
	}
	return parts[0] + "." + parts[1]
}

// releaseImage is the payload's pullspec: the version with its architecture
// suffix, x86_64 or aarch64.
func releaseImage(v, payload string) string { return releaseRepo + ":" + v + "-" + payload }

// arch is the architecture to resolve for, with the empty value filled in.
func (r Resolver) arch() string {
	if r.Arch == "" {
		return DefaultArch
	}
	return r.Arch
}

// ResolveArch resolves v for the node architecture arch, leaving r as it is:
// what a caller that learns the architecture at run time — create's node —
// needs.
func (r Resolver) ResolveArch(ctx context.Context, v, arch string) (Release, error) {
	r.Arch = arch
	return r.Resolve(ctx, v)
}

// stable returns the versions in channel stable-<minor>, oldest first.
// Stable lists minor's releases in its stable channel, oldest first.
func (r Resolver) Stable(ctx context.Context, minor string) ([]string, error) {
	u := r.graphURL() + "?" + url.Values{"channel": {"stable-" + minor}, "arch": {r.arch()}}.Encode()
	var g struct {
		Nodes []struct {
			Version string `json:"version"`
		} `json:"nodes"`
	}
	if err := r.get(ctx, u, &g); err != nil {
		return nil, fmt.Errorf("reading channel stable-%s: %w", minor, err)
	}
	var out []string
	for _, n := range g.Nodes {
		if reVersion.MatchString(n.Version) {
			out = append(out, n.Version)
		}
	}
	slices.SortFunc(out, Compare)
	return out, nil
}

// latestNightly returns the latest accepted nightly of minor.
func (r Resolver) latestNightly(ctx context.Context, minor string) (name, pullSpec string, err error) {
	var l struct {
		Name     string `json:"name"`
		PullSpec string `json:"pullSpec"`
	}
	stream := r.streamName(minor)
	if err := r.get(ctx, r.nightlyURL()+"/"+stream+"/latest", &l); err != nil {
		return "", "", fmt.Errorf("finding the latest %s: %w", stream, err)
	}
	if l.Name == "" || l.PullSpec == "" {
		return "", "", fmt.Errorf("no accepted %s release", stream)
	}
	return l.Name, l.PullSpec, nil
}

// maxResponse bounds what get reads: a channel's update graph is a few MiB.
const maxResponse = 64 << 20

func (r Resolver) get(ctx context.Context, u string, into any) error {
	req, err := httpx.NewRequest(ctx, http.MethodGet, u)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	c := r.HTTP
	if c == nil {
		c = httpx.NewHTTPClient(httpx.Options{Timeout: 30 * time.Second}) // with dial and TLS timeouts too
	}
	// A few attempts, with backoff: a blip on the way to the update graph
	// shouldn't fail a create.
	resp, err := retry.Do(ctx, c, req, retry.WithBaseDelay(r.RetryDelay)) //nolint:bodyclose // httpx.HandleResponse closes it
	if err != nil {
		return fmt.Errorf("%s: %w", u, httpx.AsNetworkError(err))
	}
	// Closes the body, turns a non-2xx status into a typed error, and decodes.
	if err := httpx.HandleResponse(resp, into, maxResponse); err != nil {
		return fmt.Errorf("%s: %w", u, err)
	}
	return nil
}

func (r Resolver) graphURL() string {
	if r.GraphURL != "" {
		return r.GraphURL
	}
	return DefaultGraphURL
}

func (r Resolver) nightlyURL() string {
	if r.NightlyURL != "" {
		return r.NightlyURL
	}
	if r.arch() == ArchARM64 {
		return DefaultNightlyURLARM64
	}
	return DefaultNightlyURL
}

// streamName is minor's nightly release-stream name: the release controller
// suffixes the arm64 one, 4.22.0-0.nightly-arm64.
func (r Resolver) streamName(minor string) string {
	if r.arch() == ArchARM64 {
		return minor + ".0-0.nightly-arm64"
	}
	return minor + ".0-0.nightly"
}

// Compare orders x.y.z versions numerically: negative when a is older.
func Compare(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := range min(len(pa), len(pb)) {
		x, _ := strconv.Atoi(pa[i])
		y, _ := strconv.Atoi(pb[i])
		if x != y {
			return x - y
		}
	}
	return len(pa) - len(pb)
}
