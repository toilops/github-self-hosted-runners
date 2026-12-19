package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Manager installs and drives one Spec with systemctl or launchctl.
type Manager struct {
	Spec Spec
	Cmd  Runner
	// UID is the user a launchd agent belongs to (gui/<uid> domain).
	UID int
	// Account is the user name lingering is enabled for (systemd user units).
	Account string
	// Sleep waits between launchctl retries; nil means time.Sleep.
	Sleep func(time.Duration)
}

// State is what the service manager says about the service.
type State struct {
	Installed bool
	Running   bool
	PID       int
	// Detail is a short description: "active (running)", "not loaded"...
	Detail string
}

// Installed reports whether the unit file exists.
func (m *Manager) Installed() bool {
	_, err := os.Stat(m.Spec.Path())
	return err == nil
}

// Changed reports whether installing would change the unit file: it is
// missing or differs from what Render produces now.
func (m *Manager) Changed() (bool, error) {
	want, err := m.Spec.Render()
	if err != nil {
		return false, err
	}
	have, err := os.ReadFile(m.Spec.Path())
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return !bytes.Equal(want, have), nil
}

// WouldRestart reports whether Install with these options would stop a
// running service (cancelling its jobs).
func (m *Manager) WouldRestart(ctx context.Context, o InstallOptions) (bool, error) {
	if !o.Start {
		return false, nil
	}
	st, err := m.State(ctx)
	if err != nil || !st.Running {
		return false, err
	}
	changed, err := m.Changed()
	return changed || o.Restart, err
}

func (m *Manager) systemctl(ctx context.Context, args ...string) (string, error) {
	if m.Spec.Kind == KindSystemdUser {
		args = append([]string{"--user"}, args...)
	}
	return m.Cmd.Run(ctx, "systemctl", args...)
}

func (m *Manager) target() string { return fmt.Sprintf("gui/%d/%s", m.UID, m.Spec.Label()) }
func (m *Manager) domain() string { return fmt.Sprintf("gui/%d", m.UID) }

// InstallOptions control Install.
type InstallOptions struct {
	// Start starts the service if it isn't running, and restarts it if the
	// unit changed.
	Start bool
	// Restart restarts a running service even if the unit is unchanged.
	Restart bool
}

// Install writes the unit file if it changed and enables it. With Start
// it starts a stopped service and restarts a running one only when the
// unit changed (or Restart is set), because a restart cancels running
// jobs. It returns notes for the user.
func (m *Manager) Install(ctx context.Context, o InstallOptions) (notes []string, err error) {
	data, err := m.Spec.Render()
	if err != nil {
		return nil, err
	}
	changed, err := m.Changed()
	if err != nil {
		return nil, err
	}
	path := m.Spec.Path()
	if changed {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
		if m.Spec.Kind == KindLaunchd {
			if err := os.MkdirAll(filepath.Dir(m.Spec.LogFile()), 0o700); err != nil {
				return nil, err
			}
		}
		if err := writeFile(path, data, 0o644); err != nil {
			return nil, err
		}
	}
	if m.Spec.Kind == KindLaunchd {
		return m.installLaunchd(ctx, o, changed)
	}

	if changed {
		if _, err := m.systemctl(ctx, "daemon-reload"); err != nil {
			return notes, err
		}
	}
	if _, err := m.systemctl(ctx, "enable", m.Spec.Unit()); err != nil {
		return notes, err
	}
	if m.Spec.Kind == KindSystemdUser {
		notes = append(notes, m.linger(ctx)...)
	}
	if !o.Start {
		return notes, nil
	}
	st, err := m.State(ctx)
	if err != nil {
		return notes, err
	}
	switch {
	case !st.Running:
		_, err = m.systemctl(ctx, "start", m.Spec.Unit())
	case changed || o.Restart:
		_, err = m.systemctl(ctx, "restart", m.Spec.Unit())
	default:
		notes = append(notes, "unit unchanged and running, so not restarted (ghsr service restart restarts it)")
	}
	return notes, err
}

func (m *Manager) installLaunchd(ctx context.Context, o InstallOptions, changed bool) (notes []string, err error) {
	loaded := m.loaded(ctx)
	if !o.Start {
		switch {
		case loaded && changed:
			notes = append(notes, "the running agent keeps its old settings until: ghsr service restart")
		case !loaded:
			notes = append(notes, "it starts at your next login, or now with: ghsr service start")
		}
		return notes, nil
	}
	if loaded && !changed && !o.Restart {
		return append(notes, "agent unchanged and running, so not restarted (ghsr service restart restarts it)"), nil
	}
	return notes, m.reload(ctx, loaded)
}

// loaded reports whether launchd has the agent.
func (m *Manager) loaded(ctx context.Context) bool {
	_, err := m.Cmd.Run(ctx, "launchctl", "print", m.target())
	return err == nil
}

// reload (re)loads the agent from its plist: enable first (bootstrap
// refuses a disabled label), unload the old instance and wait until it has
// gone (it may take a while to cancel jobs), then bootstrap, retrying the
// "5: Input/output error" launchd returns while it is still tearing down.
func (m *Manager) reload(ctx context.Context, loaded bool) error {
	if _, err := m.Cmd.Run(ctx, "launchctl", "enable", m.target()); err != nil {
		return err
	}
	if loaded {
		_, _ = m.Cmd.Run(ctx, "launchctl", "bootout", m.target())
		if err := m.waitUnloaded(ctx); err != nil {
			return err
		}
	}
	var err error
	for attempt := range 3 {
		if attempt > 0 {
			m.sleep(time.Duration(attempt) * time.Second)
		}
		if _, err = m.Cmd.Run(ctx, "launchctl", "bootstrap", m.domain(), m.Spec.Path()); err == nil {
			return nil
		}
		if !strings.Contains(err.Error(), "Input/output error") && !strings.Contains(err.Error(), ": 5:") {
			return err
		}
	}
	return err
}

func (m *Manager) waitUnloaded(ctx context.Context) error {
	const step = 500 * time.Millisecond
	for range (StopTimeoutSeconds + 5) * int(time.Second/step) {
		if !m.loaded(ctx) {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		m.sleep(step)
	}
	return fmt.Errorf("%s is still loaded %ds after bootout", m.Spec.Label(), StopTimeoutSeconds+5)
}

func (m *Manager) sleep(d time.Duration) {
	if m.Sleep != nil {
		m.Sleep(d)
		return
	}
	time.Sleep(d)
}

// linger makes a user unit start at boot rather than at login, and keep
// running after logout. Most distributions let users turn it on for
// themselves; if not, say how.
func (m *Manager) linger(ctx context.Context) []string {
	if m.Account == "" {
		return nil
	}
	if out, err := m.Cmd.Run(ctx, "loginctl", "show-user", m.Account, "--property=Linger", "--value"); err == nil && strings.TrimSpace(out) == "yes" {
		return nil
	}
	if _, err := m.Cmd.Run(ctx, "loginctl", "enable-linger", m.Account); err == nil {
		return []string{"turned on lingering for " + m.Account + ", so ghsr starts at boot and keeps running after you log out"}
	}
	return []string{"ghsr runs while you are logged in. To start it at boot and keep it running after logout, run: sudo loginctl enable-linger " + m.Account}
}

// Uninstall stops and disables the service and removes the unit file.
func (m *Manager) Uninstall(ctx context.Context) error {
	path := m.Spec.Path()
	if !m.Installed() {
		return fmt.Errorf("no service installed at %s", path)
	}
	switch m.Spec.Kind {
	case KindLaunchd:
		_, _ = m.Cmd.Run(ctx, "launchctl", "bootout", m.target())
		return os.Remove(path)
	default:
		if _, err := m.systemctl(ctx, "disable", "--now", m.Spec.Unit()); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		_, err := m.systemctl(ctx, "daemon-reload")
		return err
	}
}

func (m *Manager) mustBeInstalled() error {
	if !m.Installed() {
		return fmt.Errorf("ghsr isn't installed as a service (%s missing); run: ghsr service install", m.Spec.Path())
	}
	return nil
}

// Start starts the service.
func (m *Manager) Start(ctx context.Context) error {
	if err := m.mustBeInstalled(); err != nil {
		return err
	}
	if m.Spec.Kind == KindLaunchd {
		if m.loaded(ctx) {
			_, err := m.Cmd.Run(ctx, "launchctl", "kickstart", m.target())
			return err
		}
		return m.reload(ctx, false)
	}
	_, err := m.systemctl(ctx, "start", m.Spec.Unit())
	return err
}

// Stop stops the service; running jobs are cancelled and deregistered.
// A launchd agent starts again at the next login.
func (m *Manager) Stop(ctx context.Context) error {
	if err := m.mustBeInstalled(); err != nil {
		return err
	}
	if m.Spec.Kind == KindLaunchd {
		// KeepAlive would restart a killed agent: unload it instead.
		if !m.loaded(ctx) {
			return nil
		}
		if _, err := m.Cmd.Run(ctx, "launchctl", "bootout", m.target()); err != nil {
			return err
		}
		return m.waitUnloaded(ctx)
	}
	_, err := m.systemctl(ctx, "stop", m.Spec.Unit())
	return err
}

// Restart restarts the service, for example after upgrading ghsr.
func (m *Manager) Restart(ctx context.Context) error {
	if err := m.mustBeInstalled(); err != nil {
		return err
	}
	if m.Spec.Kind == KindLaunchd {
		if !m.loaded(ctx) {
			return m.reload(ctx, false)
		}
		_, err := m.Cmd.Run(ctx, "launchctl", "kickstart", "-k", m.target())
		return err
	}
	_, err := m.systemctl(ctx, "restart", m.Spec.Unit())
	return err
}

var (
	launchdState = regexp.MustCompile(`(?m)^\s*state = (\S+)`)
	launchdPID   = regexp.MustCompile(`(?m)^\s*pid = (\d+)`)
	launchdExit  = regexp.MustCompile(`(?m)^\s*last exit code = (.+)$`)
)

// State asks the service manager about the service.
func (m *Manager) State(ctx context.Context) (State, error) {
	st := State{Installed: m.Installed()}
	if !st.Installed {
		st.Detail = "not installed"
		return st, nil
	}
	if m.Spec.Kind == KindLaunchd {
		out, err := m.Cmd.Run(ctx, "launchctl", "print", m.target())
		if err != nil {
			st.Detail = "not loaded (starts at next login, or: ghsr service start)"
			return st, nil
		}
		state := "unknown"
		if s := launchdState.FindStringSubmatch(out); s != nil {
			state = s[1]
		}
		st.Running = state == "running"
		if s := launchdPID.FindStringSubmatch(out); s != nil {
			st.PID, _ = strconv.Atoi(s[1])
		}
		st.Detail = state
		if s := launchdExit.FindStringSubmatch(out); s != nil && !st.Running {
			st.Detail += ", last exit code " + strings.TrimSpace(s[1])
		}
		return st, nil
	}
	out, _ := m.systemctl(ctx, "show", m.Spec.Unit(), "--property=ActiveState,SubState,MainPID", "--no-pager")
	props := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			props[k] = v
		}
	}
	if props["ActiveState"] == "" {
		return st, fmt.Errorf("systemctl show %s: %s", m.Spec.Unit(), out)
	}
	st.Running = props["ActiveState"] == "active"
	st.PID, _ = strconv.Atoi(props["MainPID"])
	st.Detail = props["ActiveState"] + " (" + props["SubState"] + ")"
	return st, nil
}

// Logs shows the service's output: the journal on Linux, the log file on
// macOS. lines is how many recent lines; follow keeps printing new ones.
func (m *Manager) Logs(ctx context.Context, out, errOut io.Writer, lines int, follow bool) error {
	if err := m.mustBeInstalled(); err != nil {
		return err
	}
	var name string
	var args []string
	if m.Spec.Kind == KindLaunchd {
		name = "tail"
		args = []string{"-n", strconv.Itoa(lines)}
		if follow {
			args = append(args, "-F")
		}
		args = append(args, m.Spec.LogFile())
		if _, err := os.Stat(m.Spec.LogFile()); errors.Is(err, os.ErrNotExist) && !follow {
			fmt.Fprintf(errOut, "no log yet at %s\n", m.Spec.LogFile())
			return nil
		}
	} else {
		name = "journalctl"
		if m.Spec.Kind == KindSystemdUser {
			args = append(args, "--user")
		}
		args = append(args, "--unit", m.Spec.Unit(), "--lines", strconv.Itoa(lines), "--no-pager")
		if follow {
			args = append(args, "--follow")
		}
	}
	err := m.Cmd.Attach(ctx, out, errOut, name, args...)
	if ctx.Err() != nil {
		return nil // Ctrl-C while following
	}
	return err
}

// writeFile replaces path atomically.
func writeFile(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// LookPath is exec.LookPath, swappable in tests.
var LookPath = exec.LookPath
