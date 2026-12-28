package docker

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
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

// minFree is the free disk space Docker needs before a job may start: with a
// daemon of its own, nothing else stops a job from filling the disk.
const minFree = 5 << 30

//go:embed seccomp-dind.json
var seccompBase []byte

// sidecarSeccomp is the sidecar's seccomp profile: the syscalls in
// seccomp-dind.json are denied, and socket() for every address family but
// those a Docker daemon and ordinary programs use. Docker's own profile
// blocks AF_ALG (kernel crypto, a way to root in CVE-2026-31431) and AF_VSOCK
// (to the hypervisor or host, which iptables doesn't see), but a job can turn
// that profile off for its containers; it can't turn off this one. The
// 32-bit socketcall is denied whole, as seccomp can't see its arguments.
func sidecarSeccomp() ([]byte, error) {
	var p map[string]any
	if err := json.Unmarshal(seccompBase, &p); err != nil {
		return nil, fmt.Errorf("seccomp-dind.json: %w", err)
	}
	rules, _ := p["syscalls"].([]any)
	deny := func(op string, family int) {
		rules = append(rules, map[string]any{
			"names": []string{"socket"}, "action": "SCMP_ACT_ERRNO", "errnoRet": 97, // EAFNOSUPPORT
			"args": []any{map[string]any{"index": 0, "value": family, "op": op}},
		})
	}
	// One rule per family, as seccomp can't say "none of these".
	const last = 45
	for f := range last + 1 {
		switch f {
		case 1, 2, 10, 16, 17: // UNIX, INET, INET6, NETLINK, PACKET
		default:
			deny("SCMP_CMP_EQ", f)
		}
	}
	deny("SCMP_CMP_GT", last)
	p["syscalls"] = rules
	return json.Marshal(p)
}

// SidecarSpec describes the rootless Docker daemon of one job.
type SidecarSpec struct {
	Name      string
	Image     string // an image ID; never pulled
	Network   string // the job's network, so the firewall covers it too
	Labels    map[string]string
	CPUs      string
	Memory    string
	PidsLimit int
	// MaxDuration is the longest the job may take. The daemon ends itself a
	// little later, in case ghsr is no longer there to remove it.
	MaxDuration time.Duration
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
	}
	// Anonymous volumes: new for every job and removed with it. The labels
	// are for RemoveVolumes.
	owner := LabelOwner + "=" + s.Labels[LabelOwner]
	for _, dir := range []string{workDir, socketDir, dataDir} {
		args = append(args, "--mount", "type=volume,dst="+dir+",volume-label="+LabelManaged+"=true,volume-label="+owner)
	}
	if s.MaxDuration > 0 {
		args = append(args, "-e", fmt.Sprintf("GHSR_MAX_SECONDS=%d", int((s.MaxDuration+5*time.Minute).Seconds())))
	}
	for _, k := range sortedKeys(s.Labels) {
		args = append(args, "--label", k+"="+s.Labels[k])
	}
	return append(args, s.Image)
}

// Sidecar is a running Docker daemon for one job.
type Sidecar struct {
	Volumes map[string]string // for RunSpec.Volumes: the workspace and the socket
	// Wait returns when the daemon has stopped by itself, with the reason,
	// or nil once ctx is done.
	Wait func(ctx context.Context) error
	// Remove removes the daemon with all its containers, images and
	// volumes. Call it after the job container is gone.
	Remove func() error
}

// StartSidecar starts a rootless Docker daemon and waits until it answers.
// On error nothing is left behind.
func (d *CLI) StartSidecar(ctx context.Context, s SidecarSpec) (_ *Sidecar, err error) {
	if info, err := d.Info(ctx); err != nil {
		return nil, err
	} else if info.UserNamespaced() {
		return nil, errors.New("this host's Docker is rootless or uses userns-remap, and docker: dind can't run inside that; it needs a regular Docker daemon")
	}
	// The docker CLI reads the profile and sends its contents to the daemon.
	f, err := os.CreateTemp("", "ghsr-seccomp-*.json")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	profile, err := sidecarSeccomp()
	if err != nil {
		return nil, err
	}
	_, werr := f.Write(profile)
	if err := errors.Join(werr, f.Close()); err != nil {
		return nil, err
	}

	d.RemoveForce(ctx, s.Name)
	var volumes []string
	remove := func() error { return d.removeSidecar(s.Name, volumes) }
	defer func() {
		if err != nil {
			err = errors.Join(err, remove())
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
	if err := d.checkFree(ctx, s.Name); err != nil {
		return nil, err
	}
	return &Sidecar{
		Volumes: shared,
		Wait:    func(ctx context.Context) error { return d.sidecarExit(ctx, s.Name) },
		Remove:  remove,
	}, nil
}

// checkFree refuses to go on when the disk that holds Docker's volumes is
// nearly full. It asks from inside the sidecar, as Docker may be in a VM.
func (d *CLI) checkFree(ctx context.Context, name string) error {
	out, err := d.Exec(ctx, name, "df", "--output=avail", "--block-size=1", dataDir)
	if err != nil {
		return fmt.Errorf("checking free disk space: %w", err)
	}
	_, avail, _ := strings.Cut(out, "\n") // after the header
	free, err := strconv.ParseInt(strings.TrimSpace(avail), 10, 64)
	if err != nil {
		return fmt.Errorf("checking free disk space: %w", err)
	}
	if free < minFree {
		return fmt.Errorf("only %.1f GB free where Docker keeps its data, and jobs with docker: dind need %d GB to start; free some space (docker system df shows what uses it)", float64(free)/(1<<30), minFree>>30)
	}
	return nil
}

// sidecarExit waits for a sidecar to stop and says why it did.
func (d *CLI) sidecarExit(ctx context.Context, name string) error {
	for {
		code, err := d.output(ctx, "wait", name)
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			oom, _ := d.output(ctx, "inspect", "--format", "{{if .State.OOMKilled}}(out of memory, see resources.memory){{end}}", name)
			return fmt.Errorf("exited with status %s: %s", strings.TrimSpace(code+" "+oom), d.lastLogs(ctx, name))
		}
		if strings.Contains(strings.ToLower(err.Error()), "no such container") {
			return errors.New("its container was removed")
		}
		// The docker CLI lost its connection, say; ask again.
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(5 * time.Second):
		}
	}
}

// lastLogs returns the end of a container's output, stderr included.
func (d *CLI) lastLogs(ctx context.Context, name string) string {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	logs, _ := exec.CommandContext(ctx, d.Bin, "logs", "--tail", "5", name).CombinedOutput()
	return strings.TrimSpace(string(logs))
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
			return fmt.Errorf("the job's Docker daemon did not start (see \"Docker in jobs doesn't start\" in the troubleshooting guide): %s", d.lastLogs(ctx, name))
		}
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// removeSidecar removes a sidecar and its volumes.
func (d *CLI) removeSidecar(name string, volumes []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d.RemoveForce(ctx, name)
	return d.removeVolumes(ctx, volumes)
}

// RemoveVolumes removes the volumes that sidecars of a ghsr installation
// left behind. Call it after removing the containers.
func (d *CLI) RemoveVolumes(ctx context.Context, owner string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := d.output(ctx, "volume", "ls", "--quiet", "--filter", "label="+LabelManaged+"=true", "--filter", "label="+LabelOwner+"="+owner)
	if err != nil {
		return err
	}
	return d.removeVolumes(ctx, strings.Fields(out))
}

// removeVolumes retries until ctx is done, as a job container may still be
// on its way out (--rm) and holding them.
func (d *CLI) removeVolumes(ctx context.Context, volumes []string) error {
	if len(volumes) == 0 {
		return nil
	}
	for {
		_, err := d.output(ctx, append([]string{"volume", "rm", "--force"}, volumes...)...)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("could not remove the job's Docker volumes %s, which may hold its files and images; remove them with docker volume rm: %w", strings.Join(volumes, " "), err)
		case <-time.After(250 * time.Millisecond):
		}
	}
}
