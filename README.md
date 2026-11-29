# deb-tools

Build Go services into lintian-clean `.deb` packages and publish them to a
signed apt repository in an S3 bucket (for example Garage). Shared by several
projects: each project only keeps a `packaging/deb.conf` and a short workflow.

| File | What it does |
| --- | --- |
| `build-deb.sh` | Builds `<project>/dist/<pkg>_<version>_<arch>.deb` from `packaging/deb.conf`. |
| `cmd/apt-publish` | Go tool that adds `.deb` files to the apt repository, keeping other packages. |
| `.github/workflows/deb.yml` | Reusable workflow: build, lint, release, publish. |
| `examples/deb.conf` | Annotated project config. |

## Using it in a project

1. Add `packaging/deb.conf` (start from `examples/deb.conf`).
2. Add `.github/workflows/deb.yml`:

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
~/git/github.com/jsol/deb-tools/build-deb.sh
go run github.com/jsol/deb-tools/cmd/apt-publish@latest dist/*.deb   # needs APT_* set
```

On Debian/Ubuntu `build-deb.sh` runs directly. Elsewhere (e.g. Fedora) it
re-runs itself in an `ubuntu:24.04` container using podman or docker; force
either mode with `--native` or `--container`. `apt-publish` is a plain Go
program and needs no container or external tools. `apt-publish --dir DIR`
writes the repository to a local directory instead of S3.

## Versions

`build-deb.sh` derives the version from git: tag `1.2.3` (or `v1.2.3`) gives
`1.2.3`; three commits later gives `1.2.3+3.gabc1234`; uncommitted changes add
`.dirty`. Override with `VERSION=`. The changelog lists the commit subjects
since the previous tag.

## Apt repository settings

Secrets (organization secrets work for all projects at once, or put them in
an `apt` environment):

| Secret | |
| --- | --- |
| `APT_S3_ENDPOINT` | S3 URL, e.g. `https://s3.example.com` |
| `APT_S3_BUCKET` | Bucket holding the repository |
| `APT_S3_ACCESS_KEY_ID`, `APT_S3_SECRET_ACCESS_KEY` | Key with read and write access to that bucket only |
| `APT_SIGNING_KEY` | ASCII-armored private signing key (ideally a signing subkey) |
| `APT_SIGNING_KEY_PASSPHRASE` | Optional |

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
