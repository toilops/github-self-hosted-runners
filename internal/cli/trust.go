package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/toilops/github-self-hosted-runners/internal/service"
)

// checkServiceBinary refuses a system unit whose binary someone other than
// root (or the account the unit runs as) could replace: whatever they put
// there would run as that account at the next restart.
func checkServiceBinary(h *host, spec service.Spec) error {
	if spec.Kind != service.KindSystemdSystem {
		return nil // user services run as whoever owns the files
	}
	trusted := []uint32{0}
	if u, err := h.lookup(spec.User); err == nil {
		if uid, err := strconv.ParseUint(u.Uid, 10, 32); err == nil {
			trusted = append(trusted, uint32(uid))
		}
	}
	return h.binaryCheck(spec.Binary, trusted)
}

// replaceableError is a file or directory on the way to the binary that an
// untrusted account can change.
type replaceableError struct{ path, why string }

func (e *replaceableError) Error() string { return fmt.Sprintf("%s is %s", e.path, e.why) }

// checkNotReplaceable walks from / to path, following symlinks, and
// returns a *replaceableError for the first step that an account outside
// trusted could swap or rewrite. ACLs aren't looked at.
func checkNotReplaceable(path string, trusted []uint32) error {
	path, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	todo := strings.Split(path, "/")
	at := "/"
	if err := checkOwner(at, trusted); err != nil {
		return err
	}
	for links := 0; len(todo) > 0; {
		name := todo[0]
		todo = todo[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			at = filepath.Dir(at)
			continue
		}
		next := filepath.Join(at, name)
		if err := checkOwner(next, trusted); err != nil {
			return err
		}
		target, err := os.Readlink(next)
		if err != nil {
			at = next // not a symlink
			continue
		}
		if links++; links > 40 {
			return fmt.Errorf("%s: too many symlinks", path)
		}
		if filepath.IsAbs(target) {
			at = "/"
		}
		todo = append(strings.Split(target, "/"), todo...)
	}
	return nil
}

func checkOwner(path string, trusted []uint32) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if !slices.Contains(trusted, st.Uid) {
		return &replaceableError{path, fmt.Sprintf("owned by uid %d", st.Uid)}
	}
	// A symlink's own mode means nothing. In a sticky directory (/tmp),
	// only an entry's owner can replace it, and that is checked next.
	if fi.Mode()&os.ModeSymlink != 0 || fi.IsDir() && fi.Mode()&os.ModeSticky != 0 {
		return nil
	}
	if fi.Mode().Perm()&0o002 != 0 {
		return &replaceableError{path, "writable by everyone"}
	}
	if fi.Mode().Perm()&0o020 != 0 && !groupTrusted(st.Gid, trusted) {
		return &replaceableError{path, fmt.Sprintf("writable by group %d", st.Gid)}
	}
	return nil
}

// groupTrusted reports whether a group holds only trusted accounts. Debian
// makes /usr/local/bin writable by the group staff, which is empty unless
// an administrator adds someone. A group that isn't in /etc/group (LDAP)
// isn't trusted.
func groupTrusted(gid uint32, trusted []uint32) bool {
	group, err1 := os.ReadFile("/etc/group")
	passwd, err2 := os.ReadFile("/etc/passwd")
	if errors.Join(err1, err2) != nil {
		return gid == 0
	}
	return onlyTrustedMembers(string(group), string(passwd), gid, trusted)
}

func onlyTrustedMembers(group, passwd string, gid uint32, trusted []uint32) bool {
	id := strconv.FormatUint(uint64(gid), 10)
	found := false
	members := map[string]bool{}
	for _, line := range strings.Split(group, "\n") {
		if f := strings.Split(line, ":"); len(f) == 4 && f[2] == id {
			found = true
			for _, m := range strings.Split(f[3], ",") {
				if m = strings.TrimSpace(m); m != "" {
					members[m] = true
				}
			}
		}
	}
	for _, line := range strings.Split(passwd, "\n") {
		f := strings.Split(line, ":")
		if len(f) < 4 {
			continue
		}
		if f[3] != id && !members[f[0]] {
			continue
		}
		uid, err := strconv.ParseUint(f[2], 10, 32)
		if err != nil || !slices.Contains(trusted, uint32(uid)) {
			return false
		}
		delete(members, f[0])
	}
	return found && len(members) == 0 // a member we can't look up isn't trusted
}

func isReplaceable(err error) bool {
	var r *replaceableError
	return errors.As(err, &r)
}
