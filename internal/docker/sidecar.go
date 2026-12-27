package docker

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Paths shared between a job and its Docker sidecar, at the same place in
// both, as the runner bind-mounts its workspace into containers by path.
const (
	workDir   = "/home/runner/_work"
	socketDir = "/home/runner/.ghsr-docker"
	dataDir   = "/home/runner/.local/share/docker"

	// SidecarHost is DOCKER_HOST for a job with a sidecar.
	SidecarHost = "unix://" + socketDir + "/docker.sock"
)

//go:embed seccomp-dind.json
var sidecarSeccomp []byte

// SidecarSpec describes the rootless Docker daemon of one job.
type SidecarSpec struct {
	Name      string
	Image     string // an image ID; never pulled
	Network   string // the job's network, so the firewall covers it too
	Labels    map[string]string
	CPUs      string
	Memory    string
	PidsLimit int
}

// Args returns the `docker run` arguments. Compared with a job container
// the sidecar gives up what creating user namespaces and mounting /proc in
// them takes: Docker's seccomp and AppArmor profiles, the masks over /proc
// and /sys, and no-new-privileges (newuidmap has file capabilities). It
// keeps a seccomp deny list, runs as uid 1001, holds no capability itself,
// and can gain only SETUID and SETGID. It is never privileged.
func (s SidecarSpec) Args(seccompFile string) []string {
	args := []string{"run", "--detach", "--init", "--pull=never",
		"--name", s.Name,
		"--network", s.Network,
		"--cap-drop", "ALL", "--cap-add", "SETUID", "--cap-add", "SETGID",
		"--security-opt", "seccomp=" + seccompFile,
		"--security-opt", "apparmor=unconfined",
		"--security-opt", "systempaths=unconfined",
		// Explicit, in case the daemon's default is true.
		"--security-opt", "no-new-privileges=false",
		"--device", "/dev/net/tun",
		"--pids-limit", fmt.Sprint(s.PidsLimit),
		"--cpus", s.CPUs,
		"--memory", s.Memory,
		"--memory-swap", s.Memory,
		"--log-driver", "json-file", "--log-opt", "max-size=10m", "--log-opt", "max-file=3",
		// Anonymous volumes: new for every job and removed with it.
		"--volume", workDir, "--volume", socketDir, "--volume", dataDir,
	}
	for _, k := range sortedKeys(s.Labels) {
		args = append(args, "--label", k+"="+s.Labels[k])
	}
	return append(args, s.Image)
}

// Sidecar is a running Docker daemon for one job.
type Sidecar struct {
	Volumes map[string]string // for RunSpec.Volumes: the workspace and the socket
	// Remove removes the daemon with all its containers, images and
	// volumes. Call it after the job container is gone.
	Remove func()
}

// StartSidecar starts a rootless Docker daemon and waits until it answers.
// On error nothing is left behind.
func (d *CLI) StartSidecar(ctx context.Context, s SidecarSpec) (_ *Sidecar, err error) {
	// The docker CLI reads the profile and sends its contents to the daemon.
	f, err := os.CreateTemp("", "ghsr-seccomp-*.json")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	_, werr := f.Write(sidecarSeccomp)
	if err := errors.Join(werr, f.Close()); err != nil {
		return nil, err
	}

	d.RemoveForce(ctx, s.Name)
	var volumes []string
	remove := func() { d.removeSidecar(s.Name, volumes) }
	defer func() {
		if err != nil {
			remove()
		}
	}()
	if _, err := d.output(ctx, s.Args(f.Name())...); err != nil {
		return nil, err
	}
	out, err := d.output(ctx, "inspect", "--format", "{{json .Mounts}}", s.Name)
	if err != nil {
		return nil, err
	}
	var mounts []struct{ Type, Name, Destination string }
	if err := json.Unmarshal([]byte(out), &mounts); err != nil {
		return nil, fmt.Errorf("docker inspect %s: %w", s.Name, err)
	}
	shared := map[string]string{}
	for _, m := range mounts {
		if m.Type != "volume" {
			continue
		}
		volumes = append(volumes, m.Name)
		if m.Destination == workDir || m.Destination == socketDir {
			shared[m.Name] = m.Destination
		}
	}
	if len(shared) != 2 {
		return nil, fmt.Errorf("container %s lacks its volumes", s.Name)
	}
	// This container's own /dev/net/tun, which copies the host's mode.
	// Nothing of the job's runs yet. If it fails, the wait below reports why.
	_, _ = d.output(ctx, "exec", "--user", "0", s.Name, "chmod", "0666", "/dev/net/tun")
	if err := d.waitSidecar(ctx, s.Name); err != nil {
		return nil, err
	}
	return &Sidecar{Volumes: shared, Remove: remove}, nil
}

// waitSidecar waits for the daemon inside a sidecar to answer.
func (d *CLI) waitSidecar(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for {
		if _, err := d.Exec(ctx, name, "docker", "version"); err == nil {
			return nil
		}
		state, err := d.output(ctx, "inspect", "--format", "{{.State.Running}}", name)
		if (err == nil && state != "true") || ctx.Err() != nil {
			// `docker logs` keeps the container's stderr on stderr.
			lctx, lcancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer lcancel()
			logs, _ := exec.CommandContext(lctx, d.Bin, "logs", "--tail", "5", name).CombinedOutput()
			return fmt.Errorf("the job's Docker daemon did not start (see \"Docker in jobs doesn't start\" in the troubleshooting guide): %s", strings.TrimSpace(string(logs)))
		}
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// removeSidecar removes a sidecar and its volumes. The job container may
// still be on its way out (--rm) and holding the shared ones, so it retries.
func (d *CLI) removeSidecar(name string, volumes []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d.RemoveForce(ctx, name)
	if len(volumes) == 0 {
		return
	}
	for {
		if _, err := d.output(ctx, append([]string{"volume", "rm", "--force"}, volumes...)...); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
}
