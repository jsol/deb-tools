#!/usr/bin/env bash
# Build a .deb for a Go service, part of deb-tools. Everything project-specific
# lives in the project's packaging/deb.conf (see examples/deb.conf).
#
# Usage: build-deb.sh [--project DIR] [--native | --container]
#
# The project is DIR, or else the git repository containing the current
# directory. The .deb is written to <project>/dist and its path printed.
#
# On Debian/Ubuntu (including GitHub's ubuntu runners) it builds natively.
# Anywhere else (e.g. Fedora) it re-runs itself inside an Ubuntu container
# with podman or docker. --native / --container force either mode.
#
# Environment overrides:
#   VERSION        package version (default: derived from git tags)
#   DEB_ARCH       Debian architecture (default: amd64)
#   DEB_MAINTAINER "Name <email>" (default: PKG_MAINTAINER or last commit author)
#   OUT_DIR        where the .deb is written (default: <repo>/dist)
#   BUILD_IMAGE    container image (default: docker.io/library/ubuntu:24.04)
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
die() { echo "build-deb: $*" >&2; exit 1; }
log() { echo "build-deb: $*" >&2; }

mode=auto
while [ $# -gt 0 ]; do
	case $1 in
	--native) mode=native ;;
	--container) mode=container ;;
	--project) [ $# -ge 2 ] || die "--project needs a directory"; SRC_DIR=$2; shift ;;
	--project=*) SRC_DIR=${1#--project=} ;;
	*) die "unknown argument: $1 (use --project DIR, --native or --container)" ;;
	esac
	shift
done

if [ -z "${SRC_DIR:-}" ]; then
	SRC_DIR=$(git rev-parse --show-toplevel 2>/dev/null) || SRC_DIR=$PWD
fi
SRC_DIR=$(cd "$SRC_DIR" && pwd) || die "no such project directory"
CONF=${DEB_CONF:-$SRC_DIR/packaging/deb.conf}
OUT_DIR=${OUT_DIR:-$SRC_DIR/dist}
BUILD_IMAGE=${BUILD_IMAGE:-docker.io/library/ubuntu:24.04}
DEB_ARCH=${DEB_ARCH:-amd64}

[ -f "$CONF" ] || die "missing config $CONF"

# --- Project config -----------------------------------------------------------
PKG_NAME= PKG_DESCRIPTION= PKG_SECTION=misc PKG_PRIORITY=optional
PKG_MAINTAINER= PKG_DEPENDS= PKG_HOMEPAGE= PKG_LONG_DESCRIPTION=
PKG_COPYRIGHT= PKG_LICENSE= PKG_LICENSE_FILE=
GO_MAIN=. BIN_NAME=
PKG_FILES=() SYSTEMD_UNITS=() PKG_LINTIAN_OVERRIDES=()
# shellcheck source=/dev/null
. "$CONF"
[ -n "$PKG_NAME" ] || die "PKG_NAME is not set in $CONF"
[ -n "$PKG_DESCRIPTION" ] || die "PKG_DESCRIPTION is not set in $CONF"
BIN_NAME=${BIN_NAME:-$PKG_NAME}

# --- Version and maintainer (resolved on the host, where git works) -----------
git_version() {
	local d
	if d=$(git -C "$SRC_DIR" describe --tags --exact-match 2>/dev/null); then
		d=${d#v}
	elif d=$(git -C "$SRC_DIR" describe --tags --long 2>/dev/null); then
		# 1.1.4-3-g33dbcee -> 1.1.4+3.g33dbcee (sorts after 1.1.4, before 1.1.5)
		d=${d#v}
		d=$(sed -E 's/^(.*)-([0-9]+)-(g[0-9a-f]+)$/\1+\2.\3/' <<<"$d")
	else
		d="0.0.0+$(git -C "$SRC_DIR" rev-list --count HEAD).g$(git -C "$SRC_DIR" rev-parse --short HEAD)"
	fi
	if [ -n "$(git -C "$SRC_DIR" status --porcelain --untracked-files=no)" ]; then
		case $d in *+*) d="$d.dirty" ;; *) d="$d+dirty" ;; esac
	fi
	echo "$d"
}

if [ -z "${VERSION:-}" ]; then
	if [ "${GITHUB_REF_TYPE:-}" = tag ]; then
		VERSION=${GITHUB_REF_NAME#v}
	else
		VERSION=$(git_version) || die "cannot derive version from git; set VERSION"
	fi
fi
[[ $VERSION =~ ^[0-9][A-Za-z0-9.+~-]*$ ]] || die "invalid Debian version: $VERSION"

DEB_MAINTAINER=${DEB_MAINTAINER:-$PKG_MAINTAINER}
if [ -z "$DEB_MAINTAINER" ]; then
	DEB_MAINTAINER=$(git -C "$SRC_DIR" log -1 --format='%an <%ae>' 2>/dev/null) ||
		die "set PKG_MAINTAINER in $CONF or DEB_MAINTAINER"
fi

# Timestamp for the changelog and file mtimes (reproducible builds).
if [ -z "${SOURCE_DATE_EPOCH:-}" ]; then
	SOURCE_DATE_EPOCH=$(git -C "$SRC_DIR" log -1 --format=%ct 2>/dev/null || date +%s)
fi
export SOURCE_DATE_EPOCH

# Changelog entries: commit subjects since the previous tag.
if [ -z "${DEB_CHANGES:-}" ]; then
	if git -C "$SRC_DIR" describe --tags --exact-match >/dev/null 2>&1; then
		prev=$(git -C "$SRC_DIR" describe --tags --abbrev=0 HEAD^ 2>/dev/null || true)
	else
		prev=$(git -C "$SRC_DIR" describe --tags --abbrev=0 2>/dev/null || true)
	fi
	DEB_CHANGES=$(git -C "$SRC_DIR" log --no-merges --format='%s' -n 50 ${prev:+"$prev..HEAD"} 2>/dev/null || true)
	[ -n "$DEB_CHANGES" ] || DEB_CHANGES="Package build."
fi

# --- Native or container -------------------------------------------------------
is_debian_like() {
	[ -r /etc/os-release ] || return 1
	# shellcheck source=/dev/null
	(. /etc/os-release && case " $ID $ID_LIKE " in *" debian "* | *" ubuntu "*) exit 0 ;; *) exit 1 ;; esac) &&
		command -v dpkg-deb >/dev/null
}

if [ "$mode" = auto ]; then
	if is_debian_like; then mode=native; else mode=container; fi
fi

if [ "$mode" = container ]; then
	engine=${CONTAINER_ENGINE:-}
	if [ -z "$engine" ]; then
		if command -v podman >/dev/null; then engine=podman
		elif command -v docker >/dev/null; then engine=docker
		else die "need podman or docker to build on this system"; fi
	fi
	mkdir -p "$OUT_DIR"
	# Real (rootful) docker writes files as root; podman's root maps to us.
	owner=
	if ! "$engine" --version 2>/dev/null | grep -qi podman; then owner="$(id -u):$(id -g)"; fi
	case $CONF in "$SRC_DIR"/*) rel_conf=${CONF#"$SRC_DIR"/} ;; *) die "config must be inside the project: $CONF" ;; esac
	log "building $PKG_NAME $VERSION ($DEB_ARCH) in $BUILD_IMAGE via $engine"
	exec "$engine" run --rm \
		--security-opt label=disable \
		-v "$SRC_DIR:/src:ro" \
		-v "$SCRIPT_DIR:/tools:ro" \
		-v "$OUT_DIR:/out" \
		-v "deb-build-cache:/cache" \
		-e VERSION="$VERSION" -e DEB_ARCH="$DEB_ARCH" -e DEB_MAINTAINER="$DEB_MAINTAINER" \
		-e SRC_DIR=/src -e OUT_DIR=/out -e DEB_CONF="/src/$rel_conf" \
		-e SOURCE_DATE_EPOCH="$SOURCE_DATE_EPOCH" -e DEB_CHANGES="$DEB_CHANGES" \
		-e OUT_OWNER="$owner" -e IN_BUILD_CONTAINER=1 -e HOST_OUT_DIR="$OUT_DIR" \
		"$BUILD_IMAGE" bash /tools/build-deb.sh --project /src --native
fi

# --- Native build ----------------------------------------------------------------
if [ "${IN_BUILD_CONTAINER:-}" = 1 ]; then
	export DEBIAN_FRONTEND=noninteractive
	apt-get update -qq
	apt-get install -y -qq --no-install-recommends golang-go ca-certificates >/dev/null
	export GOPATH=/cache/gopath GOCACHE=/cache/gobuild GOMODCACHE=/cache/gopath/pkg/mod
fi
command -v go >/dev/null || die "go is not installed"
# Let an older system Go fetch the toolchain go.mod asks for (checksum-verified).
export GOTOOLCHAIN=${GOTOOLCHAIN_OVERRIDE:-auto}

case $DEB_ARCH in
amd64) goarch=amd64 ;;
arm64) goarch=arm64 ;;
armhf) goarch=arm; export GOARM=7 ;;
i386) goarch=386 ;;
*) die "unsupported DEB_ARCH $DEB_ARCH" ;;
esac

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
root=$work/root
mkdir -p "$root/DEBIAN" "$root/usr/bin" "$OUT_DIR"

log "compiling $GO_MAIN for linux/$goarch"
(cd "$SRC_DIR" && CGO_ENABLED=0 GOOS=linux GOARCH=$goarch \
	go build -trimpath -buildvcs=false -ldflags="-s -w" -o "$root/usr/bin/$BIN_NAME" "$GO_MAIN")

for entry in "${PKG_FILES[@]}"; do
	src=${entry%%:*} dest=${entry#*:}
	[ -e "$SRC_DIR/$src" ] || die "PKG_FILES: $src does not exist"
	mkdir -p "$root/$(dirname "$dest")"
	cp -r --no-preserve=ownership "$SRC_DIR/$src" "$root/$dest"
done

# Debian policy files: copyright, changelog, lintian overrides.
doc=$root/usr/share/doc/$PKG_NAME
mkdir -p "$doc"
{
	echo "Format: https://www.debian.org/doc/packaging-manuals/copyright-format/1.0/"
	echo "Upstream-Name: $PKG_NAME"
	[ -n "$PKG_HOMEPAGE" ] && echo "Source: $PKG_HOMEPAGE"
	echo
	echo "Files: *"
	echo "Copyright: ${PKG_COPYRIGHT:-$(date -u -d "@$SOURCE_DATE_EPOCH" +%Y) ${DEB_MAINTAINER%% <*}}"
	if [ -n "$PKG_LICENSE_FILE" ]; then
		[ -f "$SRC_DIR/$PKG_LICENSE_FILE" ] || die "PKG_LICENSE_FILE $PKG_LICENSE_FILE does not exist"
		echo "License: ${PKG_LICENSE:-other}"
		sed -e 's/^[[:space:]]*$/./' -e 's/^/ /' "$SRC_DIR/$PKG_LICENSE_FILE"
	elif [ -n "$PKG_LICENSE" ]; then
		echo "License: $PKG_LICENSE"
	else
		echo "License: other"
		echo " All rights reserved."
	fi
} >"$doc/copyright"
{
	echo "$PKG_NAME ($VERSION) unstable; urgency=medium"
	echo
	while IFS= read -r line; do [ -n "$line" ] && echo "  * $line"; done <<<"$DEB_CHANGES"
	echo
	echo " -- $DEB_MAINTAINER  $(LC_ALL=C date -u -R -d "@$SOURCE_DATE_EPOCH")"
} | gzip -9n >"$doc/changelog.gz"

overrides=$root/usr/share/lintian/overrides/$PKG_NAME
mkdir -p "$(dirname "$overrides")"
{
	echo "# Go binary built with CGO_ENABLED=0 on purpose: no runtime dependencies."
	echo "$PKG_NAME: statically-linked-binary [usr/bin/$BIN_NAME]"
	for o in "${PKG_LINTIAN_OVERRIDES[@]}"; do echo "$PKG_NAME: $o"; done
} >"$overrides"
# Normalise permissions: dirs and the binary 0755, everything else 0644.
find "$root" -path "$root/DEBIAN" -prune -o -type d -exec chmod 0755 {} +
find "$root" -path "$root/DEBIAN" -prune -o -type f -exec chmod 0644 {} +
chmod 0755 "$root/usr/bin/$BIN_NAME"

# Maintainer scripts: reload systemd, restart on upgrade, stop on removal.
# deb-systemd-invoke (init-system-helpers, Essential) skips units that are
# disabled and not running, and honours policy-rc.d.
# Units are never enabled or started on first install: that is left to the admin.
if [ ${#SYSTEMD_UNITS[@]} -gt 0 ]; then
	units="${SYSTEMD_UNITS[*]}"
	cat >"$root/DEBIAN/postinst" <<EOF
#!/bin/sh
set -e
if [ "\$1" = configure ] && [ -d /run/systemd/system ]; then
	systemctl daemon-reload >/dev/null 2>&1 || true
	if [ -n "\$2" ]; then
		deb-systemd-invoke restart $units >/dev/null 2>&1 || true
	fi
fi
EOF
	cat >"$root/DEBIAN/prerm" <<EOF
#!/bin/sh
set -e
if [ "\$1" = remove ] && [ -d /run/systemd/system ]; then
	deb-systemd-invoke stop $units >/dev/null 2>&1 || true
fi
EOF
	cat >"$root/DEBIAN/postrm" <<EOF
#!/bin/sh
set -e
if [ -d /run/systemd/system ]; then
	systemctl daemon-reload >/dev/null 2>&1 || true
fi
EOF
	chmod 0755 "$root/DEBIAN/postinst" "$root/DEBIAN/prerm" "$root/DEBIAN/postrm"
fi

(cd "$root" && find . -path ./DEBIAN -prune -o -type f -printf '%P\0' | sort -z | xargs -0 md5sum) >"$root/DEBIAN/md5sums"

{
	echo "Package: $PKG_NAME"
	echo "Version: $VERSION"
	echo "Architecture: $DEB_ARCH"
	echo "Maintainer: $DEB_MAINTAINER"
	echo "Installed-Size: $(du -sk --exclude=DEBIAN "$root" | cut -f1)"
	[ -n "$PKG_DEPENDS" ] && echo "Depends: $PKG_DEPENDS"
	echo "Section: $PKG_SECTION"
	echo "Priority: $PKG_PRIORITY"
	[ -n "$PKG_HOMEPAGE" ] && echo "Homepage: $PKG_HOMEPAGE"
	echo "Description: $PKG_DESCRIPTION"
	# Extended description: each line indented one space, blank lines as " .".
	if [ -n "$PKG_LONG_DESCRIPTION" ]; then
		sed -e "s/^[[:space:]]*\$/./" -e "s/^/ /" <<<"$PKG_LONG_DESCRIPTION"
	fi
} >"$root/DEBIAN/control"

deb="$OUT_DIR/${PKG_NAME}_${VERSION}_${DEB_ARCH}.deb"
dpkg-deb --root-owner-group -Zxz --build "$root" "$deb" >/dev/null
[ -n "${OUT_OWNER:-}" ] && chown "$OUT_OWNER" "$deb"
deb="${HOST_OUT_DIR:-$OUT_DIR}/$(basename "$deb")" # path as the caller sees it
log "wrote $deb"
echo "$deb"
