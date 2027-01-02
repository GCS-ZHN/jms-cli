#!/bin/sh
# Install the latest signed jms-cli release on Linux or macOS (amd64/arm64).
#
# The release manifest and executable are verified with a pinned ECDSA P-384
# key before anything is installed. JMS_RELEASE_BASE may name an HTTPS mirror
# that serves the same release layout as the official GitHub repository.
#
# The release binary is installed as "jms", with "jumpserver" as a relative
# symlink to it. Root installs into /usr/local/bin; other users install into
# ~/.local/bin. This script never edits shell configuration files.
set -eu

default_release_base="https://github.com/GCS-ZHN/jms-cli"

fail() {
    printf 'jms installer: error: %s\n' "$*" >&2
    exit 1
}

os_name=$(uname -s)
case "$os_name" in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) fail "unsupported operating system '$os_name' (supported: Linux, macOS)" ;;
esac

machine=$(uname -m)
case "$machine" in
    x86_64 | amd64) arch=amd64 ;;
    arm64 | aarch64) arch=arm64 ;;
    *) fail "unsupported architecture '$machine' (supported: amd64, arm64)" ;;
esac

if [ "$(id -u)" -eq 0 ]; then
    bin_dir=/usr/local/bin
else
    [ -n "${HOME:-}" ] || fail "HOME is not set"
    bin_dir="$HOME/.local/bin"
fi

for tool in curl tar openssl; do
    command -v "$tool" >/dev/null 2>&1 || fail "required command not found: $tool"
done
if command -v sha256sum >/dev/null 2>&1; then
    sha256_kind=sha256sum
elif command -v shasum >/dev/null 2>&1; then
    sha256_kind=shasum
else
    fail "sha256sum or shasum is required to verify the download"
fi

release_base=${JMS_RELEASE_BASE:-$default_release_base}
release_base=${release_base%/}
case "$release_base" in
    https://*) ;;
    *) fail "JMS_RELEASE_BASE must be an HTTPS release origin" ;;
esac
case "$release_base" in
    *\?* | *\#* | *@* | *" "*) fail "JMS_RELEASE_BASE must not contain credentials, a query, a fragment or whitespace" ;;
esac

tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/jms-install.XXXXXX") || fail "could not create a temporary directory"
staged_binary=
staged_receipt=
cleanup() {
    [ -z "$staged_binary" ] || rm -f -- "$staged_binary"
    [ -z "$staged_receipt" ] || rm -f -- "$staged_receipt"
    rm -rf -- "$tmpdir"
}
trap cleanup 0
trap 'exit 1' HUP INT TERM

if ! curl -fsSL "${release_base}/releases/latest/download/release.manifest" -o "$tmpdir/release.manifest"; then
    fail "could not download the signed release manifest from ${release_base}"
fi

mkdir -p "$tmpdir/trusted-keys"

# The key ID is derived from the SPKI bytes with the domain-separated SHA-256
# rule in internal/release. The same P-384 public key is represented as a CNG
# public blob in install.ps1. Tests keep all three copies in sync.
trusted_ids="1172d7579eae52b86640bf2728b3aec2"
key_id=1172d7579eae52b86640bf2728b3aec2
cat > "$tmpdir/trusted-keys/$key_id.pem" <<'JMS_TRUSTED_KEY'
-----BEGIN PUBLIC KEY-----
MHYwEAYHKoZIzj0CAQYFK4EEACIDYgAEeWQgmUNSE71rK2+vXgpdxrpe3/GXn6Og
Vj8aQSqYEPzFBaLq8mAOqfptbhPbnJRW/udWnbrQm3RHGrXMnBAb6J4jG4MJGCxF
+wWITpplJFWzHJdi+rWQYXd1YgTUyQKc
-----END PUBLIC KEY-----
JMS_TRUSTED_KEY

verified=0
for key_id in $trusted_ids; do
    sig="$tmpdir/trusted-keys/$key_id.sig"
    if ! curl -fsSL "${release_base}/releases/latest/download/release.manifest.${key_id}.sig" -o "$sig" 2>/dev/null; then
        continue
    fi
    if openssl dgst -sha384 -verify "$tmpdir/trusted-keys/$key_id.pem" -signature "$sig" "$tmpdir/release.manifest" >/dev/null 2>&1; then
        verified=1
        break
    fi
done
[ "$verified" -eq 1 ] || fail "release manifest signature is missing or invalid"

manifest_field() {
    awk -v key="$1" 'NF == 2 && $1 == key { n++; value = $2 } END { if (n != 1) exit 1; print value }' "$tmpdir/release.manifest"
}

format=$(manifest_field format) || fail "malformed release manifest"
product=$(manifest_field product) || fail "malformed release manifest"
channel=$(manifest_field channel) || fail "malformed release manifest"
tag=$(manifest_field tag) || fail "malformed release manifest"
version=$(manifest_field version) || fail "malformed release manifest"
commit=$(manifest_field commit) || fail "malformed release manifest"
[ "$format" = 1 ] || fail "unsupported release manifest format"
[ "$product" = jms-cli ] || fail "release manifest is for another product"
[ "$channel" = stable ] || fail "the installer only accepts stable releases"
[ "$tag" = "v$version" ] || fail "release tag and version do not match"
printf '%s\n' "$version" | grep -Eq '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$' || fail "invalid release version"
printf '%s\n' "$commit" | grep -Eq '^[0-9a-f]{40}$' || fail "invalid release commit"

if ! asset_line=$(awk -v want_os="$os" -v want_arch="$arch" '
    NF == 9 && $1 == "asset" && $2 == want_os && $3 == want_arch { n++; line = $0 }
    END { if (n != 1) exit 1; print line }
' "$tmpdir/release.manifest"); then
    fail "release manifest has no unique asset for ${os}/${arch}"
fi
set -- $asset_line
[ "$1" = asset ] && [ $# -eq 9 ] || fail "malformed release asset entry"
archive_size="$5"
archive_hash="$6"
binary_name="$7"
binary_size="$8"
binary_hash="$9"
asset="jms-cli_${version}_${os}_${arch}.tar.gz"
[ "$4" = "$asset" ] || fail "unexpected archive name for ${os}/${arch}"
[ "$binary_name" = jms ] || fail "unexpected executable name in release manifest"
for value in "$archive_hash" "$binary_hash"; do
    printf '%s\n' "$value" | grep -Eq '^[0-9a-f]{64}$' || fail "invalid SHA-256 in release manifest"
done
for value in "$archive_size" "$binary_size"; do
    case "$value" in
        '' | *[!0-9]*) fail "invalid size in release manifest" ;;
    esac
done

receipt='jms-install 1
binary jms
alias jumpserver'

file_sha256() {
    if [ "$sha256_kind" = sha256sum ]; then
        sha256sum "$1" | awk '{ print $1 }'
    else
        shasum -a 256 "$1" | awk '{ print $1 }'
    fi
}

printf 'Downloading jms-cli %s (%s/%s)...\n' "$version" "$os" "$arch"
archive="$tmpdir/$asset"
if ! curl -fsSL "${release_base}/releases/download/${tag}/${asset}" -o "$archive"; then
    fail "could not download ${asset}"
fi
actual_size=$(wc -c < "$archive" | tr -d ' ')
[ "$actual_size" = "$archive_size" ] || fail "archive size mismatch for ${asset}"
[ "$(file_sha256 "$archive")" = "$archive_hash" ] || fail "archive SHA-256 mismatch for ${asset}"

mkdir -p "$tmpdir/extract"
if ! tar -xzf "$archive" -C "$tmpdir/extract" jms; then
    fail "could not extract jms from ${asset}"
fi
[ -f "$tmpdir/extract/jms" ] && [ ! -L "$tmpdir/extract/jms" ] || fail "jms binary is not a regular file in ${asset}"
actual_size=$(wc -c < "$tmpdir/extract/jms" | tr -d ' ')
[ "$actual_size" = "$binary_size" ] || fail "executable size mismatch for ${asset}"
[ "$(file_sha256 "$tmpdir/extract/jms")" = "$binary_hash" ] || fail "executable SHA-256 mismatch for ${asset}"

if ! mkdir -p -- "$bin_dir"; then
    fail "could not create ${bin_dir}"
fi
staged_binary=$(mktemp "${bin_dir}/.jms-new.XXXXXX") || fail "could not stage the new jms binary"
if ! install -m 0755 "$tmpdir/extract/jms" "$staged_binary"; then
    fail "could not stage jms to ${bin_dir}"
fi
if ! mv -f -- "$staged_binary" "$bin_dir/jms"; then
    fail "could not install jms to ${bin_dir}"
fi
staged_binary=
if ! ln -sfn jms "$bin_dir/jumpserver"; then
    fail "could not create symlink ${bin_dir}/jumpserver -> jms"
fi

staged_receipt=$(mktemp "${bin_dir}/.jms-receipt.XXXXXX") || fail "could not stage the installation receipt"
if ! printf '%s\n' "$receipt" > "$staged_receipt" || ! chmod 0644 "$staged_receipt" ||
    ! mv -f -- "$staged_receipt" "$bin_dir/jms-install.receipt"; then
    fail "jms was installed but the installation receipt could not be written"
fi
staged_receipt=

printf 'Installed jms-cli %s to %s/jms\n' "$version" "$bin_dir"
printf 'Created symlink %s/jumpserver -> jms\n' "$bin_dir"

case ":${PATH:-}:" in
    *":${bin_dir}:"* | *":${bin_dir}/:"*) ;;
    *)
        shell_name=${SHELL:-}
        shell_name=${shell_name##*/}
        if [ "$shell_name" = zsh ]; then
            config_file="${HOME:-~}/.zshrc"
            shell_command="export PATH=\"${bin_dir}:\$PATH\""
        elif [ "$shell_name" = bash ]; then
            if [ "$os" = darwin ]; then
                config_file="${HOME:-~}/.bash_profile"
            else
                config_file="${HOME:-~}/.bashrc"
            fi
            shell_command="export PATH=\"${bin_dir}:\$PATH\""
        elif [ "$shell_name" = fish ]; then
            config_file="${HOME:-~}/.config/fish/config.fish"
            shell_command="fish_add_path \"${bin_dir}\""
        else
            config_file="your shell's startup file"
            shell_command="export PATH=\"${bin_dir}:\$PATH\""
        fi
        printf '\nNote: %s is not in your PATH, so jms and jumpserver are not directly runnable.\n' "$bin_dir" >&2
        printf 'Add this line to %s yourself (the installer does not edit it):\n' "$config_file" >&2
        printf '  %s\n' "$shell_command" >&2
        printf 'Then restart your shell or reload %s.\n' "$config_file" >&2
        ;;
esac
