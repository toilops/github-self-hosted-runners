// Package image builds and updates the runner image locally from the
// Dockerfile embedded in ghsr, plus an optional Dockerfile of the user's.
package image

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/toilops/github-self-hosted-runners/internal/github"
)

//go:embed assets/Dockerfile
var embedded []byte

// Image labels.
const (
	LabelManaged        = "dev.ghsr.managed"
	LabelRunnerVersion  = "dev.ghsr.runner-version"
	LabelBaseDigest     = "dev.ghsr.base-digest"
	LabelDockerfileHash = "dev.ghsr.dockerfile-sha256"
	LabelExtraHash      = "dev.ghsr.extra-sha256"
)

// CurrentTag is the tag that names the image new jobs start from. Jobs run
// by image ID, resolved from this tag, never by the tag itself.
const CurrentTag = "current"

// baseStage is the embedded Dockerfile's stage name; an extra Dockerfile
// builds FROM it in the same build.
const baseStage = "ghsr-base"

var (
	fromRE      = regexp.MustCompile(`(?m)^FROM ghcr\.io/actions/actions-runner:(\d+\.\d+\.\d+)@(sha256:[0-9a-f]{64}) AS ` + baseStage + `[ \t]*$`)
	argBaseRE   = regexp.MustCompile(`(?i)^ARG\s+GHSR_BASE\s*(=.*)?$`)
	fromExtraRE = regexp.MustCompile(`(?mi)^\s*FROM\s+\$\{?GHSR_BASE\}?(\s|$)`)
)

// Docker is what the image manager needs from Docker.
type Docker interface {
	// ImageInspect returns an image's ID and labels; ok is false if it
	// doesn't exist.
	ImageInspect(ctx context.Context, ref string) (id string, labels map[string]string, ok bool, err error)
	// Build builds dockerfile with contextDir as context ("" for none).
	Build(ctx context.Context, tag string, dockerfile []byte, contextDir string, buildArgs, labels map[string]string, out io.Writer) error
	Tag(ctx context.Context, source, target string) error
	// ManagedImages lists repo:tag references in repo that carry LabelManaged.
	ManagedImages(ctx context.Context, repo string) ([]string, error)
	RemoveImage(ctx context.Context, ref string) error
}

// Versions lists and pins base image versions (a registry).
type Versions interface {
	Versions(ctx context.Context) ([]string, error)
	Digest(ctx context.Context, tag string) (string, error)
}

// Releases looks up actions/runner releases.
type Releases interface {
	ReleaseByTag(ctx context.Context, repo, tag string) (*github.Release, error)
}

// Manager builds, updates and prunes the local runner image.
type Manager struct {
	Docker   Docker
	Versions Versions
	Releases Releases
	Name     string        // local repository, e.g. localhost/ghsr-runner
	Extra    string        // optional user Dockerfile (absolute path)
	Dind     bool          // also build the Docker sidecar (a pool has docker: dind)
	MinAge   time.Duration // a release must be this old before auto-update adopts it
	Out      io.Writer
	Now      func() time.Time
}

// Current names the image new jobs start from.
func (m *Manager) Current() string { return m.Name + ":" + CurrentTag }

// EmbeddedVersion is the runner version this ghsr release ships with.
func EmbeddedVersion() string {
	if mm := fromRE.FindSubmatch(embedded); mm != nil {
		return string(mm[1])
	}
	return ""
}

// CurrentInfo returns the labels of the current image, or nil if there is
// none.
func (m *Manager) CurrentInfo(ctx context.Context) (map[string]string, error) {
	_, labels, ok, err := m.Docker.ImageInspect(ctx, m.Current())
	if err != nil || !ok {
		return nil, err
	}
	if labels == nil {
		labels = map[string]string{}
	}
	return labels, nil
}

// CurrentVersion returns the runner version of the current image, or "".
func (m *Manager) CurrentVersion(ctx context.Context) (string, error) {
	labels, err := m.CurrentInfo(ctx)
	return labels[LabelRunnerVersion], err
}

// Resolve returns the ID of the current image, refusing an image ghsr
// didn't build. Jobs run by this ID with --pull=never, so a missing or
// replaced tag can never make Docker fetch an image from a registry.
func (m *Manager) Resolve(ctx context.Context) (string, error) {
	return m.resolve(ctx, m.Current())
}

func (m *Manager) resolve(ctx context.Context, ref string) (string, error) {
	id, labels, ok, err := m.Docker.ImageInspect(ctx, ref)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("runner image %s is missing; run ghsr image build", ref)
	}
	if labels[LabelManaged] != "true" {
		return "", fmt.Errorf("%s was not built by ghsr; refusing to run jobs in it (run ghsr image build)", ref)
	}
	return id, nil
}

// Stale reports why the current image needs rebuilding for version, or ""
// if it is up to date.
func (m *Manager) Stale(ctx context.Context, version string) (string, error) {
	labels, err := m.CurrentInfo(ctx)
	if err != nil {
		return "", err
	}
	if labels == nil {
		return "no runner image yet", nil
	}
	if v := labels[LabelRunnerVersion]; v != version {
		return fmt.Sprintf("runner %s -> %s", v, version), nil
	}
	if labels[LabelDockerfileHash] != dockerfileHash() {
		return "ghsr's Dockerfile changed", nil
	}
	_, extra, err := m.extra()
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
	if err != nil {
		return false, err
	}
	built := false
	if why != "" {
		fmt.Fprintf(m.Out, "building runner image %s (%s)\n", version, why)
		if err := m.buildRunner(ctx, version); err != nil {
			return false, err
		}
		built = true
	}
	if m.Dind {
		why, err := m.staleDind(ctx, version)
		if err != nil {
			return built, err
		}
		if why != "" {
			fmt.Fprintf(m.Out, "building Docker sidecar image %s (%s)\n", version, why)
			if err := m.buildDind(ctx, version); err != nil {
				return built, err
			}
			built = true
		}
	}
	return built, nil
}

// Build builds the images for a runner version: the runner's and, if a pool
// needs it, the Docker sidecar's. A failure of the second leaves the first
// in place, so it doesn't hold back pools that don't use Docker.
func (m *Manager) Build(ctx context.Context, version string) error {
	if err := m.buildRunner(ctx, version); err != nil {
		return err
	}
	if m.Dind {
		return m.buildDind(ctx, version)
	}
	return nil
}

// buildRunner builds the image for a runner version and points :current at it.
// The embedded Dockerfile and the user's extra Dockerfile are built as one
// multi-stage build, so the extra layers can only sit on the stage built
// here, never on an image of the same name from a registry.
func (m *Manager) buildRunner(ctx context.Context, version string) error {
	digest, err := m.digestFor(ctx, version)
	if err != nil {
		return err
	}
	dockerfile, err := Dockerfile(version, digest)
	if err != nil {
		return err
	}
	extra, extraHash, err := m.extra()
	if err != nil {
		return err
	}
	contextDir := ""
	var args map[string]string
	if extra != nil {
		dockerfile = Combine(dockerfile, extra)
		contextDir = filepath.Dir(m.Extra)
		args = map[string]string{"GHSR_BASE": baseStage}
	}
	labels := map[string]string{
		LabelManaged:        "true",
		LabelRunnerVersion:  version,
		LabelBaseDigest:     digest,
		LabelDockerfileHash: dockerfileHash(),
		LabelExtraHash:      extraHash,
	}
	final := m.Name + ":" + version
	if err := m.Docker.Build(ctx, final, dockerfile, contextDir, args, labels, m.Out); err != nil {
		if extra != nil {
			return fmt.Errorf("%w (with your extra Dockerfile %s)", err, m.Extra)
		}
		return err
	}
	fmt.Fprintf(m.Out, "built %s from %s:%s@%s\n", final, BaseRepository, version, digest)
	return m.Docker.Tag(ctx, final, m.Current())
}

// digestFor pins version by digest: the embedded digest for the embedded
// version (no network needed), otherwise the registry's.
func (m *Manager) digestFor(ctx context.Context, version string) (string, error) {
	if mm := fromRE.FindSubmatch(embedded); mm != nil && string(mm[1]) == version {
		return string(mm[2]), nil
	}
	if m.Versions == nil {
		return "", fmt.Errorf("can't resolve %s:%s without a registry", BaseRepository, version)
	}
	return m.Versions.Digest(ctx, version)
}

// Candidate is the outcome of an update check.
type Candidate struct {
	Version string // the version to run (may equal the current one)
	Note    string // why newer versions were skipped, if any were
}

// Latest picks the version to run: the newest base image tag that
//   - is in the same major version as current (a new major is reported in
//     Note, never adopted automatically),
//   - is a published, non-draft, non-prerelease actions/runner release, and
//   - was published at least MinAge ago.
//
// It returns current when nothing newer qualifies.
func (m *Manager) Latest(ctx context.Context, current string) (Candidate, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	tags, err := m.Versions.Versions(ctx)
	if err != nil {
		return Candidate{}, err
	}
	slices.SortFunc(tags, func(a, b string) int { return CompareVersions(b, a) })
	now := time.Now
	if m.Now != nil {
		now = m.Now
	}
	var notes []string
	checked := 0
	for _, v := range tags {
		if current != "" && CompareVersions(v, current) <= 0 {
			break
		}
		if current != "" && major(v) != major(current) {
			notes = append(notes, fmt.Sprintf("runner %s is a new major version; set image.runner_version to move to it", v))
			continue
		}
		if checked == 5 {
			break
		}
		checked++
		rel, err := m.Releases.ReleaseByTag(ctx, "actions/runner", "v"+v)
		if err != nil {
			notes = append(notes, fmt.Sprintf("runner %s: no published release found (%v)", v, err))
			continue
		}
		if rel.Draft || rel.Prerelease {
			notes = append(notes, fmt.Sprintf("runner %s is a pre-release", v))
			continue
		}
		if age := now().Sub(rel.PublishedAt); age < m.MinAge {
			notes = append(notes, fmt.Sprintf("runner %s was published %s ago; adopting it once it is %s old (image.min_age)", v, age.Round(time.Minute), m.MinAge))
			continue
		}
		return Candidate{Version: v, Note: strings.Join(notes, "; ")}, nil
	}
	return Candidate{Version: current, Note: strings.Join(notes, "; ")}, nil
}

func major(v string) string {
	m, _, _ := strings.Cut(v, ".")
	return m
}

// Prune removes ghsr-built images other than :current and the version it
// points at. Images still used by a running job are left alone by Docker.
func (m *Manager) Prune(ctx context.Context) ([]string, error) {
	cur, err := m.CurrentVersion(ctx)
	if err != nil {
		return nil, err
	}
	refs, err := m.Docker.ManagedImages(ctx, m.Name)
	if err != nil {
		return nil, err
	}
	keep := map[string]bool{m.Current(): true}
	if cur != "" {
		keep[m.Name+":"+cur] = true
	}
	if m.Dind {
		// The sidecar may be a version behind; it needs its own runner.
		_, labels, _, err := m.Docker.ImageInspect(ctx, m.CurrentDind())
		if err != nil {
			return nil, err
		}
		v := labels[LabelRunnerVersion]
		keep[m.CurrentDind()] = true
		keep[m.Name+":"+v+dindSuffix] = true
		keep[m.Name+":"+v] = true
	}
	var removed []string
	for _, ref := range refs {
		if keep[ref] || !strings.HasPrefix(ref, m.Name+":") || strings.HasSuffix(ref, ":<none>") {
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
	if !fromRE.Match(embedded) {
		return nil, fmt.Errorf("embedded Dockerfile has no pinned FROM %s line", BaseRepository)
	}
	from := fmt.Sprintf("FROM %s:%s@%s AS %s", BaseRepository, version, digest, baseStage)
	return fromRE.ReplaceAllLiteral(embedded, []byte(from)), nil
}

// Combine appends another Dockerfile (a user's extra one, or the Docker
// sidecar's) to the embedded one as further stages. Instructions before
// its first FROM (its global ARGs) move to the top, where Docker requires
// global ARGs to be, and GHSR_BASE defaults to the embedded stage.
func Combine(base, extra []byte) []byte {
	var head, rest bytes.Buffer
	head.WriteString("ARG GHSR_BASE=" + baseStage + "\n")
	seenFrom := false
	sc := bufio.NewScanner(bytes.NewReader(extra))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Text()
		trimmed := strings.TrimSpace(line)
		if !seenFrom && strings.HasPrefix(strings.ToUpper(trimmed), "FROM ") {
			seenFrom = true
		}
		switch {
		case seenFrom:
			rest.WriteString(line + "\n")
		case argBaseRE.MatchString(trimmed):
			// replaced by the first line
		case strings.HasPrefix(trimmed, "#") && strings.Contains(trimmed, "syntax="):
			// a parser directive would no longer be first; drop it
		default:
			head.WriteString(line + "\n")
		}
	}
	var out bytes.Buffer
	out.Write(head.Bytes())
	out.WriteString("\n")
	out.Write(base)
	out.WriteString("\n# ---- on top of ghsr-base ----\n")
	out.Write(rest.Bytes())
	return out.Bytes()
}

func dockerfileHash() string {
	// Hash without the FROM line: the version is tracked separately.
	sum := sha256.Sum256(fromRE.ReplaceAll(embedded, nil))
	return hex.EncodeToString(sum[:])[:16]
}

// extra reads the user's extra Dockerfile and its hash. Only the file is
// hashed: after changing files it COPYs, run `ghsr image build`.
func (m *Manager) extra() ([]byte, string, error) {
	if m.Extra == "" {
		return nil, "", nil
	}
	b, err := os.ReadFile(m.Extra)
	if err != nil {
		return nil, "", fmt.Errorf("image.extra: %w", err)
	}
	if !fromExtraRE.Match(b) {
		return nil, "", errors.New("image.extra " + m.Extra + " must build on the ghsr image: start it with `ARG GHSR_BASE` and `FROM ${GHSR_BASE}`")
	}
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:])[:16], nil
}
