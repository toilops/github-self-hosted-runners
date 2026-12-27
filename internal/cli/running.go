package cli

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/toilops/github-self-hosted-runners/internal/service"
)

// ghsr up records its version next to its lock file. Replacing the binary
// at the same path leaves the old process running and the unit unchanged,
// so this record is the only sign that a service needs a restart.

// rootStateDir holds root's lock files. Tests replace it.
var rootStateDir = "/run/ghsr"

func userStateDir(home string) string { return filepath.Join(home, ".local", "state", "ghsr") }

// versionPath is the version record that goes with a lock file.
func versionPath(lock string) string { return strings.TrimSuffix(lock, ".lock") + ".version" }

// runningVersion is the version of ghsr the service's process is running.
// known is false when that can't be told: it isn't running, or its lock
// file isn't there or isn't readable by this user. A known but empty
// version is a ghsr from before versions were recorded.
func runningVersion(h *host, spec service.Spec, st service.State) (v string, known bool) {
	if !st.Running || st.PID <= 0 {
		return "", false
	}
	own := owner(spec.Config)
	dir := userStateDir(spec.Home)
	if spec.Kind == service.KindSystemdSystem && spec.User == "root" {
		dir = rootStateDir
	}
	paths := []string{filepath.Join(dir, own+".lock")}
	if runsAsCaller(h, spec) {
		// The service may have been given our $XDG_STATE_HOME.
		if p, err := lockPath(own); err == nil {
			paths = append(paths, p)
		}
	}
	for _, p := range paths {
		// Only a lock naming the service's own pid says anything about it.
		data, err := readSmall(p)
		if err != nil || strings.TrimSpace(string(data)) != strconv.Itoa(st.PID) {
			continue
		}
		data, err = readSmall(versionPath(p))
		if err != nil && !os.IsNotExist(err) {
			return "", false
		}
		pid, v, _ := strings.Cut(strings.TrimSpace(string(data)), " ")
		if pid != strconv.Itoa(st.PID) || !versionTextRE.MatchString(v) {
			return "", true // left by another run, or not ours
		}
		return v, true
	}
	return "", false
}

var versionTextRE = regexp.MustCompile(`^[0-9A-Za-z.+-]{1,128}$`)

// readSmall reads a state file. Root reads these from the home directory
// of the account a service runs as, so it doesn't follow a symlink there,
// wait on a pipe or read without end.
func readSmall(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s isn't a regular file", path)
	}
	return io.ReadAll(io.LimitReader(f, 256))
}

// versionRecorded reports whether lock could record this process's version.
func versionRecorded(own string) bool {
	path, err := lockPath(own)
	if err != nil {
		return false
	}
	data, err := readSmall(versionPath(path))
	return err == nil && string(data) == versionRecord()
}

func versionRecord() string { return fmt.Sprintf("%d %s\n", os.Getpid(), version()) }

// outdatedProcess says so when the service still runs another version than
// the binary its unit names, or returns "". It only knows that binary's
// version when it is this ghsr.
func outdatedProcess(h *host, spec service.Spec, st service.State) string {
	self, err := h.executable()
	if err != nil || !sameFile(spec.Binary, self) {
		return ""
	}
	have, known := runningVersion(h, spec, st)
	installed := version()
	switch {
	case !known || strings.TrimPrefix(have, "v") == strings.TrimPrefix(installed, "v"):
		return ""
	case have == "":
		return fmt.Sprintf("the running process is from an older ghsr, not the installed %s", installed)
	}
	return fmt.Sprintf("the running process is still ghsr %s, not the installed %s", have, installed)
}
