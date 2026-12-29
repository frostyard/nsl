---
description: Host requirements, installing from Frostyard APT or Homebrew, verifying a release, building from source, and nsl doctor.
---

# Install nsl

nsl is a single binary that runs as your user. You'll need an x86-64 Linux host with KVM to run the x86-64 VM and [machine images](../concepts/how-it-works.md#terms). Releases also include a `linux_arm64` CLI binary, but it cannot run machines: `create` rejects non-x86-64 hosts. The tested setup is Snow Linux 13 with systemd 261.2, QEMU 10.0.13, virtiofsd 1.13.2 and GNOME Wayland.

## Host requirements

| Requirement                                                                                        | Used for                                              |
| -------------------------------------------------------------------------------------------------- | ----------------------------------------------------- |
| systemd 259 or newer: `systemd-vmspawn`, `systemd-run`, `systemctl` and a user systemd manager     | Running each VM as a user unit                        |
| QEMU (`qemu-system-x86_64`) with KVM                                                               | The VM                                                |
| UEFI firmware without Secure Boot, with a QEMU firmware descriptor (`ovmf`, or Fedora's `edk2-ovmf`) | Booting the VM                                        |
| virtiofsd at `/usr/libexec/virtiofsd`                                                              | Sharing your files and the image cache with the VM    |
| OpenSSH (`ssh`, `ssh-keygen`) and `/usr/lib/systemd/systemd-ssh-proxy`                             | Reaching the VM's agent over vsock                    |
| `sg` or util-linux `newgrp` (on Debian 14, both from `util-linux-extra`), and util-linux `unshare` | Opening the KVM devices through your `kvm` membership |
| `getent` and `id`                                                                             | Checking `kvm` membership in the host account database |
| Membership in `kvm`, with access to `/dev/kvm` and `/dev/vhost-vsock`                              | Hardware virtualization and vsock                     |
| Unprivileged user namespaces                                                                       | Launching the VM without root                         |
| Waypipe (optional)                                                                                 | Wayland windows from machines                         |

Run `nsl doctor` to find out which prerequisites you're missing. nsl doesn't install host packages or change device permissions, groups or sudoers.

## Install from Frostyard APT

Starting with the first stable nsl release that includes the deb, the amd64
`frostyard-nsl` package is available once publication to the
[Frostyard APT repository ↗](https://github.com/frostyard/apt-publisher#install)
finishes for `trixie/main` and `forky/main`. Until then, use Homebrew or a
release tarball. On a writable Debian-based host with the repository
configured for its suite, install the package normally:

```sh
sudo apt install frostyard-nsl
nsl doctor
```

The package installs the host tools, but a VM still needs systemd 259 or
newer, a user systemd session, access to KVM and vsock, and unprivileged user
namespaces. Stock Trixie can install the package but cannot run machines:
its systemd is too old. Snow's Trixie images use a newer systemd from Forky.
On image-based Snow and Snowfield, use the system copy if your image
includes it, and update it through the OS. If you already use the Homebrew
copy, [switch to the system install](#switch-from-homebrew-to-a-system-install)
before removing the cask.

## Install with Homebrew

On Linux with [Homebrew ↗](https://brew.sh/), install the CLI from the
[Frostyard tap ↗](https://github.com/frostyard/homebrew-tap). Add the tap
first, then install the cask:

```sh
brew tap frostyard/tap
brew install --cask frostyard/tap/nsl
nsl doctor
```

The cask installs only the CLI; the host requirements above still apply.
VM and machine images are downloaded and verified when you create a machine.

To update the CLI:

```sh
brew update
brew upgrade --cask frostyard/tap/nsl
```

## Switch from Homebrew to a system install

Once you have the system package installed, run `/usr/bin/nsl doctor` to see
which copy comes first on PATH. Use the full path: the old Homebrew binary
can hide the system copy.

Save your work and close machine shells and windows. In your normal desktop
login (not with `sudo`), run:

```sh
/usr/bin/nsl migrate-to-system
```

Use the same `NSL_HOME` and `XDG_DATA_HOME` you used with Homebrew. If you
use more than one state directory, repeat the command for each. The command
stops the VMs and their helpers. It updates an owned menu entry when
`TryExec` is an absolute path to `nsl` and `Exec` starts with that same path
followed by `run -m NAME --cd`. Edits to the directory, app command or
arguments after `--cd` stay in place; entries that no longer match are skipped.
It keeps your machines, data and settings. Don't start a machine again until
the switch is finished. If it fails, fix the reported problem and rerun it
before removing the cask.

Once the command succeeds for every affected user, remove just the nsl cask:

```sh
brew uninstall --cask frostyard/tap/nsl
```

Open a new terminal if your shell remembers the old path.
Replace any old SSH config block with fresh output from `nsl ssh-config NAME`.
Refresh a skipped menu entry with `nsl app add -m NAME APP` if needed.
If you roll back to a host without `/usr/bin/nsl`, reinstall the Homebrew
cask and refresh the menu entries the same way.

## Download a release

Each release has tarballs for `linux_amd64` and `linux_arm64`, a `checksums.txt`, and GitHub build provenance. The files have the same names in every release, so these steps always fetch the newest one. Use `linux_amd64` on the supported x86-64 hosts, as below.

<div class="steps" markdown>

1. Download the tarball and the checksums from the [latest release ↗](https://github.com/frostyard/nsl/releases/latest):

   ```sh
   base=https://github.com/frostyard/nsl/releases/latest/download
   curl -LO "$base/nsl_linux_amd64.tar.gz" -LO "$base/checksums.txt"
   ```

   To pin a release instead, set `base` to `https://github.com/frostyard/nsl/releases/download/vVERSION`.

2. Check the tarball against the checksums, and its provenance with the GitHub CLI:

   ```sh
   sha256sum --ignore-missing -c checksums.txt
   gh attestation verify nsl_linux_amd64.tar.gz --repo frostyard/nsl
   ```

3. Unpack the binary somewhere on your `PATH`, and check which release you have:

   ```sh
   tar -xzf nsl_linux_amd64.tar.gz nsl
   mkdir -p ~/.local/bin
   install -m 0755 nsl ~/.local/bin/nsl
   nsl version
   ```

</div>

## Build from source

To build it yourself, use Go 1.27.5 or newer.

```sh
git clone https://github.com/frostyard/nsl.git
cd nsl
make build   # writes build/nsl
```

## Check the host

```sh
nsl doctor
```

A passing check looks like this (one line of the full output):

```text
OK kvm group membership
```

For a `MISSING` result, follow [troubleshooting](../reference/limits.md#troubleshooting).

`doctor` prints `OK` or `MISSING` for each tool, for the systemd version and for the UEFI firmware systemd-vmspawn would use. Fedora 44 and Ubuntu 26.04 LTS ship systemd 259; Debian 13 ships 257, which is too old. It checks device access in your current session, looks up your `kvm` membership in the host account database, then tries KVM and vsock access through that group. It also checks user namespaces and the user systemd manager. A missing VM prerequisite makes it exit with an error.

Having firmware installed isn't enough on its own. systemd-vmspawn needs a QEMU firmware descriptor in `/usr/share/qemu/firmware` or `/etc/qemu/firmware`; without one, `doctor` reports the firmware as missing. Waypipe is optional, but you'll need it to display machine windows on the host.

If you aren't a member of `kvm`, doctor and VM launch report the missing membership with a command such as `sudo usermod -aG kvm 'YOUR_USERNAME'` for an administrator to run. They skip the group switch so it cannot ask for a group password. Once membership is added, retry nsl; no new login is needed. Device permissions must still allow the `kvm` group access.

Next, [create your first machine](first-machine.md).

## Uninstall

Run `nsl shutdown` before removing the CLI. If you installed the deb yourself on a writable host, run `sudo apt remove frostyard-nsl`. For Homebrew, run `brew uninstall --cask frostyard/tap/nsl`. For the tarball installation above, remove `~/.local/bin/nsl`; if you installed it elsewhere, remove that binary instead. You can also delete the downloaded tarball, checksums and unpacked copy.

All of these methods leave your machines and state in `NSL_HOME`, along with your separate `nsl.conf` settings. See [where state lives](../guides/storage.md#where-state-lives). To delete machines too, [remove them](../guides/machines.md#remove-a-machine) with nsl before uninstalling.
