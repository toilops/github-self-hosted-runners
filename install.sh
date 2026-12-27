#!/bin/sh
# Installs or upgrades ghsr from its GitHub releases:
#
#   curl --proto '=https' --tlsv1.2 -fsSL https://github.com/toilops/github-self-hosted-runners/releases/latest/download/install.sh | sh
#
# Picks the archive for this machine, checks it against the release's
# SHA-256 checksums, checks the checksums' signature when cosign is
# installed, and puts ghsr in /usr/local/bin (using sudo if needed).
#
#   GHSR_VERSION      version to install, e.g. 0.2.0 (default: the latest release)
#   GHSR_INSTALL_DIR  where to put it (default: /usr/local/bin)
#   GHSR_REQUIRE_SIGNATURE=1  fail if the signature can't be checked
set -eu

repo=toilops/github-self-hosted-runners
releases="https://github.com/$repo/releases"

say() { echo "ghsr install: $*"; }
die() {
	echo "ghsr install: $*" >&2
	exit 1
}
# HTTPS only, across redirects too.
fetch() { curl --proto '=https' --tlsv1.2 "$@"; }
need() { command -v "$1" >/dev/null 2>&1 || die "needs $1"; }

# Prints the platform the way release archives name it, e.g. linux_arm64.
platform() {
	case "$(uname -s)" in
	Linux) os=linux ;;
	Darwin) os=darwin ;;
	*) die "ghsr runs on Linux and macOS, not $(uname -s)" ;;
	esac
	case "$(uname -m)" in
	x86_64 | amd64) arch=amd64 ;;
	arm64 | aarch64) arch=arm64 ;;
	*) die "no ghsr release for $(uname -m); it is built for amd64 and arm64" ;;
	esac
	# A shell under Rosetta reports x86_64 on Apple silicon.
	if [ "$os" = darwin ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || true)" = 1 ]; then
		arch=arm64
	fi
	echo "${os}_${arch}"
}

# releases/latest redirects to releases/tag/v<version>.
latest_version() {
	url=$(fetch -fsSLI -o /dev/null -w '%{url_effective}' "$releases/latest") || die "couldn't find the latest release"
	case "$url" in
	*/tag/v*) echo "${url##*/tag/v}" ;;
	*) die "couldn't find the latest release (got $url)" ;;
	esac
}

sha256() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1"
	else
		shasum -a 256 "$1"
	fi | cut -d ' ' -f 1
}

# The signature can't be checked: fine, unless it is required.
unsigned() {
	[ "${GHSR_REQUIRE_SIGNATURE:-}" != 1 ] || die "$1, and GHSR_REQUIRE_SIGNATURE=1 is set; nothing was installed"
	say "WARNING: $1, so only the checksum was checked, not who published this release"
}

verify_signature() {
	if ! command -v cosign >/dev/null 2>&1; then
		unsigned "cosign isn't installed"
		return
	fi
	# The signature is in a format that cosign 3 expects, and that later
	# cosign 2 versions read with a flag.
	flag=
	major=$(cosign version 2>/dev/null | sed -n 's/^GitVersion: *v\{0,1\}\([0-9][0-9]*\)\..*/\1/p')
	if [ "${major:-0}" -lt 3 ]; then
		flag=--new-bundle-format
		if ! cosign verify-blob --help 2>&1 | grep -q -e "$flag"; then
			unsigned "this cosign is too old for the signature (use cosign 3)"
			return
		fi
	fi
	fetch -fsSLo "$tmp/$sums.sigstore.json" "$base/$sums.sigstore.json" || die "couldn't download the signature"
	cosign verify-blob $flag \
		--bundle "$tmp/$sums.sigstore.json" \
		--certificate-identity "https://github.com/$repo/.github/workflows/release.yml@refs/tags/v$version" \
		--certificate-oidc-issuer https://token.actions.githubusercontent.com \
		"$tmp/$sums" >"$tmp/cosign.log" 2>&1 || {
		cat "$tmp/cosign.log" >&2
		die "couldn't verify the signature on $sums; nothing was installed"
	}
	say "signature verified"
}

main() {
	need curl
	need tar
	command -v sha256sum >/dev/null 2>&1 || need shasum

	platform=$(platform)
	version=${GHSR_VERSION:-}
	[ -n "$version" ] || version=$(latest_version)
	version=${version#v}
	dir=${GHSR_INSTALL_DIR:-/usr/local/bin}

	archive="ghsr_${version}_${platform}.tar.gz"
	sums="ghsr_${version}_SHA256SUMS"
	base="$releases/download/v$version"

	tmp=$(mktemp -d)
	trap 'rm -rf "$tmp"' EXIT
	trap 'exit 1' HUP INT TERM

	say "downloading ghsr $version ($platform)"
	fetch -fsSLo "$tmp/$archive" "$base/$archive" || die "couldn't download $base/$archive"
	fetch -fsSLo "$tmp/$sums" "$base/$sums" || die "couldn't download $base/$sums"

	verify_signature
	want=$(awk -v f="$archive" '$2 == f { print $1 }' "$tmp/$sums")
	[ -n "$want" ] || die "$sums doesn't list $archive; nothing was installed"
	got=$(sha256 "$tmp/$archive")
	[ "$got" = "$want" ] || die "checksum mismatch for $archive: got $got, want $want; nothing was installed"
	say "checksum verified"
	tar -xzf "$tmp/$archive" -C "$tmp" ghsr

	sudo=
	mkdir -p "$dir" 2>/dev/null || true
	if [ ! -d "$dir" ] || [ ! -w "$dir" ]; then
		command -v sudo >/dev/null 2>&1 || die "can't write to $dir; run as root, or set GHSR_INSTALL_DIR"
		say "using sudo to write to $dir"
		sudo=sudo
		$sudo mkdir -p "$dir"
	fi
	# Replace it with a rename: a running ghsr keeps its old file.
	$sudo install -m 0755 "$tmp/ghsr" "$dir/.ghsr.new"
	$sudo mv -f "$dir/.ghsr.new" "$dir/ghsr"

	say "installed $("$dir/ghsr" version) in $dir"
	case ":$PATH:" in
	*":$dir:"*) ;;
	*) say "$dir isn't on your PATH" ;;
	esac
	first=$(command -v ghsr || true)
	if [ -n "$first" ] && ! cmp -s "$first" "$dir/ghsr"; then
		say "WARNING: $first is another ghsr, and comes first on your PATH: remove it, or put $dir before it"
	fi
	say "new here? run: ghsr init"
	say "upgrading a service? run: ghsr service install"
}

# Everything runs from here, so a download cut short does nothing.
main
