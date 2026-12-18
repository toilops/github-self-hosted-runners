// Package image builds and updates the runner image locally from the
// Dockerfile embedded in ghsr, plus an optional Dockerfile of the user's.
package image

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

//go:embed assets/Dockerfile assets/entrypoint.sh
var assets embed.FS

// Image labels.
const (
	LabelManaged        = "dev.ghsr.managed"
	LabelRunnerVersion  = "dev.ghsr.runner-version"
	LabelDockerfileHash = "dev.ghsr.dockerfile-sha256"
	LabelExtraHash      = "dev.ghsr.extra-sha256"
)

// CurrentTag is the tag job containers start from.
const CurrentTag = "current"

var fromRE = regexp.MustCompile(`(?m)^FROM ghcr\.io/actions/actions-runner:(\d+\.\d+\.\d+)@(sha256:[0-9a-f]{64})[ \t]*$`)

// Docker is what the image manager needs from Docker.
type Docker interface {
	ImageLabels(ctx context.Context, ref string) (map[string]string, bool, error)
	Build(ctx context.Context, tag string, buildArgs, labels map[string]string, contextTar io.Reader, out io.Writer) error
	BuildDir(ctx context.Context, tag, dir, dockerfile string, buildArgs, labels map[string]string, out io.Writer) error
	Tag(ctx context.Context, source, target string) error
	Images(ctx context.Context, repo string) ([]string, error)
	RemoveImage(ctx context.Context, ref string) error
}

// Versions is where new base image versions come from.
type Versions interface {
	LatestVersion(ctx context.Context) (string, error)
	Digest(ctx context.Context, tag string) (string, error)
}

// Manager builds, updates and prunes the local runner image.
type Manager struct {
	Docker   Docker
	Versions Versions
	Name     string // local repository, e.g. ghsr/runner
	Extra    string // optional user Dockerfile (absolute path)
	Out      io.Writer
}

// Current is the image job containers start from.
func (m *Manager) Current() string { return m.Name + ":" + CurrentTag }

// EmbeddedVersion is the runner version this ghsr release ships with.
func EmbeddedVersion() string {
	df, _ := assets.ReadFile("assets/Dockerfile")
	if m := fromRE.FindSubmatch(df); m != nil {
		return string(m[1])
	}
	return ""
}

// CurrentVersion returns the runner version of the current image, or "" if
// there is none.
func (m *Manager) CurrentVersion(ctx context.Context) (string, error) {
	labels, ok, err := m.Docker.ImageLabels(ctx, m.Current())
	if err != nil || !ok {
		return "", err
	}
	return labels[LabelRunnerVersion], nil
}

// Stale reports why the current image needs rebuilding for version, or ""
// if it is up to date.
func (m *Manager) Stale(ctx context.Context, version string) (string, error) {
	labels, ok, err := m.Docker.ImageLabels(ctx, m.Current())
	if err != nil {
		return "", err
	}
	if !ok {
		return "no runner image yet", nil
	}
	if v := labels[LabelRunnerVersion]; v != version {
		return fmt.Sprintf("runner %s -> %s", v, version), nil
	}
	if labels[LabelDockerfileHash] != dockerfileHash() {
		return "ghsr's Dockerfile changed", nil
	}
	extra, err := m.extraHash()
	if err != nil {
		return "", err
	}
	if labels[LabelExtraHash] != extra {
		return "the extra Dockerfile changed", nil
	}
	return "", nil
}

// Ensure rebuilds the image for version if it is stale. It reports whether
// it built.
func (m *Manager) Ensure(ctx context.Context, version string) (bool, error) {
	why, err := m.Stale(ctx, version)
	if err != nil || why == "" {
		return false, err
	}
	fmt.Fprintf(m.Out, "building runner image %s (%s)\n", version, why)
	return true, m.Build(ctx, version)
}

// Build builds the image for a runner version and points :current at it.
func (m *Manager) Build(ctx context.Context, version string) error {
	digest, err := m.digestFor(ctx, version)
	if err != nil {
		return err
	}
	dockerfile, err := Dockerfile(version, digest)
	if err != nil {
		return err
	}
	extraHash, err := m.extraHash()
	if err != nil {
		return err
	}
	labels := map[string]string{
		LabelManaged:        "true",
		LabelRunnerVersion:  version,
		LabelDockerfileHash: dockerfileHash(),
		LabelExtraHash:      extraHash,
	}
	final := m.Name + ":" + version
	base := final
	if m.Extra != "" {
		base = m.Name + ":" + version + "-base"
	}
	ctxTar, err := buildContext(dockerfile)
	if err != nil {
		return err
	}
	if err := m.Docker.Build(ctx, base, nil, labels, ctxTar, m.Out); err != nil {
		return err
	}
	if m.Extra != "" {
		if err := m.Docker.BuildDir(ctx, final, filepath.Dir(m.Extra), m.Extra,
			map[string]string{"GHSR_BASE": base}, labels, m.Out); err != nil {
			return fmt.Errorf("building your extra Dockerfile %s: %w", m.Extra, err)
		}
	}
	return m.Docker.Tag(ctx, final, m.Current())
}

// digestFor pins version by digest: the embedded digest for the embedded
// version (no network needed), otherwise the registry's.
func (m *Manager) digestFor(ctx context.Context, version string) (string, error) {
	df, _ := assets.ReadFile("assets/Dockerfile")
	if mm := fromRE.FindSubmatch(df); mm != nil && string(mm[1]) == version {
		return string(mm[2]), nil
	}
	if m.Versions == nil {
		return "", fmt.Errorf("can't resolve %s:%s without a registry", BaseRepository, version)
	}
	return m.Versions.Digest(ctx, version)
}

// Latest returns the newest runner version available.
func (m *Manager) Latest(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return m.Versions.LatestVersion(ctx)
}

// Prune removes ghsr images other than :current and the version it points
// at. Images still used by a running job are left alone by Docker.
func (m *Manager) Prune(ctx context.Context) ([]string, error) {
	cur, err := m.CurrentVersion(ctx)
	if err != nil {
		return nil, err
	}
	refs, err := m.Docker.Images(ctx, m.Name)
	if err != nil {
		return nil, err
	}
	keep := map[string]bool{m.Current(): true}
	if cur != "" {
		keep[m.Name+":"+cur] = true
		keep[m.Name+":"+cur+"-base"] = true
	}
	var removed []string
	for _, ref := range refs {
		if keep[ref] || strings.HasSuffix(ref, ":<none>") {
			continue
		}
		if err := m.Docker.RemoveImage(ctx, ref); err == nil {
			removed = append(removed, ref)
		}
	}
	return removed, nil
}

// Dockerfile returns the embedded Dockerfile with its FROM line pinned to
// version@digest.
func Dockerfile(version, digest string) ([]byte, error) {
	df, err := assets.ReadFile("assets/Dockerfile")
	if err != nil {
		return nil, err
	}
	if !fromRE.Match(df) {
		return nil, fmt.Errorf("embedded Dockerfile has no pinned FROM %s line", BaseRepository)
	}
	from := fmt.Sprintf("FROM %s:%s@%s", BaseRepository, version, digest)
	return fromRE.ReplaceAllLiteral(df, []byte(from)), nil
}

func buildContext(dockerfile []byte) (io.Reader, error) {
	entry, err := assets.ReadFile("assets/entrypoint.sh")
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, f := range []struct {
		name string
		data []byte
		mode int64
	}{{"Dockerfile", dockerfile, 0o644}, {"entrypoint.sh", entry, 0o755}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data)), ModTime: time.Unix(0, 0)}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return &buf, nil
}

func dockerfileHash() string {
	h := sha256.New()
	for _, name := range []string{"assets/Dockerfile", "assets/entrypoint.sh"} {
		b, _ := assets.ReadFile(name)
		// Hash without the FROM line: the version is tracked separately.
		h.Write(fromRE.ReplaceAll(b, nil))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func (m *Manager) extraHash() (string, error) {
	if m.Extra == "" {
		return "", nil
	}
	b, err := os.ReadFile(m.Extra)
	if err != nil {
		return "", fmt.Errorf("image.extra: %w", err)
	}
	if !bytes.Contains(b, []byte("GHSR_BASE")) {
		return "", fmt.Errorf("image.extra %s must build on the ghsr image: start it with `ARG GHSR_BASE` and `FROM ${GHSR_BASE}`", m.Extra)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:16], nil
}
