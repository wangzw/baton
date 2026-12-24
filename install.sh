#!/bin/sh
# Installs a released baton. Environment variables:
#   BATON_VERSION       release to install, such as v0.1.0; by default the one this
#                       script was published with
#   BATON_INSTALL_DIR   directory for the program; ~/.local/bin by default
#   BATON_DOWNLOAD_URL  where to download from instead of GitHub
set -eu

# make dist fills in the release. When it is empty, the latest one is installed.
release=

fail() {
	echo "install.sh: $*" >&2
	exit 1
}

download() {
	if command -v curl >/dev/null 2>&1; then
		curl -fsSL --retry 3 -o "$2" "$1"
	elif command -v wget >/dev/null 2>&1; then
		wget -q -O "$2" "$1"
	else
		fail "curl or wget is needed"
	fi || fail "could not download $1"
}

checksum() {
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$1"
	else
		shasum -a 256 "$1"
	fi | cut -d ' ' -f 1
}

# Everything runs from here, so a partly downloaded script does nothing.
main() {
	case $(uname -s) in
	Darwin) os=darwin ;;
	Linux) os=linux ;;
	*) fail "$(uname -s) is not supported" ;;
	esac
	case $(uname -m) in
	arm64 | aarch64) arch=arm64 ;;
	x86_64 | amd64) arch=amd64 ;;
	*) fail "$(uname -m) is not supported" ;;
	esac
	# A shell under Rosetta reports x86_64 on an Apple chip.
	if [ "$os" = darwin ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || true)" = 1 ]; then
		arch=arm64
	fi

	releases=https://github.com/wangzw/baton/releases
	release=${BATON_VERSION:-$release}
	if [ -n "$release" ]; then
		url=$releases/download/$release
	else
		url=$releases/latest/download
	fi
	url=${BATON_DOWNLOAD_URL:-$url}
	directory=${BATON_INSTALL_DIR:-$HOME/.local/bin}
	name=baton-$os-$arch

	mkdir -p "$directory"
	# The files are in the target directory, so that the final rename replaces
	# the program in one step.
	temporary=$(mktemp -d "$directory/.baton-install.XXXXXX")
	trap 'rm -rf "$temporary"' EXIT
	trap 'exit 1' HUP INT TERM
	echo "Downloading $name..."
	download "$url/checksums.txt" "$temporary/checksums.txt"
	download "$url/$name" "$temporary/baton"
	expected=$(awk -v name="$name" '$2 == name { print $1 }' "$temporary/checksums.txt")
	[ -n "$expected" ] || fail "checksums.txt does not list $name"
	[ "$(checksum "$temporary/baton")" = "$expected" ] || fail "the checksum of $name does not match"
	chmod 755 "$temporary/baton"
	version=$("$temporary/baton" version) || fail "the downloaded program does not run"
	mv -f "$temporary/baton" "$directory/baton"

	echo "Installed $version to $directory/baton"
	case ":$PATH:" in
	*":$directory:"*) ;;
	*) echo "Add $directory to your PATH to run it as baton." ;;
	esac
	command -v claude >/dev/null 2>&1 || echo "baton needs Claude Code, which was not found in your PATH."
	echo "If the daemon runs as a service, run \"$directory/baton service install\" again to update it."
}

main
