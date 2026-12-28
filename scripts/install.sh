#!/bin/sh
# Install the latest jms-cli GitHub release on Linux or macOS (amd64/arm64).
#
# The release binary is installed as "jms", with "jumpserver" as a relative
# symlink to it. Root installs into /usr/local/bin; other users install into
# ~/.local/bin. This script never edits shell configuration files.
set -eu

repo="GCS-ZHN/jms-cli"
github_base="https://github.com/${repo}"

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

for tool in curl tar; do
    command -v "$tool" >/dev/null 2>&1 || fail "required command not found: $tool"
done

tmpdir=$(mktemp -d "${TMPDIR:-/tmp}/jms-install.XXXXXX") || fail "could not create a temporary directory"
cleanup() {
    rm -rf -- "$tmpdir"
}
trap cleanup 0
trap 'exit 1' HUP INT TERM

if ! latest_url=$(curl -fsSLI -o /dev/null -w '%{url_effective}' "${github_base}/releases/latest"); then
    fail "could not determine the latest release from GitHub"
fi
tag=${latest_url##*/}
tag=$(printf '%s' "$tag" | sed 's/%2[Bb]/+/g')
case "$tag" in
    v[0-9]*) ;;
    *) fail "could not determine the latest release tag from GitHub" ;;
esac
version=${tag#v}
asset="jms-cli_${version}_${os}_${arch}.tar.gz"
release_url="${github_base}/releases/download/${tag}"

printf 'Downloading jms-cli %s (%s/%s)...\n' "$version" "$os" "$arch"
archive="$tmpdir/$asset"
checksums="$tmpdir/checksums.txt"
if ! curl -fsSL "${release_url}/${asset}" -o "$archive"; then
    fail "could not download ${asset}"
fi
if ! curl -fsSL "${release_url}/checksums.txt" -o "$checksums"; then
    fail "could not download checksums.txt"
fi

expected=$(awk -v asset="$asset" '$2 == asset || $2 == ("*" asset) { print $1; exit }' "$checksums")
[ -n "$expected" ] || fail "no checksum found for ${asset} in checksums.txt"

if command -v sha256sum >/dev/null 2>&1; then
    actual=$(sha256sum "$archive" | awk '{ print $1 }')
elif command -v shasum >/dev/null 2>&1; then
    actual=$(shasum -a 256 "$archive" | awk '{ print $1 }')
else
    fail "sha256sum or shasum is required to verify the download"
fi
[ "$actual" = "$expected" ] || fail "SHA256 checksum mismatch for ${asset}"

if ! tar -xzf "$archive" -C "$tmpdir" jms; then
    fail "could not extract jms from ${asset}"
fi
[ -f "$tmpdir/jms" ] || fail "jms binary not found in ${asset}"

if ! mkdir -p -- "$bin_dir"; then
    fail "could not create ${bin_dir}"
fi
if ! install -m 0755 "$tmpdir/jms" "$bin_dir/jms"; then
    fail "could not install jms to ${bin_dir}"
fi
if ! ln -sfn jms "$bin_dir/jumpserver"; then
    fail "could not create symlink ${bin_dir}/jumpserver -> jms"
fi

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
