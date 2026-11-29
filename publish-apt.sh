#!/usr/bin/env bash
# Publish .deb files to a signed apt repository in an S3 bucket (e.g. Garage),
# part of deb-tools. Several projects can publish into the same repository.
#
# Usage: publish-apt.sh [--native | --container] PACKAGE.deb...
#
# Repository layout in the bucket:
#   dists/$APT_SUITE/{Release,Release.gpg,InRelease}
#   dists/$APT_SUITE/$APT_COMPONENT/binary-<arch>/Packages{,.gz}
#   pool/$APT_COMPONENT/<letter>/<package>/<file>.deb
#   $APT_KEY_FILE                      (public signing key, for clients)
#
# Required environment (the script exits 78 if any is missing, so callers can
# treat "not configured" differently from a failure):
#   APT_S3_ENDPOINT        e.g. https://s3.example.com
#   APT_S3_BUCKET          bucket name
#   APT_S3_ACCESS_KEY_ID, APT_S3_SECRET_ACCESS_KEY
#   APT_SIGNING_KEY        ASCII-armored private key (a signing subkey is best)
# Optional:
#   APT_SIGNING_KEY_PASSPHRASE
#   APT_S3_REGION (garage)  APT_SUITE (stable)  APT_COMPONENT (main)
#   APT_ORIGIN / APT_LABEL (apt-repo)  APT_KEY_FILE (archive-key.asc)
#
# Uploads in an order that keeps the repository consistent for clients: the
# .deb first, then the Packages indexes, then Release/InRelease last. Garage has
# no conditional writes, so instead of a lock the remote Release is re-checked
# right before the indexes are uploaded; if another publisher changed it, the
# merge is redone. Serialize publishers (e.g. a CI concurrency group) as well.
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
BUILD_IMAGE=${BUILD_IMAGE:-docker.io/library/ubuntu:24.04}
die() { echo "publish-apt: $*" >&2; exit 1; }
log() { echo "publish-apt: $*" >&2; }

mode=auto
case ${1:-} in
--native) mode=native; shift ;;
--container) mode=container; shift ;;
esac
[ $# -gt 0 ] || die "usage: $0 [--native|--container] PACKAGE.deb..."

required=(APT_S3_BUCKET APT_SIGNING_KEY)
# Tests may point the script at another rclone backend (RCLONE_CONFIG_APTREPO_*).
[ -n "${RCLONE_CONFIG_APTREPO_TYPE:-}" ] || required+=(APT_S3_ENDPOINT APT_S3_ACCESS_KEY_ID APT_S3_SECRET_ACCESS_KEY)
missing=()
for v in "${required[@]}"; do [ -n "${!v:-}" ] || missing+=("$v"); done
if [ ${#missing[@]} -gt 0 ]; then
	echo "publish-apt: not configured, skipping (missing: ${missing[*]})" >&2
	exit 78 # EX_CONFIG
fi

APT_SUITE=${APT_SUITE:-stable}
APT_COMPONENT=${APT_COMPONENT:-main}
APT_ORIGIN=${APT_ORIGIN:-apt-repo}
APT_LABEL=${APT_LABEL:-$APT_ORIGIN}
APT_KEY_FILE=${APT_KEY_FILE:-archive-key.asc}

debs=()
for f in "$@"; do
	[ -f "$f" ] || die "no such file: $f"
	debs+=("$(cd "$(dirname "$f")" && pwd)/$(basename "$f")")
done

have_tools() { command -v apt-ftparchive >/dev/null && command -v rclone >/dev/null && command -v gpg >/dev/null && command -v dpkg-deb >/dev/null; }
if [ "$mode" = auto ]; then
	if have_tools; then mode=native; else mode=container; fi
fi

if [ "$mode" = container ] && [ "${IN_PUBLISH_CONTAINER:-}" != 1 ]; then
	engine=${CONTAINER_ENGINE:-}
	if [ -z "$engine" ]; then
		if command -v podman >/dev/null; then engine=podman
		elif command -v docker >/dev/null; then engine=docker
		else die "need apt-ftparchive, rclone and gpg, or podman/docker"; fi
	fi
	mounts=() args=()
	i=0
	for d in "${debs[@]}"; do
		mounts+=(-v "$d:/debs/$i/$(basename "$d"):ro") args+=("/debs/$i/$(basename "$d")")
		i=$((i + 1))
	done
	envs=()
	for v in APT_S3_ENDPOINT APT_S3_BUCKET APT_S3_ACCESS_KEY_ID APT_S3_SECRET_ACCESS_KEY \
		APT_S3_REGION APT_SIGNING_KEY APT_SIGNING_KEY_PASSPHRASE APT_SUITE APT_COMPONENT \
		APT_ORIGIN APT_LABEL APT_KEY_FILE $(compgen -e RCLONE_CONFIG_APTREPO_ || true); do
		[ -n "${!v+x}" ] && envs+=(-e "$v") # name only: values never hit the command line
	done
	log "publishing via $engine in $BUILD_IMAGE"
	exec "$engine" run --rm --security-opt label=disable \
		-v "$SCRIPT_DIR:/scripts:ro" "${mounts[@]}" "${envs[@]}" -e IN_PUBLISH_CONTAINER=1 \
		"$BUILD_IMAGE" bash -c '
			export DEBIAN_FRONTEND=noninteractive
			apt-get update -qq && apt-get install -y -qq --no-install-recommends \
				rclone apt-utils gnupg ca-certificates >/dev/null
			exec bash /scripts/publish-apt.sh --native "$@"' publish-apt "${args[@]}"
fi
have_tools || die "missing tools: install rclone apt-utils gnupg"

# --- rclone remote "aptrepo" from the APT_S3_* settings -------------------------
if [ -z "${RCLONE_CONFIG_APTREPO_TYPE:-}" ]; then
	export RCLONE_CONFIG_APTREPO_TYPE=s3 RCLONE_CONFIG_APTREPO_PROVIDER=Other
	export RCLONE_CONFIG_APTREPO_ENV_AUTH=false
	export RCLONE_CONFIG_APTREPO_ENDPOINT=$APT_S3_ENDPOINT
	export RCLONE_CONFIG_APTREPO_REGION=${APT_S3_REGION:-garage}
	export RCLONE_CONFIG_APTREPO_ACCESS_KEY_ID=$APT_S3_ACCESS_KEY_ID
	export RCLONE_CONFIG_APTREPO_SECRET_ACCESS_KEY=$APT_S3_SECRET_ACCESS_KEY
	export RCLONE_CONFIG_APTREPO_FORCE_PATH_STYLE=true
	export RCLONE_CONFIG_APTREPO_NO_CHECK_BUCKET=true
	export RCLONE_CONFIG_APTREPO_ACL=private
fi
unset APT_S3_ACCESS_KEY_ID APT_S3_SECRET_ACCESS_KEY
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export RCLONE_CONFIG=/dev/null # ignore any user config
R="aptrepo:$APT_S3_BUCKET"
rc() { rclone --retries 3 --low-level-retries 5 -q "$@"; }
# fetch REMOTE LOCAL: 0 = fetched, 1 = does not exist; any other failure is fatal,
# so an unreadable repository is never mistaken for an empty one.
fetch() {
	local code=0
	rc "${3:-copyto}" "$1" "$2" 2>"$work/rclone.err" || code=$?
	case $code in
	0) return 0 ;;
	3 | 4) return 1 ;; # rclone: directory / file not found
	*) cat "$work/rclone.err" >&2; die "reading $1 failed (rclone exit $code)" ;;
	esac
}
no_cache=(--header-upload "Cache-Control: no-cache")

# --- Signing key -----------------------------------------------------------------------
export GNUPGHOME=$work/gnupg
mkdir -m 0700 "$GNUPGHOME"
gpg --batch --quiet --import <<<"$APT_SIGNING_KEY" 2>/dev/null || die "cannot import APT_SIGNING_KEY"
unset APT_SIGNING_KEY
keyid=$(gpg --batch --with-colons --list-secret-keys | awk -F: '$1 == "sec" { print $5; exit }')
[ -n "$keyid" ] || die "APT_SIGNING_KEY contains no secret key"
sign() { # sign MODE OUT IN
	local mode=$1 out=$2 in=$3
	if [ -n "${APT_SIGNING_KEY_PASSPHRASE:-}" ]; then
		gpg --batch --yes --pinentry-mode loopback --passphrase-fd 3 --local-user "$keyid" \
			--digest-algo SHA512 "$mode" -o "$out" "$in" 3<<<"$APT_SIGNING_KEY_PASSPHRASE"
	else
		gpg --batch --yes --local-user "$keyid" --digest-algo SHA512 "$mode" -o "$out" "$in"
	fi
}

# --- Upload the packages to the pool (never overwrite different content) --------------
pkgs=$work/new
mkdir -p "$pkgs"
for d in "${debs[@]}"; do
	name=$(dpkg-deb -f "$d" Package) ver=$(dpkg-deb -f "$d" Version) arch=$(dpkg-deb -f "$d" Architecture)
	letter=${name:0:1}
	[[ $name == lib?* ]] && letter=${name:0:4}
	rel="pool/$APT_COMPONENT/$letter/$name/$(basename "$d")"
	mkdir -p "$pkgs/$(dirname "$rel")"
	cp "$d" "$pkgs/$rel"
	if fetch "$R/$rel" "$work/existing.deb"; then
		cmp -s "$work/existing.deb" "$d" || die "$rel already exists with different content; bump the version"
		log "$rel already published"
	else
		rc copyto "$d" "$R/$rel"
		log "uploaded $rel"
	fi
	echo "$name $ver $arch" >>"$work/published"
done
(cd "$pkgs" && apt-ftparchive packages pool) >"$work/new-stanzas"

# --- Merge indexes, sign, and upload (redo if another publisher got in between) -------
for attempt in 1 2 3 4 5; do
	repo=$work/repo-$attempt
	suite_dir=$repo/dists/$APT_SUITE
	mkdir -p "$suite_dir"
	fetch "$R/dists/$APT_SUITE" "$suite_dir" copy || log "no existing $APT_SUITE suite, creating it"
	if [ -f "$suite_dir/Release" ]; then cp "$suite_dir/Release" "$work/base-Release"
	else : >"$work/base-Release"; fi
	rm -f "$suite_dir/Release" "$suite_dir/Release.gpg" "$suite_dir/InRelease"

	# Architectures the new packages go into ("all" goes into every existing one).
	arches=$(find "$suite_dir" -path "*/binary-*" -type d -printf '%f\n' 2>/dev/null | sed 's/^binary-//' | sort -u)
	while read -r _ _ a; do [ "$a" != all ] && arches=$(printf '%s\n%s\n' "$arches" "$a"); done <"$work/published"
	arches=$(grep -v '^$' <<<"$arches" | sort -u)
	[ -n "$arches" ] || arches=amd64

	for a in $arches; do
		dir=$suite_dir/$APT_COMPONENT/binary-$a
		mkdir -p "$dir"
		[ -f "$dir/Packages" ] || : >"$dir/Packages"
		# Keep every stanza except those replaced by a newly published package.
		awk -v pubs="$work/published" -v arch="$a" '
			BEGIN { while ((getline l < pubs) > 0) { split(l, f, " "); drop[f[1] " " f[2] " " f[3]] = 1 } RS = ""; ORS = "\n\n" }
			{ p = v = ar = ""
			  n = split($0, lines, "\n")
			  for (i = 1; i <= n; i++) {
				if (lines[i] ~ /^Package: /) p = substr(lines[i], 10)
				else if (lines[i] ~ /^Version: /) v = substr(lines[i], 10)
				else if (lines[i] ~ /^Architecture: /) ar = substr(lines[i], 15)
			  }
			  if (!((p " " v " " ar) in drop)) print }' "$dir/Packages" >"$dir/Packages.new"
		awk -v arch="$a" 'BEGIN { RS = ""; ORS = "\n\n" }
			{ if ($0 ~ ("\nArchitecture: (" arch "|all)\n")) print }' "$work/new-stanzas" >>"$dir/Packages.new"
		sed -i -e '$!b' -e '/^$/d' "$dir/Packages.new"
		mv "$dir/Packages.new" "$dir/Packages"
		gzip -9nc "$dir/Packages" >"$dir/Packages.gz"
	done

	all_arches=$(find "$suite_dir" -path "*/binary-*" -type d -printf '%f\n' | sed 's/^binary-//' | sort -u | tr '\n' ' ')
	components=$(find "$suite_dir" -mindepth 1 -maxdepth 1 -type d -printf '%f\n' | sort | tr '\n' ' ')
	apt-ftparchive \
		-o APT::FTPArchive::Release::Origin="$APT_ORIGIN" \
		-o APT::FTPArchive::Release::Label="$APT_LABEL" \
		-o APT::FTPArchive::Release::Suite="$APT_SUITE" \
		-o APT::FTPArchive::Release::Codename="$APT_SUITE" \
		-o APT::FTPArchive::Release::Architectures="${all_arches% }" \
		-o APT::FTPArchive::Release::Components="${components% }" \
		release "$suite_dir" >"$work/Release"
	mv "$work/Release" "$suite_dir/Release"
	sign --clearsign "$suite_dir/InRelease" "$suite_dir/Release"
	sign --detach-sign "$suite_dir/Release.gpg" "$suite_dir/Release"

	# Abort this round if the remote Release changed since we read it.
	fetch "$R/dists/$APT_SUITE/Release" "$work/now-Release" || : >"$work/now-Release"
	if ! cmp -s "$work/base-Release" "$work/now-Release"; then
		log "repository changed during publish, retrying ($attempt)"
		sleep $((attempt * 2))
		continue
	fi

	# Indexes first, Release files last: clients never see a Release that
	# points at indexes that are not there yet.
	(cd "$repo" && find "dists/$APT_SUITE" -name 'Packages*' -type f) | while read -r f; do
		rc copyto "${no_cache[@]}" "$repo/$f" "$R/$f"
	done
	for f in Release.gpg Release InRelease; do
		rc copyto "${no_cache[@]}" "$suite_dir/$f" "$R/dists/$APT_SUITE/$f"
	done
	gpg --batch --armor --export "$keyid" >"$work/key.asc"
	rc copyto "${no_cache[@]}" "$work/key.asc" "$R/$APT_KEY_FILE"
	log "published to $APT_SUITE/$APT_COMPONENT: $(awk '{ printf "%s%s %s (%s)", s, $1, $2, $3; s = ", " }' "$work/published")"
	exit 0
done
die "repository kept changing; gave up after 5 attempts"
