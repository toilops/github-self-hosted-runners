package image

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/github"
)

type fakeDocker struct {
	images     map[string]map[string]string // ref -> labels
	builds     []string
	dockerfile string
	contextDir string
	args       map[string]string
	failBuild  string // tags with this suffix fail to build
}

func newFakeDocker() *fakeDocker { return &fakeDocker{images: map[string]map[string]string{}} }

func (f *fakeDocker) ImageInspect(_ context.Context, ref string) (string, map[string]string, bool, error) {
	l, ok := f.images[ref]
	return "sha256:" + ref, l, ok, nil
}
func (f *fakeDocker) Build(_ context.Context, tag string, df []byte, dir string, args, labels map[string]string, _ io.Writer) error {
	if f.failBuild != "" && strings.HasSuffix(tag, f.failBuild) {
		return errors.New("toomanyrequests")
	}
	f.builds = append(f.builds, tag)
	f.dockerfile, f.contextDir, f.args = string(df), dir, args
	f.images[tag] = labels
	return nil
}
func (f *fakeDocker) Tag(_ context.Context, src, dst string) error {
	f.images[dst] = f.images[src]
	return nil
}
func (f *fakeDocker) ManagedImages(context.Context, string) ([]string, error) {
	var refs []string
	for r, l := range f.images {
		if l[LabelManaged] == "true" {
			refs = append(refs, r)
		}
	}
	return refs, nil
}
func (f *fakeDocker) RemoveImage(_ context.Context, ref string) error {
	delete(f.images, ref)
	return nil
}

type fakeVersions struct{ tags []string }

func (v fakeVersions) Versions(context.Context) ([]string, error) { return v.tags, nil }
func (v fakeVersions) Digest(context.Context, string) (string, error) {
	return "sha256:" + strings.Repeat("ab", 32), nil
}

type fakeReleases map[string]*github.Release

func (r fakeReleases) ReleaseByTag(_ context.Context, _, tag string) (*github.Release, error) {
	if rel, ok := r[tag]; ok {
		return rel, nil
	}
	return nil, errors.New("404 Not Found")
}

func newManager(d *fakeDocker) *Manager {
	return &Manager{Docker: d, Versions: fakeVersions{}, Name: "localhost/ghsr-runner", Out: io.Discard}
}

func TestEmbeddedDockerfile(t *testing.T) {
	if v := EmbeddedVersion(); !semverRE.MatchString(v) {
		t.Fatalf("embedded Dockerfile version %q", v)
	}
	s := string(embedded)
	for _, want := range []string{"iptables", "apt-get purge -y sudo", "COPY --chmod=0755 <<'EOF' /usr/local/bin/ghsr-entrypoint", "USER runner"} {
		if !strings.Contains(s, want) {
			t.Errorf("embedded Dockerfile lacks %q", want)
		}
	}
	if strings.Contains(s, "\nCOPY entrypoint") || strings.Contains(s, "ADD ") {
		t.Error("embedded Dockerfile must not need a build context")
	}
}

func TestBuildPinsVersionAndIsIdempotent(t *testing.T) {
	d := newFakeDocker()
	m := newManager(d)
	ctx := context.Background()
	built, err := m.Ensure(ctx, "2.400.0")
	if err != nil || !built {
		t.Fatalf("first Ensure: %v %v", built, err)
	}
	if !strings.Contains(d.dockerfile, "\nFROM ghcr.io/actions/actions-runner:2.400.0@sha256:abab") || strings.Count(d.dockerfile, "\nFROM ") != 1 || d.contextDir != "" {
		t.Errorf("FROM not rewritten (or a context was sent):\n%s", d.dockerfile)
	}
	info, _ := m.CurrentInfo(ctx)
	if info[LabelRunnerVersion] != "2.400.0" || !strings.HasPrefix(info[LabelBaseDigest], "sha256:abab") {
		t.Errorf("labels %v", info)
	}
	if id, err := m.Resolve(ctx); err != nil || id == "" {
		t.Errorf("Resolve: %q %v", id, err)
	}
	if built, _ := m.Ensure(ctx, "2.400.0"); built {
		t.Error("rebuilt an up-to-date image")
	}
	if built, _ := m.Ensure(ctx, "2.401.0"); !built {
		t.Error("did not rebuild for a new version")
	}
	d.images["localhost/ghsr-runner:mine"] = map[string]string{} // not ghsr's
	removed, _ := m.Prune(ctx)
	if len(removed) != 1 || removed[0] != "localhost/ghsr-runner:2.400.0" {
		t.Errorf("prune removed %v", removed)
	}
	if _, ok := d.images["localhost/ghsr-runner:mine"]; !ok {
		t.Error("prune removed an image ghsr didn't build")
	}
}

func TestResolveRefusesForeignImage(t *testing.T) {
	d := newFakeDocker()
	m := newManager(d)
	if _, err := m.Resolve(context.Background()); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("missing image: %v", err)
	}
	d.images[m.Current()] = map[string]string{"maintainer": "someone"}
	if _, err := m.Resolve(context.Background()); err == nil || !strings.Contains(err.Error(), "not built by ghsr") {
		t.Errorf("foreign image: %v", err)
	}
}

func TestEmbeddedVersionNeedsNoRegistry(t *testing.T) {
	m := &Manager{Docker: newFakeDocker(), Name: "localhost/ghsr-runner", Out: io.Discard} // no Versions
	if err := m.Build(context.Background(), EmbeddedVersion()); err != nil {
		t.Fatal(err)
	}
}

func TestExtraBuiltInOneBuild(t *testing.T) {
	dir := t.TempDir()
	extra := filepath.Join(dir, "runner.Dockerfile")
	os.WriteFile(extra, []byte("# my tools\nARG GHSR_BASE\nARG TF=1.9.0\nFROM ${GHSR_BASE}\nRUN echo $TF\n"), 0o644)
	d := newFakeDocker()
	m := newManager(d)
	m.Extra = extra
	ctx := context.Background()
	if _, err := m.Ensure(ctx, "2.400.0"); err != nil {
		t.Fatal(err)
	}
	if len(d.builds) != 1 || d.contextDir != dir || d.args["GHSR_BASE"] != "ghsr-base" {
		t.Fatalf("builds %v dir %q args %v", d.builds, d.contextDir, d.args)
	}
	df := d.dockerfile
	if !strings.HasPrefix(df, "ARG GHSR_BASE=ghsr-base\n# my tools\nARG TF=1.9.0\n") {
		t.Errorf("global ARGs not hoisted:\n%s", df[:200])
	}
	if strings.Count(df, "ARG GHSR_BASE") != 1 {
		t.Error("duplicate ARG GHSR_BASE")
	}
	if i, j := strings.Index(df, " AS ghsr-base"), strings.Index(df, "FROM ${GHSR_BASE}"); i < 0 || j < i {
		t.Errorf("extra stage must follow the ghsr-base stage:\n%s", df)
	}
	os.WriteFile(extra, []byte("ARG GHSR_BASE\nFROM ${GHSR_BASE}\nRUN echo changed\n"), 0o644)
	if why, _ := m.Stale(ctx, "2.400.0"); !strings.Contains(why, "extra") {
		t.Errorf("changed extra not detected: %q", why)
	}
	os.WriteFile(extra, []byte("FROM ubuntu\n"), 0o644)
	if _, err := m.Stale(ctx, "2.400.0"); err == nil {
		t.Error("extra without FROM ${GHSR_BASE} accepted")
	}
}

func TestDindBuiltWithRunner(t *testing.T) {
	d := newFakeDocker()
	m := newManager(d)
	ctx := context.Background()
	if _, err := m.Ensure(ctx, "2.400.0"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.ResolveDind(ctx); err == nil {
		t.Error("sidecar image built without a pool that uses it")
	}
	// Turning docker: dind on later builds it, once.
	m.Dind = true
	if built, err := m.Ensure(ctx, "2.400.0"); err != nil || !built {
		t.Fatalf("Ensure: %v %v", built, err)
	}
	if built, _ := m.Ensure(ctx, "2.400.0"); built {
		t.Error("rebuilt up-to-date images")
	}
	if r, sc, err := m.ResolveDind(ctx); err != nil || r != "sha256:localhost/ghsr-runner:2.400.0" || sc != "sha256:localhost/ghsr-runner:current-dind" {
		t.Errorf("ResolveDind: %q %q %v", r, sc, err)
	}
	if !strings.Contains(d.dockerfile, "\nFROM ghcr.io/actions/actions-runner:2.400.0@sha256:abab") || !regexp.MustCompile(`(?m)^FROM docker\.io/library/docker:\S+@sha256:[0-9a-f]{64} AS`).MatchString(d.dockerfile) || !strings.HasPrefix(d.dockerfile, "ARG GHSR_BASE=ghsr-base\n") {
		t.Errorf("sidecar Dockerfile:\n%s", d.dockerfile)
	}
	// A sidecar build that fails doesn't hold back the runner image, and
	// Docker jobs keep the pair that works.
	d.failBuild = "-dind"
	if _, err := m.Ensure(ctx, "2.401.0"); err == nil {
		t.Fatal("sidecar build failure not reported")
	}
	if v, _ := m.CurrentVersion(ctx); v != "2.401.0" {
		t.Errorf("runner image held back at %s", v)
	}
	if removed, _ := m.Prune(ctx); len(removed) != 0 {
		t.Errorf("prune removed the pair in use: %v", removed)
	}
	if r, _, err := m.ResolveDind(ctx); err != nil || r != "sha256:localhost/ghsr-runner:2.400.0" {
		t.Errorf("ResolveDind: %q %v", r, err)
	}
	// The next check builds only what is missing.
	d.failBuild, d.builds = "", nil
	if built, err := m.Ensure(ctx, "2.401.0"); err != nil || !built || len(d.builds) != 1 {
		t.Fatalf("retry: %v %v %v", built, err, d.builds)
	}
	removed, _ := m.Prune(ctx)
	slices.Sort(removed)
	if strings.Join(removed, " ") != "localhost/ghsr-runner:2.400.0 localhost/ghsr-runner:2.400.0-dind" {
		t.Errorf("prune removed %v", removed)
	}
}

func TestLatest(t *testing.T) {
	now := time.Date(2026, 12, 18, 0, 0, 0, 0, time.UTC)
	rel := func(age time.Duration, pre bool) *github.Release {
		return &github.Release{PublishedAt: now.Add(-age), Prerelease: pre}
	}
	m := &Manager{
		Versions: fakeVersions{tags: []string{"2.339.0", "2.339.1", "2.340.0", "2.341.0", "3.0.0"}},
		Releases: fakeReleases{
			"v2.339.1": rel(10*24*time.Hour, false),
			"v2.340.0": rel(5*24*time.Hour, true),   // pre-release
			"v2.341.0": rel(2*time.Hour, false),     // too new
			"v3.0.0":   rel(30*24*time.Hour, false), // new major
		},
		MinAge: 72 * time.Hour,
		Now:    func() time.Time { return now },
	}
	c, err := m.Latest(context.Background(), "2.339.0")
	if err != nil || c.Version != "2.339.1" {
		t.Fatalf("%+v %v", c, err)
	}
	for _, want := range []string{"3.0.0 is a new major", "2.341.0 was published", "2.340.0 is a pre-release"} {
		if !strings.Contains(c.Note, want) {
			t.Errorf("note lacks %q: %s", want, c.Note)
		}
	}
	// Nothing newer qualifies: stay put, never go backwards.
	c, _ = m.Latest(context.Background(), "2.341.0")
	if c.Version != "2.341.0" {
		t.Errorf("got %q", c.Version)
	}
	m.MinAge = 0
	c, _ = m.Latest(context.Background(), "2.339.0")
	if c.Version != "2.341.0" {
		t.Errorf("min_age 0: got %q", c.Version)
	}
}

func TestRegistry(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			io.WriteString(w, `{"token":"t"}`)
		case r.Header.Get("Authorization") != "Bearer t":
			w.WriteHeader(401)
		case r.URL.Path == "/v2/actions/actions-runner/tags/list" && r.URL.Query().Get("last") == "":
			w.Header().Set("Link", `</v2/actions/actions-runner/tags/list?n=1000&last=2.10.0>; rel="next"`)
			io.WriteString(w, `{"tags":["2.9.0","latest","2.10.0"]}`)
		case r.URL.Path == "/v2/actions/actions-runner/tags/list":
			io.WriteString(w, `{"tags":["sha256-abc","2.339.1","2.339.0"]}`)
		case r.Method == http.MethodHead && r.URL.Path == "/v2/actions/actions-runner/manifests/2.339.1":
			w.Header().Set("Docker-Content-Digest", "sha256:"+strings.Repeat("0f", 32))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	r := &Registry{BaseURL: srv.URL, Repo: "actions/actions-runner", HTTP: srv.Client()}
	ctx := context.Background()
	if v, err := r.Versions(ctx); err != nil || strings.Join(v, ",") != "2.9.0,2.10.0,2.339.1,2.339.0" {
		t.Errorf("versions %v %v", v, err)
	}
	if d, err := r.Digest(ctx, "2.339.1"); err != nil || !strings.HasPrefix(d, "sha256:0f0f") {
		t.Errorf("digest %q %v", d, err)
	}
	if _, err := r.Digest(ctx, "9.9.9"); err == nil {
		t.Error("missing tag resolved")
	}
}

func TestCompareVersions(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want int
	}{{"2.339.0", "2.339.0", 0}, {"2.339.1", "2.339.0", 1}, {"2.99.0", "2.100.0", -1}, {"3.0.0", "2.999.9", 1}} {
		if got := CompareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("Compare(%s, %s) = %d", tc.a, tc.b, got)
		}
	}
}
