package config

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// checkConfigFile refuses a config file (or its directory) that other
// users can write: the file decides where the GitHub credential is sent and
// what gets built. Under root, the file must also be owned by root.
func checkConfigFile(path string) error {
	for _, p := range []string{path, filepath.Dir(path)} {
		fi, err := os.Stat(p)
		if err != nil {
			return err
		}
		mode := fi.Mode()
		if mode.Perm()&0o022 != 0 && !(mode.IsDir() && mode&os.ModeSticky != 0) {
			return fmt.Errorf("%s is writable by other users (mode %04o); run: chmod go-w %s", p, mode.Perm(), p)
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 && st.Uid != 0 {
			return fmt.Errorf("%s is not owned by root, but ghsr is running as root; use a root-owned config (e.g. %s) or run ghsr as that user", p, SystemPath)
		}
	}
	return nil
}
