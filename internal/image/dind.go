package image

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
)

// The Docker sidecar for pools with `docker: dind` is a second image built
// on the same base stage as the runner image.

//go:embed assets/dind/Dockerfile
var embeddedDind []byte

// LabelDindHash is the hash of the sidecar's part of the Dockerfile.
const LabelDindHash = "dev.ghsr.dind-sha256"

const dindSuffix = "-dind"

// CurrentDind names the sidecar image new jobs start from.
func (m *Manager) CurrentDind() string { return m.Current() + dindSuffix }

// ResolveDind returns the IDs of the current sidecar image and of the runner
// image to use with it, with the same guarantees as Resolve. They are the
// same runner version, as the runner mounts its own files from the sidecar;
// if the last sidecar build failed, that is an older one than Resolve's.
func (m *Manager) ResolveDind(ctx context.Context) (runner, sidecar string, err error) {
	sidecar, err = m.resolve(ctx, m.CurrentDind())
	if err != nil {
		return "", "", err
	}
	_, labels, _, err := m.Docker.ImageInspect(ctx, m.CurrentDind())
	if err != nil {
		return "", "", err
	}
	runner, err = m.resolve(ctx, m.Name+":"+labels[LabelRunnerVersion])
	return runner, sidecar, err
}

// DindDockerfile returns the sidecar's Dockerfile on the runner base pinned
// to version@digest.
func DindDockerfile(version, digest string) ([]byte, error) {
	base, err := Dockerfile(version, digest)
	if err != nil {
		return nil, err
	}
	return Combine(base, embeddedDind), nil
}

func (m *Manager) buildDind(ctx context.Context, version string) error {
	digest, err := m.digestFor(ctx, version)
	if err != nil {
		return err
	}
	dockerfile, err := DindDockerfile(version, digest)
	if err != nil {
		return err
	}
	labels := map[string]string{
		LabelManaged:        "true",
		LabelRunnerVersion:  version,
		LabelBaseDigest:     digest,
		LabelDockerfileHash: dockerfileHash(),
		LabelDindHash:       dindHash(),
	}
	tag := m.Name + ":" + version + dindSuffix
	if err := m.Docker.Build(ctx, tag, dockerfile, "", nil, labels, m.Out); err != nil {
		return fmt.Errorf("the Docker sidecar image: %w", err)
	}
	fmt.Fprintf(m.Out, "built %s\n", tag)
	return m.Docker.Tag(ctx, tag, m.CurrentDind())
}

// staleDind is Stale for the sidecar image.
func (m *Manager) staleDind(ctx context.Context, version string) (string, error) {
	_, labels, ok, err := m.Docker.ImageInspect(ctx, m.CurrentDind())
	switch {
	case err != nil:
		return "", err
	case !ok:
		return "no Docker sidecar image yet", nil
	case labels[LabelRunnerVersion] != version, labels[LabelDockerfileHash] != dockerfileHash(), labels[LabelDindHash] != dindHash():
		return "the Docker sidecar image is out of date", nil
	}
	return "", nil
}

func dindHash() string {
	sum := sha256.Sum256(embeddedDind)
	return hex.EncodeToString(sum[:])[:16]
}
