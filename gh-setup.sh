#!/usr/bin/env bash
# gh-setup.sh: configure a GitHub repository for deb-tools' publishing
# workflows, without the web UI.
#
#   gh-setup.sh apt  --config ~/server-config/github/apt.conf  [--repo OWNER/NAME]
#   gh-setup.sh site --config ~/server-config/github/site-example.com.conf
#
# It creates the "apt" or "site" environment, limits it to tag deployments
# (the tags the workflows publish: "[0-9]*" and "v[0-9]*"), and stores the
# settings from the config file in it: secrets as secrets, the rest as
# variables. Running it again updates everything in place.
#
# Options:
#   --repo OWNER/NAME  repository (default: the one checked out in the current
#                      directory, or --project's)
#   --project DIR      the project checkout (default: current directory)
#   --workflow         also write the caller workflow into the project
#                      (.github/workflows/deb.yml or site.yml) if it is missing
#   --dry-run          show what would be done; prints no secret values
#
# The config file has KEY=value lines (no quoting, no shell: it is parsed,
# not sourced), and must not be readable by group or others. Keys:
#
#   apt:  APT_S3_ENDPOINT, APT_S3_BUCKET, APT_S3_ACCESS_KEY_ID,
#         APT_S3_SECRET_ACCESS_KEY, APT_SIGNING_KEY_FILE (path to the
#         ASCII-armored private key; relative to the config file),
#         optional APT_SIGNING_KEY_PASSPHRASE, APT_S3_REGION, APT_SUITE,
#         APT_COMPONENT, APT_ORIGIN, APT_LABEL, APT_KEY_FILE
#   site: SITE_S3_ENDPOINT, SITE_S3_ACCESS_KEY_ID, SITE_S3_SECRET_ACCESS_KEY,
#         optional SITE_S3_REGION
#
# Needs the GitHub CLI (gh), logged in with admin access to the repository.
set -euo pipefail

die() { echo "gh-setup: $*" >&2; exit 1; }
say() { echo "gh-setup: $*"; }

usage() { sed -n '2,/^set -euo/{/^set -euo/d;s/^# \{0,1\}//;p}' "$0"; }

[ $# -ge 1 ] || { usage >&2; exit 2; }
kind=$1; shift
case $kind in
apt | site) ;;
-h | --help) usage; exit 0 ;;
*) die "first argument must be apt or site, not '$kind'" ;;
esac

config="" repo="" project=. workflow=false dry=false
while [ $# -gt 0 ]; do
	case $1 in
	--config) config=${2:?--config needs a file}; shift 2 ;;
	--repo) repo=${2:?--repo needs OWNER/NAME}; shift 2 ;;
	--project) project=${2:?--project needs a directory}; shift 2 ;;
	--workflow) workflow=true; shift ;;
	--dry-run) dry=true; shift ;;
	-h | --help) usage; exit 0 ;;
	*) die "unknown option $1" ;;
	esac
done
[ -n "$config" ] || die "--config is required"
[ -f "$config" ] || die "$config: no such file"
command -v gh >/dev/null || die "the GitHub CLI (gh) is not installed"

# --- Settings -------------------------------------------------------------------

if [ "$kind" = apt ]; then
	env_name=apt
	required=(APT_S3_ENDPOINT APT_S3_BUCKET APT_S3_ACCESS_KEY_ID APT_S3_SECRET_ACCESS_KEY APT_SIGNING_KEY_FILE)
	secrets=(APT_S3_ACCESS_KEY_ID APT_S3_SECRET_ACCESS_KEY APT_SIGNING_KEY APT_SIGNING_KEY_PASSPHRASE)
	variables=(APT_S3_ENDPOINT APT_S3_BUCKET APT_S3_REGION APT_SUITE APT_COMPONENT APT_ORIGIN APT_LABEL APT_KEY_FILE)
	extra=(APT_SIGNING_KEY_FILE)
else
	env_name=site
	required=(SITE_S3_ENDPOINT SITE_S3_ACCESS_KEY_ID SITE_S3_SECRET_ACCESS_KEY)
	secrets=(SITE_S3_ACCESS_KEY_ID SITE_S3_SECRET_ACCESS_KEY)
	variables=(SITE_S3_ENDPOINT SITE_S3_REGION)
	extra=()
fi

# The config file holds secrets: refuse one others can read.
mode=$(stat -c %a "$config")
[ $((8#$mode & 8#077)) -eq 0 ] || die "$config is readable by others (mode $mode); chmod 600 it"

declare -A conf=()
known=" ${secrets[*]} ${variables[*]} ${extra[*]} "
lineno=0
while IFS= read -r line || [ -n "$line" ]; do
	lineno=$((lineno + 1))
	line=${line%$'\r'}
	[[ $line =~ ^[[:space:]]*(#|$) ]] && continue
	[[ $line =~ ^([A-Z0-9_]+)=(.*)$ ]] || die "$config:$lineno: expected KEY=value"
	key=${BASH_REMATCH[1]} value=${BASH_REMATCH[2]}
	[[ $known == *" $key "* ]] || die "$config:$lineno: $key is not an $kind setting"
	[ "$key" != APT_SIGNING_KEY ] || die "$config:$lineno: give the key as APT_SIGNING_KEY_FILE, a path"
	conf[$key]=$value
done <"$config"
for key in "${required[@]}"; do
	[ -n "${conf[$key]:-}" ] || die "$config: $key is required"
done

# The signing key comes from a file, relative to the config file.
if [ "$kind" = apt ]; then
	keyfile=${conf[APT_SIGNING_KEY_FILE]}
	[[ $keyfile == /* ]] || keyfile=$(dirname "$config")/$keyfile
	[ -f "$keyfile" ] || die "signing key $keyfile: no such file"
	grep -q -- '-----BEGIN PGP PRIVATE KEY BLOCK-----' "$keyfile" ||
		die "$keyfile is not an ASCII-armored private key (gpg --armor --export-secret-subkeys KEYID!)"
	keymode=$(stat -c %a "$keyfile")
	[ $((8#$keymode & 8#077)) -eq 0 ] || die "$keyfile is readable by others (mode $keymode); chmod 600 it"
fi

# --- Repository -------------------------------------------------------------------

if [ -z "$repo" ]; then
	repo=$(cd "$project" && gh repo view --json nameWithOwner --jq .nameWithOwner) ||
		die "no GitHub repository found for $project; pass --repo OWNER/NAME"
fi
[[ $repo =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] || die "bad repository name '$repo'"
say "repository $repo, environment $env_name"
$dry && say "dry run: nothing is changed"

run() {
	if $dry; then
		echo "  would run: $*"
	else
		"$@"
	fi
}

# --- Environment, deployable from tags only ----------------------------------------

run gh api --silent -X PUT "repos/$repo/environments/$env_name" \
	-F 'deployment_branch_policy[protected_branches]=false' \
	-F 'deployment_branch_policy[custom_branch_policies]=true'
say "environment $env_name: deployments from selected tags only"

existing=""
if ! $dry; then
	existing=$(gh api "repos/$repo/environments/$env_name/deployment-branch-policies" \
		--jq '.branch_policies[] | "\(.type):\(.name)"')
fi
for pattern in '[0-9]*' 'v[0-9]*'; do
	if grep -qxF "tag:$pattern" <<<"$existing"; then
		say "  tag rule $pattern: already there"
	else
		run gh api --silent -X POST "repos/$repo/environments/$env_name/deployment-branch-policies" \
			-f "name=$pattern" -f type=tag
		say "  tag rule $pattern: added"
	fi
done

# --- Secrets and variables ------------------------------------------------------------

# Secrets go through stdin: never on a command line (ps, shell history).
set_secret() {
	local name=$1
	if $dry; then
		echo "  would set secret $name"
	else
		gh secret set "$name" --env "$env_name" --repo "$repo" >/dev/null
	fi
	say "  secret $name"
}

for name in "${secrets[@]}"; do
	if [ "$name" = APT_SIGNING_KEY ]; then
		set_secret "$name" <"$keyfile"
	elif [ -n "${conf[$name]:-}" ]; then
		printf '%s' "${conf[$name]}" | set_secret "$name"
	fi
done
for name in "${variables[@]}"; do
	[ -n "${conf[$name]:-}" ] || continue
	run gh variable set "$name" --env "$env_name" --repo "$repo" --body "${conf[$name]}" >/dev/null
	say "  variable $name=${conf[$name]}"
done

# Settings the config file leaves out but the environment still has (from an
# earlier run, or set by hand) would still be used: point them out.
if ! $dry; then
	want=" "
	for name in "${secrets[@]}" "${variables[@]}"; do
		[ -n "${conf[$name]:-}" ] || [ "$name" = APT_SIGNING_KEY ] && want+="$name "
	done
	while read -r name; do
		[ -n "$name" ] && [[ $want != *" $name "* ]] &&
			say "  note: $name is still set in the environment but not in $config (gh secret/variable delete $name --env $env_name)"
	done < <(gh secret list --env "$env_name" --repo "$repo" --json name --jq '.[].name' || true
		gh variable list --env "$env_name" --repo "$repo" --json name --jq '.[].name' || true)
	# Repository-level copies are shadowed by the environment's: unneeded.
	while read -r name; do
		[ -n "$name" ] && [[ $want == *" $name "* ]] &&
			say "  note: $name is also a repository-level secret/variable; the environment's wins (gh secret/variable delete $name)"
	done < <(gh secret list --repo "$repo" --json name --jq '.[].name' || true
		gh variable list --repo "$repo" --json name --jq '.[].name' || true)
fi

# --- Caller workflow --------------------------------------------------------------------

if $workflow; then
	if [ "$kind" = apt ]; then
		wf=$project/.github/workflows/deb.yml
		content='name: deb
on:
  push:
    tags: ["[0-9]*", "v[0-9]*"]
  workflow_dispatch:
jobs:
  deb:
    uses: jsol/deb-tools/.github/workflows/deb.yml@v1
    secrets: inherit
    permissions:
      contents: write'
	else
		wf=$project/.github/workflows/site.yml
		content='name: site
on:
  push:
    branches: [main]
    tags: ["[0-9]*", "v[0-9]*"]
  pull_request:
  workflow_dispatch:
jobs:
  site:
    uses: jsol/deb-tools/.github/workflows/hugo.yml@v1
    secrets: inherit'
	fi
	if [ -e "$wf" ]; then
		say "workflow $wf: already there, left alone"
	elif $dry; then
		say "would write $wf"
	else
		mkdir -p "$(dirname "$wf")"
		printf '%s\n' "$content" >"$wf"
		say "wrote $wf (commit it)"
	fi
fi

$dry || say "done: tag pushes to $repo now publish"
