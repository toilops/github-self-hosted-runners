package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeCurl serves release files from $RELEASE, and the latest-release
// redirect, to install.sh.
const fakeCurl = `#!/bin/sh
for url; do :; done
[ "$1 $2 $3" = "--proto =https --tlsv1.2" ] || exit 3
shift 3
case "$1" in
-fsSLI) echo "https://github.com/toilops/github-self-hosted-runners/releases/tag/v1.2.3" ;;
-fsSLo) case "$url" in */download/v1.2.3/*) cp "$RELEASE/${url##*/}" "$2" ;; *) exit 22 ;; esac ;;
*) exit 2 ;;
esac
`

// fakeCosign passes or fails verify-blob, and checks the identity and, for
// cosign 2, the bundle flag asked for.
const fakeCosign = `#!/bin/sh
case "$*" in
version) echo "GitVersion:    $COSIGN_VERSION"; exit ;;
*--help*) case "$COSIGN_VERSION" in v2.6*) echo "  --new-bundle-format=false:" ;; esac; exit ;;
esac
case "$COSIGN_VERSION $*" in v2*--new-bundle-format*) ;; v2*) exit 8 ;; *--new-bundle-format*) exit 7 ;; esac
case "$*" in *release.yml@refs/tags/v1.2.3*) exit "$COSIGN_EXIT" ;; esac
exit 9
`

func TestInstallScript(t *testing.T) {
	script, err := filepath.Abs("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}
	archive := fmt.Sprintf("ghsr_1.2.3_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)

	for _, tc := range []struct {
		name       string
		sums       string // overrides the checksums file
		env        []string
		cosign     string // its version; "" when it isn't installed
		cosignExit string
		other      bool // an older ghsr is on PATH already
		want       string
		fails      bool
	}{
		{name: "latest", want: "checksum verified"},
		{name: "chosen version", env: []string{"GHSR_VERSION=v1.2.3"}, want: "installed ghsr 1.2.3"},
		{name: "no such version", env: []string{"GHSR_VERSION=9.9.9"}, want: "couldn't download", fails: true},
		{name: "bad checksum", sums: strings.Repeat("0", 64) + "  " + archive + "\n", want: "checksum mismatch", fails: true},
		{name: "not in checksums", sums: strings.Repeat("0", 64) + "  other.tar.gz\n", want: "doesn't list", fails: true},
		{name: "good signature", cosign: "v3.1.6", cosignExit: "0", want: "signature verified"},
		{name: "good signature, cosign 2", cosign: "v2.6.1", cosignExit: "0", want: "signature verified"},
		{name: "bad signature", cosign: "v3.1.6", cosignExit: "1", want: "couldn't verify the signature", fails: true},
		{name: "signature required", env: []string{"GHSR_REQUIRE_SIGNATURE=1"}, want: "GHSR_REQUIRE_SIGNATURE", fails: true},
		{name: "signature required, old cosign", env: []string{"GHSR_REQUIRE_SIGNATURE=1"}, cosign: "v2.2.0", want: "GHSR_REQUIRE_SIGNATURE", fails: true},
		{name: "signature required and good", env: []string{"GHSR_REQUIRE_SIGNATURE=1"}, cosign: "v3.1.6", cosignExit: "0", want: "signature verified"},
		{name: "another ghsr first on PATH", other: true, want: "is another ghsr, and comes first on your PATH"},
		{name: "old cosign", cosign: "v2.2.0", cosignExit: "1", want: "too old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			release, bin, dest := filepath.Join(dir, "release"), filepath.Join(dir, "bin"), filepath.Join(dir, "dest")
			for _, d := range []string{release, bin, dest} {
				os.Mkdir(d, 0o755)
			}
			data := tarball(t, "#!/bin/sh\necho ghsr 1.2.3\n")
			sums := tc.sums
			if sums == "" {
				sums = fmt.Sprintf("%x  %s\n", sha256.Sum256(data), archive)
			}
			os.WriteFile(filepath.Join(release, archive), data, 0o644)
			os.WriteFile(filepath.Join(release, "ghsr_1.2.3_SHA256SUMS"), []byte(sums), 0o644)
			os.WriteFile(filepath.Join(release, "ghsr_1.2.3_SHA256SUMS.sigstore.json"), []byte("{}"), 0o644)
			os.WriteFile(filepath.Join(bin, "curl"), []byte(fakeCurl), 0o755)
			// Only the tools the script needs, so a cosign on this machine
			// isn't found.
			for _, tool := range []string{"sh", "uname", "sysctl", "mktemp", "rm", "cp", "cat", "cut", "awk", "grep", "sed", "cmp", "tar", "gzip", "install", "mv", "mkdir", "sha256sum", "shasum", "perl"} {
				for _, d := range []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"} {
					if p := filepath.Join(d, tool); fileExists(p) {
						os.Symlink(p, filepath.Join(bin, tool))
						break
					}
				}
			}
			if tc.cosign != "" {
				os.WriteFile(filepath.Join(bin, "cosign"), []byte(fakeCosign), 0o755)
			}
			if tc.other {
				os.WriteFile(filepath.Join(bin, "ghsr"), []byte("#!/bin/sh\n"), 0o755)
			}
			// An earlier version stays put when the install fails.
			target := filepath.Join(dest, "ghsr")
			os.WriteFile(target, []byte("old"), 0o755)

			cmd := exec.Command("/bin/sh", script)
			cmd.Env = append([]string{"PATH=" + bin, "TMPDIR=" + dir, "RELEASE=" + release, "GHSR_INSTALL_DIR=" + dest,
				"COSIGN_VERSION=" + tc.cosign, "COSIGN_EXIT=" + tc.cosignExit}, tc.env...)
			out, err := cmd.CombinedOutput()
			if (err != nil) != tc.fails || !strings.Contains(string(out), tc.want) {
				t.Errorf("err %v, want %q:\n%s", err, tc.want, out)
			}
			got, _ := os.ReadFile(target)
			if replaced := string(got) != "old"; replaced == tc.fails {
				t.Errorf("binary replaced: %v\n%s", replaced, out)
			}
			if left, _ := filepath.Glob(filepath.Join(dir, "tmp.*")); len(left) > 0 {
				t.Errorf("left %v behind", left)
			}
		})
	}
}

func tarball(t *testing.T, ghsr string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "ghsr", Mode: 0o755, Size: int64(len(ghsr))}); err != nil {
		t.Fatal(err)
	}
	tw.Write([]byte(ghsr))
	tw.Close()
	gz.Close()
	return buf.Bytes()
}
