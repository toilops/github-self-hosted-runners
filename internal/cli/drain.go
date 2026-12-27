package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/toilops/github-self-hosted-runners/internal/service"
)

// How `ghsr service restart --drain` and `stop --drain` work: the CLI sends
// SIGUSR1 to the running ghsr up, which finishes its jobs, records that it
// has drained, and then waits to be stopped rather than exiting, because
// systemd and launchd would start it again at once. The CLI watches for that
// record and only then asks the service manager to restart or stop it, so the
// manager's stop timeout never applies to a job.

// drainHold is how long a drained ghsr up waits to be stopped. If the CLI
// that asked has gone away, it exits after this, and the service manager
// starts it again, so an interrupted drain can't leave a service that runs
// but serves nothing.
const drainHold = time.Minute

// Drain states in the state file.
const (
	drainReady   = "ready"    // running, and understands SIGUSR1
	drainRunning = "draining" // finishing jobs
	drainDone    = "drained"  // no jobs left, waiting to be stopped
)

// drain is the draining side: one ghsr up process.
type drain struct {
	started chan struct{} // closed when a drain starts
	path    string        // state file
	log     *slog.Logger
	hold    time.Duration
	begun   atomic.Bool
	service bool // set before started closes: asked for by SIGUSR1
}

// startDrain makes this process drainable and says so in the state file.
// The caller must hold the installation's lock.
func (a *app) startDrain(own string, log *slog.Logger) (*drain, error) {
	dir, err := stateDir()
	if err != nil {
		return nil, err
	}
	d := &drain{started: make(chan struct{}), path: drainPath(dir, own), log: log, hold: drainHold}
	a.drain.Store(d) // before the file: from then on SIGUSR1 must be safe
	if err := d.write(drainReady); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *drain) write(state string) error {
	return os.WriteFile(d.path, fmt.Appendf(nil, "%d %s\n", os.Getpid(), state), 0o600)
}

func (d *drain) close() { os.Remove(d.path) }

// begin starts a drain; it reports false if one had already started.
func (d *drain) begin(service bool) bool {
	if !d.begun.CompareAndSwap(false, true) {
		return false
	}
	d.service = service
	if err := d.write(drainRunning); err != nil {
		d.log.Warn("could not record that a drain started", "err", err)
	}
	close(d.started)
	return true
}

// finish is called once every runner has stopped. After a drain asked for
// with SIGUSR1 it reports that and waits to be stopped.
func (d *drain) finish(ctx context.Context) {
	select {
	case <-d.started:
	default:
		return
	}
	if !d.service || ctx.Err() != nil {
		return
	}
	if err := d.write(drainDone); err != nil {
		d.log.Error("could not record that the drain finished", "err", err)
		return
	}
	d.log.Info("drained; waiting to be stopped", "exits_in", d.hold)
	select {
	case <-ctx.Done():
	case <-time.After(d.hold):
		d.log.Info("nothing stopped ghsr after the drain; exiting")
	}
}

// handleSignals turns signals into a stop or, while ghsr up runs, a drain:
// SIGUSR1 drains, the first Ctrl-C drains and the next one stops, and
// SIGTERM always stops. For every other command Ctrl-C stops.
func (a *app) handleSignals(sigs <-chan os.Signal, stop func()) {
	for sig := range sigs {
		d := a.drain.Load()
		switch sig {
		case syscall.SIGUSR1:
			if d != nil && d.begin(true) {
				d.log.Info("draining: finishing running jobs and taking no new ones")
			}
		case os.Interrupt:
			if d != nil && d.begin(false) {
				d.log.Info("stopping once running jobs finish; press Ctrl-C again to cancel them")
				continue
			}
			stop()
		default:
			stop()
		}
	}
}

func drainPath(dir, own string) string { return filepath.Join(dir, own+".drain") }

// serviceDrainPaths are the places an installed service, which may run as
// another user than whoever asks, can keep its state file.
func serviceDrainPaths(h *host, spec service.Spec) []string {
	own := owner(spec.Config)
	if spec.Kind == service.KindSystemdSystem {
		if u, err := h.lookup(spec.User); err == nil && u.Uid == "0" {
			return []string{drainPath(rootStateDir, own)}
		}
	}
	paths := []string{drainPath(userStateDir(spec.Home), own)}
	if runsAsCaller(h, spec) {
		// The service may have been given our $XDG_STATE_HOME.
		if dir, err := stateDir(); err == nil {
			paths = append(paths, drainPath(dir, own))
		}
	}
	return paths
}

// findDrain returns the first of paths that process pid keeps its state in,
// and that state, or "" if it is in none of them.
func findDrain(paths []string, pid int) (path, state string, err error) {
	for _, p := range paths {
		s, rerr := readDrain(p, pid)
		if s != "" {
			return p, s, nil
		}
		err = errors.Join(err, rerr)
	}
	return "", "", err
}

// readDrain returns the state recorded by process pid, or "" if there is
// none: the file is missing or was left by another process. Root may be
// reading a file that the service's account controls, so it only reads a
// little of a regular file.
func readDrain(path string, pid int) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return "", err
	} else if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, 64))
	if err != nil {
		return "", err
	}
	p, state, _ := strings.Cut(strings.TrimSpace(string(data)), " ")
	if p != strconv.Itoa(pid) {
		return "", nil
	}
	return state, nil
}

type drainOpts struct {
	drain   bool
	timeout time.Duration
}

func (o *drainOpts) flags(cmd *cobra.Command, verb string) {
	cmd.Flags().BoolVar(&o.drain, "drain", false, "take no new jobs and let running ones finish, then "+verb)
	cmd.Flags().DurationVar(&o.timeout, "timeout", 0, "with --drain, "+verb+" anyway after this long, cancelling jobs still running, e.g. 30m (default: wait for them; resources.max_job_duration still applies)")
}

func (o *drainOpts) validate() error {
	switch {
	case o.timeout < 0:
		return usageError{errors.New("--timeout must be positive")}
	case o.timeout > 0 && !o.drain:
		return usageError{errors.New("--timeout only applies to --drain")}
	}
	return nil
}

// drainService lets a running service finish its jobs, if o asks for that.
// When it returns nil the caller can go on to stop or restart the service:
// it has drained, wasn't running, or the timeout has passed.
func (a *app) drainService(ctx context.Context, h *host, m *service.Manager, o drainOpts, verb string) error {
	if err := o.validate(); err != nil || !o.drain {
		return err
	}
	st, err := m.State(ctx)
	if err != nil {
		return err
	}
	if !st.Running || st.PID <= 0 {
		return nil
	}
	if m.Spec.Kind == service.KindSystemdSystem && h.euid != 0 {
		return errors.New("draining a system service needs root: run with sudo")
	}
	// What is running is the installed unit; for install, m.Spec is the new one.
	spec, err := service.ReadInstalled(m.Spec.Path())
	if err != nil {
		return err
	}
	path, state, err := findDrain(serviceDrainPaths(h, spec), st.PID)
	if err != nil {
		return err
	}
	if state == "" {
		// SIGUSR1 would kill a ghsr that doesn't handle it, and its jobs.
		return fmt.Errorf("the running ghsr (pid %d) can't drain: it is still starting, or it is a version from before --drain. If it is the older version, run this once without --drain when no jobs are running", st.PID)
	}
	if err := h.kill(st.PID, syscall.SIGUSR1); err != nil {
		return fmt.Errorf("asking ghsr (pid %d) to drain: %w", st.PID, err)
	}
	fmt.Fprintf(a.out, "draining: no new jobs; will %s once running jobs finish (ghsr logs -f%s%s shows them)\n", verb, a.nameFlag(m.Spec.Name), systemFlag(h, m.Spec))

	var timeout <-chan time.Time
	if o.timeout > 0 {
		timeout = time.After(o.timeout)
	}
	tick := time.NewTicker(h.drainPoll)
	defer tick.Stop()
	report := time.NewTicker(h.drainReport)
	defer report.Stop()
	start := time.Now()
	for {
		// The process first: it removes the file as it exits.
		gone := errors.Is(h.kill(st.PID, 0), syscall.ESRCH)
		if state, err := readDrain(path, st.PID); err != nil {
			return err
		} else if state == drainDone && !gone {
			return nil
		}
		if gone {
			return fmt.Errorf("ghsr (pid %d) exited while draining, so the service manager may have started it again; check ghsr service status, then %s it again if needed", st.PID, verb)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("stopped waiting; ghsr still finishes its running jobs, then starts again. To %s it now and cancel them, run it without --drain%s", verb, map[bool]string{true: " and with --force"}[verb == "restart"])
		case <-timeout:
			fmt.Fprintf(a.errOut, "warning: jobs still running after %s; cancelling them\n", o.timeout)
			return nil
		case <-report.C:
			a.reportDrain(ctx, h, spec, time.Since(start), o)
		case <-tick.C:
		}
	}
}

// reportDrain says what a drain that is taking a while is waiting for.
func (a *app) reportDrain(ctx context.Context, h *host, spec service.Spec, waited time.Duration, o drainOpts) {
	n, err := a.busyJobs(ctx, h, spec)
	if ctx.Err() != nil {
		return
	}
	why := fmt.Sprintf("%d job(s) running", n)
	switch {
	case err != nil:
		why = fmt.Sprintf("couldn't ask GitHub which runners are busy (%v); until ghsr can, it keeps idle runners too, and they may still get a job", err)
	case n == 0:
		why = "no jobs running according to GitHub, but some runners are still being removed; ghsr logs says why"
	}
	if o.timeout == 0 {
		why += ". To limit the wait, press Ctrl-C and run this again with --timeout"
	}
	fmt.Fprintf(a.errOut, "still draining after %s: %s\n", waited.Round(time.Second), why)
}
