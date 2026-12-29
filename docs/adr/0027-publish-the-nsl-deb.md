# 0027 — Publish the nsl CLI as a Debian package

- **Status:** Accepted
- **Date:** 2026-12-29

## Context

Snow and Snowfield ship the VM runtime, and Igloo calls `nsl`, but a new
user has to install the CLI separately through Homebrew. The cask cannot
declare Debian host dependencies. For example, Debian 14 (Forky) moved
`sg` and `newgrp` out of `login` into `util-linux-extra`; a host upgrade
could leave nsl installed but unable to start a VM.

## Decision

Build `frostyard-nsl` with GoReleaser from the same static Linux amd64
binary as the release tarball. Do not package the arm64 binary in APT:
nsl cannot start machines on that architecture. Keep both tarballs and the
[Homebrew cask](0020-homebrew-tap-publication.md) as they are.

The package installs `/usr/bin/nsl`, the license and the third-party
notices. Declare host commands, TLS trust, the user systemd session and
firmware as package dependencies. `login` before Debian's group-tool move
or `util-linux-extra` at or after the move both satisfy `Depends`. One build, with no suite suffix on the package version, serves both Trixie
and Forky; it does not
change host policy, run maintainer scripts, enable units or migrate user
state. Waypipe and the host URL opener are optional. Switching from the
cask is a [per-user handoff](../../site/content/getting-started/install.md#switch-from-homebrew-to-a-system-install).

The existing tag workflow adds the deb to its GitHub release assets and
attests its build provenance. Only a stable version tag requests APT
publication, after attestation, using `APT_PUBLISH_TOKEN` and the
`publish-deb` dispatch, as updex does. The single writer
[`frostyard/apt-publisher`](https://github.com/frostyard/apt-publisher)
must register `frostyard/nsl` for the exact package name and both suites,
with provenance pinned to `release.yml` on `v*` tags. It verifies the deb,
publishes it in both `main` components and checks that it installs before
notifying any registered downstream. This workflow does not build or change
Snow images.

## Consequences

- A tag can publish a GitHub release before APT publication succeeds. Check
  the publisher run and both APT suites before adding the package to an image.
- The same deb installs on stock Trixie and Forky. Stock Trixie's
  `systemd-container` 257 does not ship `systemd-vmspawn`. Snow's Trixie
  image takes its systemd family from Forky. `nsl doctor` and
  the launch path still enforce the systemd 259 minimum at runtime. The deb
  must not force an unrelated systemd suite onto a stock Trixie host.
- Package installation does not supply KVM, vsock, device access or
  unprivileged user namespaces. Users still need a working host session and
  read-write access to both devices. The deb does not change device policy,
  rollback behavior or the machine-state format.

## Alternatives considered

- **Separate Trixie and Forky packages:** there is no linked library ABI to
  vary and the group-tool dependency can name both providers.
- **`Depends: systemd-container (>= 259)`:** stock Trixie's signed package
  indexes cannot satisfy it, so both ordinary APT installation and the APT
  publisher's Trixie install canary would fail. The existing runtime guard
  distinguishes installation from VM support without pulling a newer suite.
- **Run the Homebrew handoff from dpkg:** dpkg does not own user machines or
  know their sessions, state directories and desktop settings. Moving them
  is the user's decision.

## References

- [ADR-0020 — Homebrew tap publication](0020-homebrew-tap-publication.md)
- [Release configuration](../../.goreleaser.yaml) and [tag workflow](../../.github/workflows/release.yml)
- [Install and handoff guide](../../site/content/getting-started/install.md)
- [Frostyard single-writer ADR](https://github.com/frostyard/core/blob/main/docs/adr/0055-publish-debian-packages-through-the-apt-publisher.md)
