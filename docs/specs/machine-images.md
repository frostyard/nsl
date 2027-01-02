# Spec: Machine images

Contract for Frostyard machine images under [ADR-0017](../adr/0017-shared-vm-and-machine-images.md) and [ADR-0009](../adr/0009-distribution-neutral-guest-contract.md): distro root filesystems that run as systemd-nspawn machines in the [nsl VM](vm-image.md). Consumers: the machine image build in `image/machines/`, `scripts/probe-machines.py`, and the agent's `create` operation.

The host and the agent stay distribution-neutral. Everything distro-specific is built into the image, so creation applies only per-machine data and needs no network.

## Interface

### Artifact

A machine image is one root filesystem tree, packaged as `rootfs.tar.zst` in a signed artifact under the [delivery contract](image-delivery.md#artifacts). It is built from the pinned `nspawn/mkosi-definitions` recipes without the disk profile, as mkosi's zstd tar output, plus the nsl machine layer and one family adapter. It contains no kernel, bootloader, initramfs or partition table. Local builds are named `nsl-machine-DISTRIBUTION-RELEASE-x86-64-rN.tar.zst`.

### Catalogue

| Selectors | Family | Adapter |
| --- | --- | --- |
| `debian:trixie`, `debian:13` | `debian` | Native Debian build tools. |
| `debian:testing` | `debian` | A development branch: the image's apt sources name `testing`, so machines follow it past each release. Its os-release has no `VERSION_ID`, so `os_version` is `rolling`. Native Debian build tools. |
| `ubuntu:resolute`, `ubuntu:26.04` | `debian` | The Debian family's packages; Fedora 44 tools tree, which carries the Ubuntu archive keyring. |
| `ubuntu:noble`, `ubuntu:24.04` | `debian` | The Debian family's packages; Fedora 44 tools tree. Its systemd 255 is older than the VM's. |
| `fedora:44` | `rpm` | `shadow-utils`, `tzdata`; Fedora 44 tools tree. |
| `fedora:rawhide` | `rpm` | A development branch. Rawhide moves to the next release's signing key at each branch point, so the build fetches the current key rather than trusting the tools tree's. Fedora 44 tools tree. |
| `centos:10`, `centos-stream:10` | `rpm` | The rpm family's packages, and `libglvnd-gles`: GTK 4 renders through GLES, and CentOS Stream 10's `gtk4` does not require it. It brings Mesa and LLVM, about 60 MB compressed. The recipe adds EPEL, which stays enabled in the machine. Fedora 44 tools tree. |
| `arch:rolling`, `arch:btw` | `arch` | No `/etc/pacman.d/gnupg` in the image: the recipe ships no keyring, and its `pacman-init.service` runs `pacman-key --init` and `--populate` on first boot. Fedora 44 tools tree. |
| `opensuse:tumbleweed`, `opensuse-tumbleweed:rolling` | `suse` | `glibc-locale-base` for `C.UTF-8`; openSUSE Tumbleweed tools tree. |
| `opensuse:16.0`, `opensuse-leap:16.0` | `suse` | The suse family's packages; openSUSE Tumbleweed tools tree. |
| `azurelinux:4.0`, `azure-linux:4.0` | `rpm` | A beta: Microsoft publishes Azure Linux 4.0 only under `packages.microsoft.com/azurelinux/4.0/beta`, which the recipe reads directly, since mkosi expects `prod`. The recipe names `azurelinux-repos`: `azurelinux-repos-dev` also satisfies the release package and points dnf at an unsigned development feed. The rpm family's packages; Fedora 44 tools tree. |

The recipes supply `pam_systemd`, the session bus, the account tools and zone data, except where an adapter names them. Each adapter also names its family's `sudo`, CA certificates, OpenSSH server, DejaVu font, Adwaita cursors and Wayland client libraries.

`debian:13` and `fedora:44` also ship cloud-init, off until the agent writes a seed, as the [provisioning contract](provisioning.md#image-integration) requires, and declare the `provisioning.cloud_init` capability. Their profiles list the selectable keys, and the build adds the cloud-init layer for them.

Other distros and releases join after they pass acceptance ([plan](https://github.com/frostyard/nsl/blob/e617966e80f6534aa6525f016def59ab58c1d864/docs/plans/more-machine-images.md), [Azure Linux](https://github.com/frostyard/nsl/blob/d114663e0667d08fada3bbb698288d51e7e317eb/docs/plans/azure-linux.md), [more releases](https://github.com/frostyard/nsl/blob/e617966e80f6534aa6525f016def59ab58c1d864/docs/plans/more-releases.md)).

### Machine layer

Every image supplies:

- **Accounts:** root locked with no usable password; shadow tools (`useradd`, `groupadd`, `usermod`); `sudo`, reading `/etc/sudoers.d`.
- **Identity:** `/etc/machine-id` absent, empty or `uninitialized`, so each machine gets its own on first boot. No SSH host key or package-keyring private key.
- **Sessions:** a PAM service `/etc/pam.d/nsl` that runs `pam_systemd`. It uses only modules every family ships (`pam_rootok`, `pam_unix`, `pam_keyinit`, `pam_limits`, `pam_env`, `pam_systemd`), so one file serves them all. It gives an nsl command a logind session, `XDG_RUNTIME_DIR` and a user manager. A system D-Bus and a user D-Bus session.
- **Network:** `systemd-networkd`, `systemd-resolved` and every other networkd or resolved unit the image installs masked, sockets included. Machines use the VM's network namespace and its resolver. Masking survives the first boot's presets; the recipes enable both.
- **Nesting:** `run-nsl-proc.mount`, a fully visible procfs at `/run/nsl/proc`, and `/etc/containers/containers.conf.d/50-nsl-nspawn.conf` with `keyring = false` and `default_sysctls = []`.
- **Presets:** a preset for every integration unit. Images apply presets on first boot, and a distro's disable-all preset would otherwise undo an enable.
- **Locale:** a compiled `C.UTF-8`. The agent uses it for a host locale the machine lacks ([agent](agent.md#run)); users install other locales with their distro's packages.
- **Desktop:** zone data, a font, a cursor theme and the Wayland client libraries, for the `gui` capability.
- **Guest commands:** `nsl-path`, and `nsl-open`, a shell script that sends its target to the host's broker with `varlinkctl` (systemd 255 or newer). `nsl-open` turns a relative path into an absolute one and resolves `/mnt/host` aliases first. `nsl-open.desktop` and `/etc/xdg/mimeapps.list` make it the handler for `http` and `https`; the agent sets `BROWSER=nsl-open` while the desktop session lasts.
- **Terminal directory:** `/etc/profile.d/nsl-osc7.sh` reports the shell's directory with OSC 7 at each prompt, as VTE's `vte.sh` does, so the terminal can open new tabs there. It acts only in interactive bash and zsh with `VTE_VERSION` 3405 or newer, and stands aside when `vte.sh` is loaded. `nsl run` forwards only `TERM`, `COLORTERM` and locale variables, so the script acts only when the terminal sets `VTE_VERSION` in the machine's environment. Igloo does, and maps the machine paths it receives back to host paths. The layer ships this script rather than `vte.sh` because CentOS Stream 10 and openSUSE package `vte.sh` only inside the GTK 3 VTE library.
- **Remote editors:** an OpenSSH server binary with no enabled service or socket, for `ssh-config`.
- **Descriptor:** `/usr/lib/nsl/machine.json`.

The layer is applied by a finalize script, which runs after the recipes' post-install scripts, so it overrides them. Files from the layer get mode 0755 or 0644 by their execute bit, whatever the checkout's umask.

### Per-machine data

The agent applies only these at `create` and `import`, in this order, before anything runs in the tree:

1. `/etc/localtime`, a relative link to the host's zone under `/usr/share/zoneinfo`;
2. `/etc/hostname`, the machine name, and `127.0.1.1 NAME` in `/etc/hosts`;
3. the account and its primary group: host username, UID and GID, home `/home/USER`, shell `/bin/bash`. An existing group with that GID is reused; an existing account with that name or UID fails creation;
4. `/etc/sudoers.d/nsl`, mode 0440, giving the account passwordless `sudo`;
5. the VM-side record from which the machine's nspawn settings are generated.

Offline nspawn runs for these steps use `--timezone=off`, `--register=no` and `--resolv-conf=off`, so they change nothing but the account.

### Descriptor

```json
{
  "schema": 1,
  "role": "machine",
  "build_id": "nsl-machine-debian-trixie-x86-64-r10",
  "distribution": "debian",
  "release": "trixie",
  "architecture": "x86-64",
  "family": "debian",
  "revision": 10,
  "machine_protocol": 1,
  "os_id": "debian",
  "os_version": "13",
  "systemd": "257.9",
  "capabilities": {
    "gui": {},
    "nesting": {},
    "provisioning.cloud_init": {
      "interface": 1,
      "cloud_init": "25.1.4",
      "datasource": "nocloud",
      "keys": ["apt", "ca_certs", "package_update", "package_upgrade", "packages", "runcmd", "write_files"]
    }
  },
  "integration_sha256": "…",
  "recipes_revision": "…",
  "mkosi_revision": "…"
}
```

`machine_protocol` versions the machine layer and per-machine data. It MUST equal the VM descriptor's `machine_protocol`; a mismatch is rejected. An image declares the capabilities its profile intends. Publication refuses an image unless the acceptance check of every declared capability passes, and refuses a capability that has no check. The capabilities are:

| Capability | Meaning | Acceptance check |
| --- | --- | --- |
| `gui` | A Wayland client with fonts. | GUI |
| `nesting` | Rootless Podman. | Podman |
| `provisioning.cloud_init` | cloud-init shipped as the [provisioning contract's image integration](provisioning.md#image-integration) requires. `interface` versions that integration and is 1; `cloud_init` is the installed cloud-init version, which the build reads; `datasource` is `nocloud`; `keys` lists the selectable top-level keys the image supports, sorted. | Provisioning |

Only `debian:13` and `fedora:44` declare `provisioning.cloud_init`. Debian supports `apt` and Fedora `yum_repos`, beside the keys both support. The CLI does not use the capability yet ([plan](../plans/cloud-init-provisioning.md)).

## Rules

- The host CLI and the agent MUST NOT call distro package managers or contain per-distro logic. A workaround for one family MUST stay in that family's adapter.
- Creation MUST work offline, from the verified image and the per-machine data alone.
- An image MUST boot to `running` or `degraded` under the VM's nspawn with `PrivateUsers=no`, without failed units, when its systemd is newer than the VM's.
- Images MUST NOT enable networkd or resolved, ship a machine ID, a usable root password, an SSH host key or a private key in any package keyring.
- Distro MAC policy does not apply inside machines; the VM kernel's security modules govern them. Images MUST NOT claim a distro's SELinux or AppArmor behavior.
- Image builds MUST pin their recipe and integration revisions and record package inventories, provenance and acceptance results.

### Acceptance

`scripts/probe-machines.py`, from the experiment's `workloads.py`, runs through the CLI on a fresh machine from each image. An image is accepted only when every check passes.

Workload checks:

| Check | Expected |
| --- | --- |
| System | systemd is PID 1; the system is `running` or `degraded`. |
| Packages | Install and remove Python, jq, Podman, `wayland-info` and a GUI application; `sudo` works. |
| Podman | Rootless build; `--userns=keep-id` volume ownership; HTTPS from a container; a published port reachable from the machine, the VM and a peer machine. |
| Files | `/mnt/host` spaces and Unicode, relative symlinks, executable bits, rename, delete and fsync; an edit seen by a peer machine; host ownership. |
| Ports | A user service's port forwarded to host loopback; the same port in a peer machine fails with `Address already in use`. |
| GUI | `wayland-info` lists `wl_compositor` and `xdg_wm_base`; the command's logind session has type `wayland` and class `background`; a GUI application starts. |
| Translation | The working directory maps by device and inode, including a bind-mount alias; `/usr/share` is refused. |
| Persistence | Packages, home, an enabled system service and a Podman image survive a VM restart. |
| Provisioning | Only for an image that declares `provisioning.cloud_init`, on a machine with no seed: the descriptor's version and keys match the installed cloud-init and its merged configuration; the `cloud-init.disabled` marker is present and `cloud-init status` says `disabled`; no cloud-init unit is active, the generator added none, and cloud-init has no instance state; the masked SSH and hotplug units are masked and inactive; the machine has no SSH host key. |

Azure Linux 4.0 packages no `wayland-info`. On it, the probe lists the compositor's globals with a Python client of the Wayland protocol instead.

Checks that an image does not repeat the [hub image tally](https://github.com/frostyard/nsl/blob/e617966e80f6534aa6525f016def59ab58c1d864/docs/plans/shared-vm-experiment.md#image-source-tally-hubnspawnorg-or-our-own):

| Check | Expected |
| --- | --- |
| Root password | root's shadow entry is locked or has no usable hash. |
| Keyrings | No private key under any package keyring, such as `/etc/pacman.d/gnupg`. |
| Network | networkd and resolved are masked, with every other networkd and resolved unit, sockets included. |
| Machine ID | The image tree has no machine ID value; two machines from one image have different IDs. |
| SSH | No SSH host key in the image tree; no enabled SSH service or socket. |
| Session | `pam_systemd` in `/etc/pam.d/nsl`, `sudo`, a user bus, a font and the nesting mount are present. |
| Hostname | The machine resolves its own hostname without warnings. |
| Time zone | `/etc/localtime` links to the host's zone; installing or updating zone data succeeds. |
| Locale | With `LANG=en_US.UTF-8` and a missing `LC_TIME`, `locale` warns about nothing, the charmap is `UTF-8`, and `LANG` is `en_US.UTF-8` if the image has it or `C.UTF-8`. |

## References

- Rationale: [ADR-0017](../adr/0017-shared-vm-and-machine-images.md), [ADR-0009](../adr/0009-distribution-neutral-guest-contract.md), [ADR-0011](../adr/0011-image-profiles-and-portable-vsock.md).
- Evidence: Phases 2 and 3 and the image tally of the [shared-VM experiment](https://github.com/frostyard/nsl/blob/e617966e80f6534aa6525f016def59ab58c1d864/docs/plans/shared-vm-experiment.md). Implementation: Phase 4 of the [implementation plan](https://github.com/frostyard/nsl/blob/e617966e80f6534aa6525f016def59ab58c1d864/docs/plans/shared-vm-implementation.md).
- Related: [VM image](vm-image.md), [agent](agent.md), [CLI](cli.md), [image build](../../image/README.md).
