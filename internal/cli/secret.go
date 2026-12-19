package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/toilops/github-self-hosted-runners/internal/config"
	"github.com/toilops/github-self-hosted-runners/internal/github"
	"github.com/toilops/github-self-hosted-runners/internal/secret"
	"go.yaml.in/yaml/v3"
)

// Default secret names.
const (
	defaultKeyName   = "ghsr-app-key"
	defaultTokenName = "ghsr-token"
)

func (a *app) secretCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "secret",
		Short: "Keep the GitHub App key or token encrypted (systemd credentials, macOS keychain)",
		Long: `Moves the GitHub App private key (or a personal access token) out of a
plain file into encrypted storage:

  Linux   systemd credentials: encrypted with the machine's TPM if it has
          one, and a host key only root can read, in
          /etc/credstore.encrypted/<name>. systemd decrypts it only for the
          ghsr service (LoadCredentialEncrypted=). Needs root and a system
          unit (sudo ghsr service install).
  macOS   the login keychain (service "ghsr"), unlocked while you are
          logged in, which is when the LaunchAgent runs.

The config then names the secret instead of the file:
  private_key_secret: systemd-creds:ghsr-app-key`,
	}

	var name, store string
	var removeSource, noConfig bool
	imp := &cobra.Command{
		Use:   "import FILE",
		Short: "Encrypt an existing key or token file and point the config at it",
		Long: `Encrypts FILE (a GitHub App .pem or a file holding a token; - reads stdin)
into the secret store, checks it reads back, and, when the config refers to
FILE, rewrites that line to use the secret. With --remove-source it then
overwrites and deletes FILE.`,
		Example: `  sudo ghsr secret import /root/github_credential --remove-source   # Linux, then: sudo ghsr service install
  ghsr secret import ~/.config/ghsr/app.pem --remove-source           # macOS keychain`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return a.secretImport(cmd.Context(), args[0], name, store, removeSource, noConfig)
		},
	}
	imp.Flags().StringVar(&name, "name", "", "secret name (default "+defaultKeyName+", or "+defaultTokenName+" for a token)")
	imp.Flags().StringVar(&store, "store", secret.DefaultStore(), "where to keep it: "+secret.Systemd+" or "+secret.Keychain)
	imp.Flags().BoolVar(&removeSource, "remove-source", false, "overwrite and delete FILE once the secret is stored and the config updated")
	imp.Flags().BoolVar(&noConfig, "no-config", false, "don't change the config file")

	var delName, delStore string
	var delForce bool
	del := &cobra.Command{
		Use:   "delete",
		Short: "Delete a stored secret",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			r, err := secret.Parse(delStore + ":" + delName)
			if err != nil {
				return usageError{err}
			}
			if c, err := config.Load(a.configPath); err == nil && !delForce && slices.Contains(c.Secrets(), r) {
				return fmt.Errorf("%s still uses %s; ghsr would stop working at its next start. Change the config first, or pass --force", a.configPath, r)
			}
			if err := a.secretStore().Delete(cmd.Context(), r); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "deleted %s\n", r)
			return nil
		},
	}
	del.Flags().StringVar(&delName, "name", defaultKeyName, "secret name")
	del.Flags().StringVar(&delStore, "store", secret.DefaultStore(), "store: "+secret.Systemd+" or "+secret.Keychain)
	del.Flags().BoolVar(&delForce, "force", false, "delete even if the config still uses it")

	cmd.AddCommand(imp, del)
	return cmd
}

func (a *app) secretImport(ctx context.Context, file, name, store string, removeSource, noConfig bool) error {
	if store == secret.Keychain && runtime.GOOS == "darwin" && os.Geteuid() == 0 {
		return errors.New("under sudo this would go to root's keychain, which the LaunchAgent never reads: run it without sudo")
	}
	if store == secret.Systemd {
		// Fail before touching anything on hosts without systemd 250+.
		if err := a.secretStore().CheckSystemd(ctx); err != nil {
			return err
		}
	}
	var data []byte
	var err error
	if file == "-" {
		data, err = io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
		removeSource = false
	} else {
		data, err = os.ReadFile(file)
	}
	if err != nil {
		return err
	}
	isKey := bytes.Contains(data, []byte("PRIVATE KEY-----"))
	if isKey {
		if _, err := github.ParsePrivateKey(data); err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
	} else {
		tok := strings.TrimSpace(string(data))
		if tok == "" || strings.ContainsAny(tok, " \t\r\n") {
			return fmt.Errorf("%s is neither a PEM private key nor a single-line token", file)
		}
		data = []byte(tok)
	}
	if name == "" {
		name = defaultKeyName
		if !isKey {
			name = defaultTokenName
		}
	}
	ref, err := secret.Parse(store + ":" + name)
	if err != nil {
		return usageError{err}
	}

	s := a.secretStore()
	if err := s.Write(ctx, ref, data); err != nil {
		return err
	}
	back, err := s.Read(ctx, ref)
	if err != nil {
		return fmt.Errorf("stored %s but can't read it back: %w", ref, err)
	}
	if !bytes.Equal(bytes.TrimSpace(back), bytes.TrimSpace(data)) {
		return fmt.Errorf("stored %s but it reads back different; the source file was left alone", ref)
	}
	where := "the login keychain"
	if ref.Store == secret.Systemd {
		where = secret.CredPath(ref.Name)
	}
	fmt.Fprintf(a.out, "stored %s in %s\n", ref, where)

	configUpdated := false
	key := "private_key_secret"
	if !isKey {
		key = "secret"
	}
	if !noConfig && file != "-" {
		switch updated, err := rewriteConfigRef(a.configPath, file, ref.String()); {
		case err != nil:
			fmt.Fprintf(a.errOut, "config not changed: %v\n", err)
		case updated:
			configUpdated = true
			fmt.Fprintf(a.out, "updated %s to use %s\n", a.configPath, ref)
		}
	}
	if !configUpdated {
		section := "auth.github_app"
		if !isKey {
			section = "auth.token"
		}
		fmt.Fprintf(a.out, "in your config, under %s, replace the file setting with:\n  %s: %s\n", section, key, ref)
	}

	if removeSource {
		if !configUpdated {
			fmt.Fprintf(a.errOut, "left %s in place: the config still needs it until you change it\n", file)
		} else if err := wipe(file); err != nil {
			fmt.Fprintf(a.errOut, "removing %s: %v\n", file, err)
		} else {
			fmt.Fprintf(a.out, "overwrote and removed %s (on SSDs and copy-on-write filesystems, old blocks may survive; consider rotating the key)\n", file)
		}
	}

	var next string
	if ref.Store == secret.Systemd {
		install := "sudo ghsr service install"
		if u := fileOwner(a.configPath); u != "" && u != "root" {
			install = fmt.Sprintf("sudo ghsr service install --system --user %s -c %s", u, a.configPath)
		} else if configUpdated {
			install += " -c " + a.configPath
		}
		next = "rewrite the service so systemd loads the credential: " + install + "\nthen check it: sudo ghsr doctor"
	} else {
		next = "restart the service if it runs: ghsr service restart\nthen check it: ghsr doctor"
	}
	fmt.Fprintln(a.out, "next:", next)
	return nil
}

var fileKeyRE = regexp.MustCompile(`(?m)^([ \t]*)(private_key_file|file):(.*)$`)

// rewriteConfigRef replaces the config line whose key file is file with a
// reference to the secret, keeping everything else (comments included).
func rewriteConfigRef(configPath, file, ref string) (bool, error) {
	// Write through a symlinked config to the file it points at.
	if real, err := filepath.EvalSymlinks(configPath); err == nil {
		configPath = real
	}
	data, err := os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	fi, err := os.Stat(configPath)
	if err != nil {
		return false, err
	}
	target, err := canonical(file)
	if err != nil {
		return false, err
	}
	dir := filepath.Dir(configPath)
	n := 0
	out := fileKeyRE.ReplaceAllFunc(data, func(line []byte) []byte {
		m := fileKeyRE.FindSubmatch(line)
		var v string
		if yaml.Unmarshal(m[3], &v) != nil || v == "" {
			return line
		}
		c := &config.Config{Dir: dir}
		if p, err := canonical(c.Path(v)); err != nil || p != target {
			return line
		}
		n++
		newKey := "private_key_secret"
		if string(m[2]) == "file" {
			newKey = "secret"
		}
		return fmt.Appendf(nil, "%s%s: %s   # was %s: %s", m[1], newKey, ref, m[2], yamlQuote(v))
	})
	if n == 0 {
		return false, nil
	}
	if _, err := config.Parse(out); err != nil {
		return false, fmt.Errorf("the change would make the config invalid: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".config-*.yaml")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return false, err
	}
	if err := tmp.Chmod(fi.Mode().Perm()); err != nil {
		tmp.Close()
		return false, err
	}
	// Under sudo the new file would be root's; keep the original owner, or
	// a service running as that account can't read its config any more.
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
		if err := tmp.Chown(int(st.Uid), int(st.Gid)); err != nil {
			tmp.Close()
			return false, err
		}
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	return true, os.Rename(tmp.Name(), configPath)
}

func canonical(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		return r, nil
	}
	return filepath.Clean(abs), nil
}

// fileOwner is the user name owning path, or "".
func fileOwner(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	u, err := user.LookupId(strconv.FormatUint(uint64(st.Uid), 10))
	if err != nil {
		return ""
	}
	return u.Username
}

// wipe overwrites a file with zeros before removing it. It refuses a
// symlink or anything but a regular file, rather than zero a target the
// user didn't name.
func wipe(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file (a symlink?); remove it yourself", path)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	fi, err = f.Stat()
	if err == nil {
		_, err = f.Write(make([]byte, fi.Size()))
	}
	if err == nil {
		err = f.Sync()
	}
	f.Close()
	if err != nil {
		return err
	}
	return os.Remove(path)
}
