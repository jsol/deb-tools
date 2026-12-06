#!/usr/bin/env bash
# Build .deb packages for a Go project, part of deb-tools.
#
# Usage: build-deb.sh [--project DIR] [--lint] [--native | --container]
#
# The project is DIR, or else the git repository containing the current
# directory. Packages are written to <project>/dist, one path per line on
# stdout. --lint runs lintian on them (in the build environment) and fails on
# errors and warnings.
#
# Two kinds of projects:
#  - Simple: packaging/deb.conf describes the package (see examples/deb.conf);
#    a static Go binary is built and assembled with dpkg-deb. On Debian/Ubuntu
#    (including GitHub's runners) this runs natively, elsewhere (e.g. Fedora)
#    in an Ubuntu container with podman or docker.
#  - Debian: the project has its own debian/ directory, built with
#    dpkg-buildpackage. This always runs in a container of BUILD_IMAGE (set it
#    in an optional packaging/deb.conf) so the target release's build
#    dependencies are used. Untagged builds get a snapshot changelog entry.
# --native / --container force either mode.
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
	--lint) LINT=1 ;;
	*) die "unknown argument: $1 (use --project DIR, --lint, --native or --container)" ;;
	esac
	shift
done

if [ -z "${SRC_DIR:-}" ]; then
	SRC_DIR=$(git rev-parse --show-toplevel 2>/dev/null) || SRC_DIR=$PWD
fi
SRC_DIR=$(cd "$SRC_DIR" && pwd) || die "no such project directory"
CONF=${DEB_CONF:-$SRC_DIR/packaging/deb.conf}
OUT_DIR=${OUT_DIR:-$SRC_DIR/dist}
env_deb_arch=${DEB_ARCH:-}
DEB_ARCH=${DEB_ARCH:-amd64}
LINT=${LINT:-}
STYLE=simple
[ -f "$SRC_DIR/debian/control" ] && STYLE=debian

# --- Project config -----------------------------------------------------------
env_build_image=${BUILD_IMAGE:-}
PKG_NAME= PKG_DESCRIPTION= PKG_SECTION=misc PKG_PRIORITY=optional
PKG_MAINTAINER= PKG_DEPENDS= PKG_HOMEPAGE= PKG_LONG_DESCRIPTION=
PKG_COPYRIGHT= PKG_LICENSE= PKG_LICENSE_FILE=
GO_MAIN=. BIN_NAME=
PKG_FILES=() SYSTEMD_UNITS=() PKG_LINTIAN_OVERRIDES=() SYSTEMD_STOP_ON_REMOVE=yes
BUILD_IMAGE= LINTIAN_PROFILE=
if [ -f "$CONF" ]; then
	# shellcheck source=/dev/null
	. "$CONF"
elif [ "$STYLE" = simple ]; then
	die "missing config $CONF (or a debian/ directory)"
fi
BUILD_IMAGE=${env_build_image:-${BUILD_IMAGE:-docker.io/library/ubuntu:24.04}}
if [ "$STYLE" = simple ]; then
	[ -n "$PKG_NAME" ] || die "PKG_NAME is not set in $CONF"
	[ -n "$PKG_DESCRIPTION" ] || die "PKG_DESCRIPTION is not set in $CONF"
	BIN_NAME=${BIN_NAME:-$PKG_NAME}
	# GO_MAIN= (empty): a package of files only, e.g. site configuration.
	if [ -z "$GO_MAIN" ] && [ -z "$env_deb_arch" ]; then DEB_ARCH=all; fi
else
	PKG_NAME=$(sed -n 's/^Source:[[:space:]]*//p' "$SRC_DIR/debian/control" | head -1)
	[ -n "$PKG_NAME" ] || die "debian/control has no Source field"
	# "pkg (1.2.3-1) suite; urgency=..." -> 1.2.3-1
	CHANGELOG_VERSION=$(sed -n '1s/^[^ ]* (\([^)]*\)).*/\1/p' "$SRC_DIR/debian/changelog" 2>/dev/null)
	[ -n "$CHANGELOG_VERSION" ] || die "cannot read the version from debian/changelog"
fi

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

# Debian-style projects: the changelog version, plus "+<commits since the
# changelog last changed>.g<sha>" for snapshot builds.
debian_version() {
	local d since n
	if d=$(git -C "$SRC_DIR" describe --tags --exact-match 2>/dev/null); then
		d=${d#v}
		[ "$d" = "$CHANGELOG_VERSION" ] ||
			log "warning: tag $d does not match debian/changelog ($CHANGELOG_VERSION); add a changelog entry"
	else
		since=$(git -C "$SRC_DIR" log -1 --format=%H -- debian/changelog 2>/dev/null) || since=
		n=$(git -C "$SRC_DIR" rev-list --count ${since:+"$since..HEAD"} HEAD 2>/dev/null) || n=0
		d=$CHANGELOG_VERSION
		[ "$n" = 0 ] || d="$d+$n.g$(git -C "$SRC_DIR" rev-parse --short HEAD)"
	fi
	if [ -n "$(git -C "$SRC_DIR" status --porcelain --untracked-files=no 2>/dev/null)" ]; then
		case $d in *+*) d="$d.dirty" ;; *) d="$d+dirty" ;; esac
	fi
	echo "$d"
}

if [ -z "${VERSION:-}" ]; then
	if [ "$STYLE" = debian ]; then
		VERSION=$(debian_version)
	elif [ "${GITHUB_REF_TYPE:-}" = tag ]; then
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

# Changelog entries: commit subjects since the previous tag (Debian-style
# projects: since debian/changelog last changed).
if [ -z "${DEB_CHANGES:-}" ]; then
	if [ "$STYLE" = debian ]; then
		prev=$(git -C "$SRC_DIR" log -1 --format=%H -- debian/changelog 2>/dev/null || true)
	elif git -C "$SRC_DIR" describe --tags --exact-match >/dev/null 2>&1; then
		prev=$(git -C "$SRC_DIR" describe --tags --abbrev=0 HEAD^ 2>/dev/null || true)
	else
		prev=$(git -C "$SRC_DIR" describe --tags --abbrev=0 2>/dev/null || true)
	fi
	DEB_CHANGES=$(git -C "$SRC_DIR" log --no-merges --format='%s' -n 50 ${prev:+"$prev..HEAD"} 2>/dev/null || true)
	[ -n "$DEB_CHANGES" ] || DEB_CHANGES="Package build."
fi

# The changelog's items: "  * subject", wrapped at 80 columns (lintian:
# debian-changelog-line-too-long), continuation lines indented by four.
changelog_items() {
	local line
	while IFS= read -r line; do
		[ -n "$line" ] || continue
		printf '%s\n' "$line" | fold -s -w 76 | sed -e 's/ *$//' -e '1s/^/  * /' -e '2,$s/^/    /'
	done <<<"$DEB_CHANGES"
}

# --- Native or container -------------------------------------------------------
is_debian_like() {
	[ -r /etc/os-release ] || return 1
	# shellcheck source=/dev/null
	(. /etc/os-release && case " $ID $ID_LIKE " in *" debian "* | *" ubuntu "*) exit 0 ;; *) exit 1 ;; esac) &&
		command -v dpkg-deb >/dev/null
}

if [ "$mode" = auto ]; then
	if [ "$STYLE" = debian ] || ! is_debian_like; then mode=container; else mode=native; fi
fi

# Files that make up the source: tracked plus untracked-but-not-ignored, so
# build artifacts and local junk never end up in a Debian-style build.
source_list() { # OUT_FILE
	if git -C "$SRC_DIR" rev-parse --git-dir >/dev/null 2>&1; then
		git -C "$SRC_DIR" ls-files -z --cached --others --exclude-standard >"$1"
	else
		(cd "$SRC_DIR" && find . \( -name .git -o -path ./dist \) -prune -o -type f -printf '%P\0') >"$1"
	fi
}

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
	if [ "$STYLE" = debian ]; then source_list "$OUT_DIR/.deb-tools-sources"; fi
	extra_env=()
	for v in GOPROXY GOPRIVATE GONOSUMDB GOFLAGS; do [ -n "${!v:-}" ] && extra_env+=(-e "$v"); done
	log "building $PKG_NAME $VERSION ($DEB_ARCH) in $BUILD_IMAGE via $engine"
	set +e
	"$engine" run --rm \
		--security-opt label=disable \
		-v "$SRC_DIR:/src:ro" \
		-v "$SCRIPT_DIR:/tools:ro" \
		-v "$OUT_DIR:/out" \
		-v "deb-build-cache:/cache" \
		-e VERSION="$VERSION" -e DEB_ARCH="$DEB_ARCH" -e DEB_MAINTAINER="$DEB_MAINTAINER" \
		-e SRC_DIR=/src -e OUT_DIR=/out -e DEB_CONF="/src/$rel_conf" \
		-e SOURCE_DATE_EPOCH="$SOURCE_DATE_EPOCH" -e DEB_CHANGES="$DEB_CHANGES" \
		-e OUT_OWNER="$owner" -e IN_BUILD_CONTAINER=1 -e HOST_OUT_DIR="$OUT_DIR" \
		-e LINT="$LINT" -e LINTIAN_FAIL_ON="${LINTIAN_FAIL_ON:-}" -e BUILD_IMAGE="$BUILD_IMAGE" "${extra_env[@]}" \
		"$BUILD_IMAGE" bash /tools/build-deb.sh --project /src --native
	status=$?
	rm -f "$OUT_DIR/.deb-tools-sources"
	exit $status
fi

# Run lintian on the given packages, in this (build) environment.
lint_debs() {
	[ -n "$LINT" ] || return 0
	if ! command -v lintian >/dev/null; then
		[ "${IN_BUILD_CONTAINER:-}" = 1 ] || die "--lint needs lintian (apt-get install lintian)"
		apt-get update -qq
		apt-get install -y -qq --no-install-recommends lintian >/dev/null
	fi
	log "running lintian${LINTIAN_PROFILE:+ (profile $LINTIAN_PROFILE)}"
	lintian ${LINTIAN_PROFILE:+--profile "$LINTIAN_PROFILE"} --fail-on "${LINTIAN_FAIL_ON:-error,warning}" --info "$@" >&2 ||
		die "lintian failed"
}

# Print package paths as the caller sees them (the host, in container mode).
report() {
	local deb
	for deb in "$@"; do
		[ -n "${OUT_OWNER:-}" ] && chown "$OUT_OWNER" "$deb"
		deb="${HOST_OUT_DIR:-$OUT_DIR}/$(basename "$deb")"
		log "wrote $deb"
		echo "$deb"
	done
}

# --- Debian-style build (dpkg-buildpackage) ------------------------------------------
if [ "$STYLE" = debian ]; then
	work=$(mktemp -d)
	trap 'rm -rf "$work"' EXIT
	tree=$work/$PKG_NAME
	mkdir -p "$tree" "$OUT_DIR"
	list=$OUT_DIR/.deb-tools-sources
	[ -f "$list" ] || { list=$work/sources; source_list "$list"; }
	while IFS= read -r -d '' f; do
		# Tracked files deleted in the working tree are skipped.
		[ -e "$SRC_DIR/$f" ] || [ -L "$SRC_DIR/$f" ] || continue
		(cd "$SRC_DIR" && cp --parents -a -t "$tree" -- "$f")
	done <"$list"

	if [ "$VERSION" != "$CHANGELOG_VERSION" ]; then
		dist=$(sed -n '1s/^[^)]*) \([^;]*\);.*/\1/p' "$tree/debian/changelog")
		maint=$(sed -n 's/^ -- \(.*>\)  .*/\1/p' "$tree/debian/changelog" | head -1)
		{
			echo "$PKG_NAME ($VERSION) ${dist:-unstable}; urgency=medium"
			echo
			changelog_items
			echo
			echo " -- ${maint:-$DEB_MAINTAINER}  $(LC_ALL=C date -u -R -d "@$SOURCE_DATE_EPOCH")"
			echo
			cat "$tree/debian/changelog"
		} >"$work/changelog" && mv "$work/changelog" "$tree/debian/changelog"
		log "snapshot version $VERSION (debian/changelog has $CHANGELOG_VERSION)"
	fi

	if [ "${IN_BUILD_CONTAINER:-}" = 1 ]; then
		export DEBIAN_FRONTEND=noninteractive
		apt-get update -qq
		apt-get install -y -qq --no-install-recommends dpkg-dev ca-certificates >/dev/null
		(cd "$tree" && apt-get build-dep -y -qq --no-install-recommends ./ >/dev/null)
		export HOME=$work/home GOMODCACHE=/cache/gomod GOPATH=/cache/gopath
		mkdir -p "$HOME"
	fi
	log "dpkg-buildpackage for $PKG_NAME $VERSION ($DEB_ARCH)"
	(cd "$tree" && dpkg-buildpackage --build=binary --no-sign --host-arch="$DEB_ARCH" >&2) ||
		die "dpkg-buildpackage failed"
	debs=()
	for f in "$work"/*.deb; do
		[ -f "$f" ] || continue
		cp "$f" "$OUT_DIR/" && debs+=("$OUT_DIR/$(basename "$f")")
	done
	[ ${#debs[@]} -gt 0 ] || die "dpkg-buildpackage produced no .deb"
	lint_debs "${debs[@]}"
	report "${debs[@]}"
	exit 0
fi

# --- Native build ----------------------------------------------------------------
if [ -n "$GO_MAIN" ]; then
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
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
root=$work/root
mkdir -p "$root/DEBIAN" "$OUT_DIR"

if [ -n "$GO_MAIN" ]; then
	mkdir -p "$root/usr/bin"
	log "compiling $GO_MAIN for linux/$goarch"
	(cd "$SRC_DIR" && CGO_ENABLED=0 GOOS=linux GOARCH=$goarch \
		go build -trimpath -buildvcs=false -ldflags="-s -w" -o "$root/usr/bin/$BIN_NAME" "$GO_MAIN")
fi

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
	changelog_items
	echo
	echo " -- $DEB_MAINTAINER  $(LC_ALL=C date -u -R -d "@$SOURCE_DATE_EPOCH")"
} | gzip -9n >"$doc/changelog.gz"

overrides=$root/usr/share/lintian/overrides/$PKG_NAME
mkdir -p "$(dirname "$overrides")"
{
	if [ -n "$GO_MAIN" ]; then
		echo "# Go binary built with CGO_ENABLED=0 on purpose: no runtime dependencies."
		echo "$PKG_NAME: statically-linked-binary [usr/bin/$BIN_NAME]"
	fi
	for o in "${PKG_LINTIAN_OVERRIDES[@]}"; do echo "$PKG_NAME: $o"; done
} >"$overrides"
[ -s "$overrides" ] || rm -r "$root/usr/share/lintian" # nothing to override
# Normalise permissions: dirs and the binary 0755, everything else 0644.
find "$root" -path "$root/DEBIAN" -prune -o -type d -exec chmod 0755 {} +
find "$root" -path "$root/DEBIAN" -prune -o -type f -exec chmod 0644 {} +
if [ -n "$GO_MAIN" ]; then chmod 0755 "$root/usr/bin/$BIN_NAME"; fi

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
	if [ "$SYSTEMD_STOP_ON_REMOVE" = yes ]; then
	cat >"$root/DEBIAN/prerm" <<EOF
#!/bin/sh
set -e
if [ "\$1" = remove ] && [ -d /run/systemd/system ]; then
	deb-systemd-invoke stop $units >/dev/null 2>&1 || true
fi
EOF
	fi
	cat >"$root/DEBIAN/postrm" <<EOF
#!/bin/sh
set -e
if [ -d /run/systemd/system ]; then
	systemctl daemon-reload >/dev/null 2>&1 || true
fi
EOF
	chmod 0755 "$root/DEBIAN/"*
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
lint_debs "$deb"
report "$deb"
