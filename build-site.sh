#!/usr/bin/env bash
# Build a Hugo site described by the project's site.conf, part of deb-tools.
#
# Usage: build-site.sh [--project DIR] [--publish [--dry-run]]
#
# The project is DIR, or else the git repository containing the current
# directory. The site is built into <project>/public (cleaned first) and the
# path printed. --publish then mirrors it into SITE_S3_BUCKET with
# site-publish (credentials from SITE_S3_* in the environment, see README);
# --dry-run shows what that would change.
#
# site.conf (sourced as bash):
#   SITE_URL=https://example.com/      baseURL; its host names the bucket
#   SITE_BUCKET=example.com            optional, default: the host of SITE_URL
#   HUGO_VERSION=0.165.0               the version CI installs (extended)
#   HUGO_ARGS="--gc --minify"          optional extra hugo arguments
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
die() { echo "build-site: $*" >&2; exit 1; }
log() { echo "build-site: $*" >&2; }

publish= dry_run=
while [ $# -gt 0 ]; do
	case $1 in
	--project) [ $# -ge 2 ] || die "--project needs a directory"; SRC_DIR=$2; shift ;;
	--project=*) SRC_DIR=${1#--project=} ;;
	--publish) publish=1 ;;
	--dry-run) dry_run=1 ;;
	*) die "unknown argument: $1 (use --project DIR, --publish, --dry-run)" ;;
	esac
	shift
done
if [ -z "${SRC_DIR:-}" ]; then
	SRC_DIR=$(git rev-parse --show-toplevel 2>/dev/null) || SRC_DIR=$PWD
fi
SRC_DIR=$(cd "$SRC_DIR" && pwd)
CONF=$SRC_DIR/site.conf
[ -f "$CONF" ] || die "missing $CONF"

SITE_URL= SITE_BUCKET= HUGO_VERSION= HUGO_ARGS="--gc --minify"
# shellcheck source=/dev/null
. "$CONF"
[[ $SITE_URL =~ ^https?://([^/:]+) ]] || die "SITE_URL must be an http(s) URL, got '$SITE_URL'"
SITE_BUCKET=${SITE_BUCKET:-${BASH_REMATCH[1]}}
[[ $SITE_URL == */ ]] || SITE_URL=$SITE_URL/

command -v hugo >/dev/null || die "hugo is not installed (CI installs version ${HUGO_VERSION:-?})"
have=$(hugo version | sed -n 's/^hugo v\([0-9.]*\).*/\1/p')
if [ -n "$HUGO_VERSION" ] && [ "$have" != "$HUGO_VERSION" ]; then
	log "warning: hugo $have here, site.conf pins $HUGO_VERSION (what CI builds with)"
fi

# Themes are usually submodules: fetch them if they are missing.
if [ -f "$SRC_DIR/.gitmodules" ] && git -C "$SRC_DIR" submodule status | grep -q '^-'; then
	log "initialising submodules"
	git -C "$SRC_DIR" submodule update --init --recursive >&2
fi

out=$SRC_DIR/public
log "building $SITE_URL with hugo $have"
# shellcheck disable=SC2086
(cd "$SRC_DIR" && hugo --quiet --cleanDestinationDir --destination "$out" --baseURL "$SITE_URL" $HUGO_ARGS) >&2
[ -f "$out/index.html" ] || die "hugo produced no index.html"
log "built $(find "$out" -type f | wc -l) files in $out"

if [ -n "$publish" ]; then
	export SITE_S3_BUCKET=$SITE_BUCKET
	args=()
	[ -z "$dry_run" ] || args+=(--dry-run)
	# Build, then run: `go run` would turn the tool's exit status 78 ("not
	# configured") into 1.
	tool=$(mktemp)
	trap 'rm -f "$tool"' EXIT
	(cd "$SCRIPT_DIR" && go build -o "$tool" ./cmd/site-publish)
	"$tool" "${args[@]}" "$out"
fi
echo "$out"
