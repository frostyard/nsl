---
description: Build nsl and its images from source, run the tests, and edit this site.
---

# Build from source

## The CLI

You'll need Go 1.27.5 or newer to build nsl. To run the checks, install the golangci-lint version pinned in `mise.toml`. [mise ↗](https://mise.jdx.dev) installs it and verifies it against `mise.lock`. It also installs the pinned Node, which `make verify` needs for the template gate.

```sh
mise install  # the pinned golangci-lint, svu and Node
make build    # build/nsl
make check    # format, then verify
make verify   # tidiness, license notices, vet, formatting, lint, the template gate and tests; changes nothing
make ci       # what CI runs: verify, race-enabled tests with coverage, cross builds
```

You can run the unit tests without root or a VM. They use fake tools and local processes.

### Releases, Homebrew and APT

`make bump` tags the next stable version from a clean, verified `main`.
GoReleaser Pro publishes the Linux archives and the amd64 `frostyard-nsl`
deb as GitHub release assets. The workflow attests the assets and their
checksums. A stable `vX.Y.Z` tag also updates Homebrew and requests APT
publication:

- GoReleaser generates `Casks/nsl.rb` for
  [`frostyard/homebrew-tap` ↗](https://github.com/frostyard/homebrew-tap),
  commits it to `bump/nsl-VERSION` and opens a pull request into the tap's
  `main`. The tap serves the new release only after a maintainer merges it.
  GoReleaser only warns if GitHub refuses the pull request; check the tap
  after each release.
- After attesting the deb, the workflow sends `publish-deb` to
  [`frostyard/apt-publisher` ↗](https://github.com/frostyard/apt-publisher).
  The publisher verifies provenance, publishes to `trixie/main` and
  `forky/main`, and checks that the package installs from public APT.
  Check the publisher run and both suites; success in the nsl release
  workflow only confirms the request, not publication.

Snapshots and prerelease tags do not update the stable cask or request APT
publication. The tag workflow needs `GORELEASER_KEY` and
`HOMEBREW_TAP_TOKEN`, a fine-grained token with Contents and Pull requests
write access to the tap only. Before the first stable tag with the deb,
make sure the publisher has registered `frostyard/nsl` and share the org
`APT_PUBLISH_TOKEN` with this repository. A missing tap token, or a missing
APT token on a stable tag, stops the workflow before publication.
`GITHUB_TOKEN` publishes only this repository's release and provenance;
the APT publisher owns the repository's signing and write credentials.

Archive names carry no version, such as `nsl_linux_amd64.tar.gz`, because the
[install guide](../getting-started/install.md#download-a-release) downloads
them through `releases/latest/download/`. Keep them stable.

Run `make release-check` with GoReleaser Pro when editing `.goreleaser.yaml`.
The release-config CI job runs the same check and builds a snapshot.
`scripts/check-cask.py` checks the rendered cask for Homebrew's
`Cask/ZapNotRequired` requirement. `scripts/check-deb.sh` checks the
package identity, group-tool dependency and installed files, and compares
the executable with the one in the amd64 archive. Both workflows pin the same exact GoReleaser Pro version; bump the
pin in both together. Fork and Dependabot pull requests without
`GORELEASER_KEY` skip these checks with a notice; merge-group and main runs
do not skip them.

See [ADR-0020 ↗](https://github.com/frostyard/nsl/blob/main/docs/adr/0020-homebrew-tap-publication.md)
for Homebrew and [ADR-0027 ↗](https://github.com/frostyard/nsl/blob/main/docs/adr/0027-publish-the-nsl-deb.md)
for the deb.

## The images

The image builder runs mkosi inside a disposable Lima VM using pinned [nspawn/mkosi-definitions ↗](https://github.com/nspawn/mkosi-definitions) recipes. Build dependencies stay in that VM. On the host, you'll need Lima 2.2.0, Python 3, Git, Go and `flock`.

```sh
make build
./scripts/bootstrap-poc.sh --waypipe   # optional: pinned Lima and Waypipe under build/poc
source build/poc/env.sh

# The VM image.
scripts/build-image.sh --role vm
image=build/image/share/nsl-vm-trixie-x86-64-r11.raw
build/nsl update --image "$image" --digest "sha256:$(sha256sum "$image" | cut -d' ' -f1)"
build/nsl recover

# A machine image, and a machine from it.
scripts/build-image.sh --role machine --distribution debian
machine=build/image/share/nsl-machine-debian-trixie-x86-64-r6.tar.zst
build/nsl create debian --image "$machine" --digest "sha256:$(sha256sum "$machine" | cut -d' ' -f1)"
```

Each build prints a `Built PATH` line. Use that path for `image` or `machine` if the profile revision differs from these examples.

`--distribution` also takes `ubuntu`, `fedora`, `centos`, `arch`, `opensuse` and `azure`; `--distribution opensuse --release 16.0` builds Leap, and `--release` also picks Debian `testing`, Fedora `rawhide` and Ubuntu `noble`. The [image build notes ↗](https://github.com/frostyard/nsl/blob/main/image/README.md) describe the layers and the builder.

## Accept images in disposable VMs

```sh
python3 scripts/probe-vm.py --nsl build/nsl --image "$image" --evidence build/image/evidence/probe.json
python3 scripts/probe-machines.py --nsl build/nsl --vm-image "$image" --machine-image "$machine" \
  --evidence build/image/evidence/machines.json
```

The probes boot VMs in private state directories and remove them afterwards.

## This site

The site lives in `site/`: pages in `site/content/`, configuration in `site/properdocs.yml`. It is built with [ProperDocs ↗](https://properdocs.org) and the [MaterialX ↗](https://jaywhj.github.io/mkdocs-materialx/) theme, and published to GitHub Pages from `main`.

```sh
make site-serve   # preview at http://127.0.0.1:8000/nsl/
make site         # build into site/dist, failing on any warning
```

Both targets install the pinned tools into `build/site-venv` first. When you change how nsl behaves, update the relevant pages in the same pull request.

## Design documents

Decisions, designs, contracts and plans live in [`docs/` ↗](https://github.com/frostyard/nsl/tree/main/docs). Start at the [documentation index ↗](https://github.com/frostyard/nsl/blob/main/docs/README.md).
