package image

import (
	"archive/tar"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeDocker struct {
	images map[string]map[string]string // ref -> labels
	builds []string
	files  map[string]string // last build context
}

func newFakeDocker() *fakeDocker { return &fakeDocker{images: map[string]map[string]string{}} }

func (f *fakeDocker) ImageLabels(_ context.Context, ref string) (map[string]string, bool, error) {
	l, ok := f.images[ref]
	return l, ok, nil
}
func (f *fakeDocker) Build(_ context.Context, tag string, _, labels map[string]string, r io.Reader, _ io.Writer) error {
	f.builds = append(f.builds, tag)
	f.files = map[string]string{}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		b, _ := io.ReadAll(tr)
		f.files[h.Name] = string(b)
	}
	f.images[tag] = labels
	return nil
}
func (f *fakeDocker) BuildDir(_ context.Context, tag, _, _ string, args, labels map[string]string, _ io.Writer) error {
	f.builds = append(f.builds, tag+" from "+args["GHSR_BASE"])
	f.images[tag] = labels
	return nil
}
func (f *fakeDocker) Tag(_ context.Context, src, dst string) error {
	f.images[dst] = f.images[src]
	return nil
}
func (f *fakeDocker) Images(context.Context, string) ([]string, error) {
	var refs []string
	for r := range f.images {
		refs = append(refs, r)
	}
	return refs, nil
}
func (f *fakeDocker) RemoveImage(_ context.Context, ref string) error {
	delete(f.images, ref)
	return nil
}

type fakeVersions struct{ latest string }

func (v fakeVersions) LatestVersion(context.Context) (string, error) { return v.latest, nil }
func (v fakeVersions) Digest(context.Context, string) (string, error) {
	return "sha256:" + strings.Repeat("ab", 32), nil
}

func TestEmbeddedVersion(t *testing.T) {
	if v := EmbeddedVersion(); !semverRE.MatchString(v) {
		t.Fatalf("embedded Dockerfile version %q", v)
	}
}

func TestBuildPinsVersionAndIsIdempotent(t *testing.T) {
	d := newFakeDocker()
	m := &Manager{Docker: d, Versions: fakeVersions{}, Name: "ghsr/runner", Out: io.Discard}
	ctx := context.Background()
	built, err := m.Ensure(ctx, "2.400.0")
	if err != nil || !built {
		t.Fatalf("first Ensure: %v %v", built, err)
	}
	df := d.files["Dockerfile"]
	if !strings.Contains(df, "FROM ghcr.io/actions/actions-runner:2.400.0@sha256:abab") || strings.Count(df, "\nFROM ") != 1 || !strings.Contains(df, "abab\n\nUSER root") {
		t.Errorf("FROM not rewritten:\n%s", df)
	}
	if !strings.Contains(d.files["entrypoint.sh"], "run.sh --jitconfig") {
		t.Error("entrypoint missing from build context")
	}
	if v, _ := m.CurrentVersion(ctx); v != "2.400.0" {
		t.Errorf("current = %q", v)
	}
	if built, _ := m.Ensure(ctx, "2.400.0"); built {
		t.Error("rebuilt an up-to-date image")
	}
	if built, _ := m.Ensure(ctx, "2.401.0"); !built {
		t.Error("did not rebuild for a new version")
	}
	removed, _ := m.Prune(ctx)
	if len(removed) != 1 || removed[0] != "ghsr/runner:2.400.0" {
		t.Errorf("prune removed %v", removed)
	}
}

func TestEmbeddedVersionNeedsNoRegistry(t *testing.T) {
	d := newFakeDocker()
	m := &Manager{Docker: d, Name: "ghsr/runner", Out: io.Discard} // no Versions
	if err := m.Build(context.Background(), EmbeddedVersion()); err != nil {
		t.Fatal(err)
	}
}

func TestExtraDockerfile(t *testing.T) {
	dir := t.TempDir()
	extra := filepath.Join(dir, "runner.Dockerfile")
	os.WriteFile(extra, []byte("ARG GHSR_BASE\nFROM ${GHSR_BASE}\nRUN true\n"), 0o644)
	d := newFakeDocker()
	m := &Manager{Docker: d, Versions: fakeVersions{}, Name: "ghsr/runner", Extra: extra, Out: io.Discard}
	ctx := context.Background()
	if _, err := m.Ensure(ctx, "2.400.0"); err != nil {
		t.Fatal(err)
	}
	want := []string{"ghsr/runner:2.400.0-base", "ghsr/runner:2.400.0 from ghsr/runner:2.400.0-base"}
	if strings.Join(d.builds, "|") != strings.Join(want, "|") {
		t.Errorf("builds %v", d.builds)
	}
	os.WriteFile(extra, []byte("ARG GHSR_BASE\nFROM ${GHSR_BASE}\nRUN echo changed\n"), 0o644)
	if why, _ := m.Stale(ctx, "2.400.0"); !strings.Contains(why, "extra") {
		t.Errorf("changed extra not detected: %q", why)
	}
	os.WriteFile(extra, []byte("FROM ubuntu\n"), 0o644)
	if _, err := m.Stale(ctx, "2.400.0"); err == nil {
		t.Error("extra without GHSR_BASE accepted")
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
	if v, err := r.LatestVersion(ctx); err != nil || v != "2.339.1" {
		t.Errorf("latest %q %v", v, err)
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
