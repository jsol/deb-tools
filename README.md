# deb-tools

Build Go services into lintian-clean `.deb` packages and publish them to a
signed apt repository in an S3 bucket (for example Garage). Shared by several
projects: each project only keeps a `packaging/deb.conf` and a short workflow.

| File | What it does |
| --- | --- |
| `build-deb.sh` | Builds `<project>/dist/*.deb`, from `packaging/deb.conf` or the project's own `debian/`. |
| `cmd/apt-publish` | Go tool that adds `.deb` files to the apt repository, keeping other packages. |
| `.github/workflows/deb.yml` | Reusable workflow: build, lint, release, publish. |
| `.github/workflows/apt-publish.yml` | Reusable workflow: publish .deb files a project built itself (an artifact). |
| `build-site.sh` | Builds a Hugo site from its `site.conf`; `--publish` syncs it to its bucket. |
| `cmd/site-publish` | Go tool that mirrors a built site into an S3 website bucket. |
| `.github/workflows/hugo.yml` | Reusable workflow: build a Hugo site, publish it on tags. |
| `examples/site.conf` | Annotated site config. |
| `examples/deb.conf` | Annotated project config. |

## Using it in a project

Two kinds of projects are supported:

- **Simple:** `packaging/deb.conf` describes the package (start from
  `examples/deb.conf`). A static Go binary (`CGO_ENABLED=0`) is built and
  assembled with `dpkg-deb`, together with the files you list. The package
  installs on any Debian or Ubuntu release.
- **Debian:** the project has its own `debian/` directory (debhelper), for
  anything beyond that: CGO, conffiles, sysusers, man pages, several binary
  packages. `build-deb.sh` runs `dpkg-buildpackage` in a container of the
  target release, after installing the build dependencies from
  `debian/control`. An optional `packaging/deb.conf` only sets:

  ```sh
  BUILD_IMAGE=docker.io/library/ubuntu:26.04   # default ubuntu:24.04
  LINTIAN_PROFILE=ubuntu
  ```

  The version comes from `debian/changelog`. Untagged builds get a snapshot
  entry such as `1.2.0+3.gabc1234` (commits since the changelog last
  changed); a tag that does not match the changelog gives a warning.

Then add `.github/workflows/deb.yml`:

   ```yaml
   name: deb
   on:
     push:
       tags: ["[0-9]*", "v[0-9]*"]
     workflow_dispatch:
   jobs:
     deb:
       uses: jsol/deb-tools/.github/workflows/deb.yml@v1
       secrets: inherit
       permissions:
         contents: write
   ```

Pushing a tag such as `1.2.3` builds the package, runs lintian, attaches the
`.deb` to the GitHub release and publishes it to the apt repository. A manual
run only builds and uploads it as an artifact.

## Running locally

From inside the project:

```sh
~/git/github.com/jsol/deb-tools/build-deb.sh --lint
go run github.com/jsol/deb-tools/cmd/apt-publish@latest dist/*.deb   # needs APT_* set
```

Simple projects build directly on Debian/Ubuntu and in a container of
`BUILD_IMAGE` elsewhere (e.g. Fedora); Debian-style projects always use the
container. Both podman (rootless, with SELinux) and docker work. Force either
mode with `--native` or `--container`. `--lint` runs lintian in the build
environment and fails on errors and warnings (`LINTIAN_FAIL_ON` changes the
levels). `apt-publish` is a plain Go
program and needs no container or external tools. `apt-publish --dir DIR`
writes the repository to a local directory instead of S3.

## Versions

`build-deb.sh` derives the version from git: tag `1.2.3` (or `v1.2.3`) gives
`1.2.3`; three commits later gives `1.2.3+3.gabc1234`; uncommitted changes add
`.dirty`. Override with `VERSION=`. The changelog lists the commit subjects
since the previous tag.

## Keeping the secrets to tag builds

Both workflows build in a job without secrets, for any push or pull request,
and publish in a separate job that runs only for tags and is the only one
using an environment: `apt` for packages, `site` for Hugo sites. Put the
secrets below in those environments (Settings > Environments) rather than in
the repository, and restrict each environment with "Deployment branches and
tags" > "Selected branches and tags" to the tag patterns `[0-9]*` and
`v[0-9]*`. Then only tag runs ever receive the keys; a pushed branch with a
modified workflow cannot. Optionally require your approval per deployment.

### Setting it up from the command line

`gh-setup.sh` does all of the above with the GitHub CLI (`gh auth login`
first), from a config file kept outside git, e.g. next to other server
secrets:

```sh
gh-setup.sh apt  --config ~/server-config/github/apt.conf --workflow        # in a package checkout
gh-setup.sh site --config ~/server-config/github/site-example.com.conf --repo OWNER/site
```

It creates the environment, allows only the two tag patterns to deploy to
it, and stores the settings: keys as secrets (passed to `gh` on stdin, never
as arguments), the rest as variables. `--workflow` also writes the caller
workflow if the project lacks one; `--dry-run` shows what would change. It is
safe to run again (e.g. after rotating a key), and points out settings that
are left over in the environment, or duplicated at repository level. See
`examples/github-apt.conf` and `examples/github-site.conf` for the keys.

Environments in private repositories need a paid GitHub plan; public
repositories have them for free.

## Apt repository settings

Settings (in the repository's `apt` environment, see above):

| Setting | Kind | |
| --- | --- | --- |
| `APT_S3_ENDPOINT` | variable or secret | S3 URL, e.g. `https://s3.example.com` |
| `APT_S3_BUCKET` | variable or secret | Bucket holding the repository |
| `APT_S3_ACCESS_KEY_ID`, `APT_S3_SECRET_ACCESS_KEY` | secret | Key with read and write access to that bucket only |
| `APT_SIGNING_KEY` | secret | ASCII-armored private signing key (ideally a signing subkey) |
| `APT_SIGNING_KEY_PASSPHRASE` | secret | Optional |

Where a setting may be either, a secret takes precedence over a variable of
the same name.

Optional variables: `APT_S3_REGION` (`garage`), `APT_SUITE` (`stable`),
`APT_COMPONENT` (`main`), `APT_ORIGIN` / `APT_LABEL` (`apt-repo`),
`APT_KEY_FILE` (`archive-key.asc`).

`apt-publish` exits with 78 when it is not configured, which the workflow
reports as a skipped step. It never overwrites a published `.deb` with
different content, and stops if the repository cannot be read rather than
treating it as empty. It verifies the existing indexes against `Release`
and uploads in an order that keeps the repository consistent for clients:
packages, then indexes, then `Release.gpg`, `Release` and `InRelease`.
Garage has no conditional writes, so instead of a lock it re-checks `Release`
right before uploading and redoes the merge if another publisher changed it.

Run the tests with `go test -race ./...`.

Clients:

```sh
curl -fsSL https://apt.example.com/archive-key.asc | sudo gpg --dearmor -o /etc/apt/keyrings/myrepo.gpg
```

```
# /etc/apt/sources.list.d/myrepo.sources
Types: deb
URIs: https://apt.example.com/
Suites: stable
Components: main
Signed-By: /etc/apt/keyrings/myrepo.gpg
```

## Releasing deb-tools

Projects use the moving `v1` tag. After a change has been tested on one
project:

```sh
git tag v1.0.1 && git tag -f v1 && git push origin v1.0.1 && git push -f origin v1
```

Breaking changes (to `deb.conf` or the workflow inputs) go in `v2`.

## Hugo sites

A site repository needs a `site.conf` (start from `examples/site.conf`) and
`.github/workflows/site.yml`:

```yaml
name: site
on:
  push:
    branches: [main]
    tags: ["[0-9]*", "v[0-9]*"]
  pull_request:
  workflow_dispatch:
jobs:
  site:
    uses: jsol/deb-tools/.github/workflows/hugo.yml@v1
    secrets: inherit
```

Every push builds the site (with the Hugo version pinned in `site.conf`,
installed from Hugo's releases and checked against their checksums); tag
pushes also publish it. Locally, with your own `hugo`:

```sh
~/git/github.com/jsol/deb-tools/build-site.sh                       # build into public/
~/git/github.com/jsol/deb-tools/build-site.sh --publish --dry-run   # show what would change
~/git/github.com/jsol/deb-tools/build-site.sh --publish             # needs SITE_S3_* set
```

`site-publish` uploads only changed files (by MD5), assets before pages, and
deletes files that no longer exist, last. Pages, feeds and JSON get
`Cache-Control: no-cache`; Hugo's fingerprinted assets a year; other assets an
hour. It refuses to publish an empty build or to delete more than half of a
bucket (`--allow-mass-delete`), and exits 78 when not configured.

Settings for a site repository, in its `site` environment (see "Keeping the
secrets to tag builds"): the secrets `SITE_S3_ACCESS_KEY_ID` and
`SITE_S3_SECRET_ACCESS_KEY`, and `SITE_S3_ENDPOINT` as a variable (or a
secret, which takes precedence). Optional variable: `SITE_S3_REGION`
(default `garage`). The bucket comes from `site.conf`.

Garage setup per site, where the bucket is named after the domain:

```sh
garage bucket create example.com
garage bucket website --allow --index-document index.html --error-document 404.html example.com
garage key create site-example-com          # prints the key ID and secret once
garage bucket allow --read --write example.com --key site-example-com
```

Then add the domain to the website socket's `[X-Caddy]` `FQDN=` list.
