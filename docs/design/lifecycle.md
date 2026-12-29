# Machine lifecycle and host integration

Living document for the design that [ADR-0016](../adr/0016-wsl-style-machines.md) and [ADR-0017](../adr/0017-shared-vm-and-machine-images.md) set. Contract: the [CLI spec](../specs/cli.md). Everything below is live. The [implementation plan](https://github.com/frostyard/nsl/blob/e617966e80f6534aa6525f016def59ab58c1d864/docs/plans/shared-vm-implementation.md), now in git history, records how each part was built and proved.

## Overview

nsl runs one VM per state directory, the shared VM, and one more for each isolated machine. Each VM boots the [nsl VM image](../specs/vm-image.md) through systemd-vmspawn and QEMU under a systemd user unit. Machines are systemd-nspawn containers on the VM's data disk, created from signed [machine images](../specs/machine-images.md). SSH over vsock reaches the [agent](../specs/agent.md), which runs commands in machines and manages them. A forwarder per VM carries machine ports to host loopback, and a Waypipe session per machine carries its windows.

```mermaid
flowchart LR
    CLI[nsl CLI] --> Unit[VM user unit]
    Unit --> VM[vmspawn + QEMU/KVM]
    VMImage[Signed VM image] --> Root[Replaceable root]
    Root --> VM
    Data[Data disk: machines + state] --> VM
    Cache[Verified image cache] -->|read-only virtiofs| VM
    Home[Home, /run/media/USER, /mnt] -->|virtiofs /mnt/host| VM
    CLI -->|vsock SSH| Agent[nsl agent]
    Agent --> Machines[nspawn machines]
    VM --> Ports[Loopback forwarding]
    Machines --> Waypipe[Waypipe per machine]
    Waypipe --> Desktop[Host Wayland desktop]
```

## State and ownership

`NSL_HOME` defaults to `$XDG_DATA_HOME/nsl` or `~/.local/share/nsl`. Settings live apart from state, in [`nsl.conf`](../specs/cli.md#configuration).

| Path | Content |
| --- | --- |
| `vm/` | The shared VM: its record, root, data disk, SSH keypair, pinned host key, SSH configuration and boot credential. |
| `isolated/NAME/` | The same for isolated machine NAME's VM. |
| `machines/NAME.json` | A machine record: ID, trust tier, account, image build and digest. |
| `default` | The default machine's name, when there is one. |
| `removing/NAME` | A machine whose removal is in progress; the name stays reserved. |
| `images/`, `delivery/` | The verified image cache and authenticated catalogue history. |

A VM record holds the VM's ID, owner, UID and GID, the image build its root came from and any pending image, the memory and CPUs in effect, and the data disk's committed and pending capacity. Runtime sockets live under `/run/user/UID/nsl/ID`, so long state paths do not lengthen socket names.

Ownership, file type and permissions are checked before any change. The VM ID yields its unit names and a stable vsock CID, and creation avoids CIDs used by other VMs in the same state directory. Launch refuses a CID that already answers. Unit descriptions must name the ID before nsl controls a unit.

A manager lock serializes image import, name allocation and the default. Per-VM and per-machine locks serialize lifecycle changes, and commands release them after readiness so sessions run concurrently. A call that waited for a lock reloads the record and rejects a changed ID. Atomic writes separate prepared state from interrupted preparation. nsl never adopts or replaces an existing name, image, disk or archive.

## The VM

The root is a raw copy of a cached, verified VM image, extended to 16 GiB. The copy shares the image's extents where the filesystem can (btrfs, XFS); elsewhere it writes only the image's data, leaving its holes and zero blocks as holes. It holds no user state. For a VM that does not already run the selected image, `nsl update` records a pending image, and its next start discards the root and copies a new one from that image; for a VM that already runs it, no image is pending. The data disk is a separate sparse raw file whose btrfs filesystem holds the machines and a state subvolume. Both disks are raw because systemd 259's vmspawn attaches no other format ([ADR-0005](../adr/0005-vmspawn-and-nspawn-images.md)). That subvolume keeps the VM's binding, SSH host keys and machine records, so a new root keeps the pinned host key and every machine.

vmspawn passes the `nsl.vm` credential: the VM ID, role, host UID and GID, public key, autostart setting, shares and aliases. On first boot the VM formats a blank data disk and records the binding. On later boots it rejects a credential that differs, and it grows the data filesystem to the disk before readiness.

Resources come from the configuration when the VM starts, and the record keeps what is in effect. When the file differs, `config` and `list` report a pending restart.

## Launch and readiness

Doctor and launch first try read-write opens of `/dev/kvm` and `/dev/vhost-vsock`. The launch unit opens the devices itself: the user manager can have different groups from the shell, and seat access can change after preflight. If an open fails, `getent group kvm` resolves the group's GID through NSS and `id -G -- USER` returns the account's current group IDs. This works in static release builds and recognizes membership added since login ([ADR-0005](../adr/0005-vmspawn-and-nspawn-images.md)). Neither doctor nor launch invokes `sg` or `newgrp` unless membership is confirmed. Doctor probes by opening both devices again under that group. The launch unit restores the account's primary group only on the group path. Both launch paths enter an unprivileged user namespace that maps the user's UID and GID to themselves, verify the devices and pass them to vmspawn as named file descriptors. Capabilities stay scoped to that namespace. Because the namespace keeps the user's UID, vmspawn runs in the user's service manager without `--user`, which systemd 259 lacks. nsl changes no host permissions, groups, packages or sudoers.

The unit `nsl-UID-vm-ID.service` runs vmspawn with the root, the data disk as an extra drive, the virtiofs shares, the read-only image cache and the credential. A newly launched VM gets up to 90 seconds to become ready. Readiness is the agent's `identity` answer over authenticated vsock SSH. The host checks it for the VM's ID, UID, GID and role, and for the image descriptor's protocols and architecture, even when the unit was already running. Failures keep the disks and point to `logs` and `recover`. Forwarding starts only after readiness.

The shared VM starts on first use. At boot it starts every machine unless `autostart` is false, or unless it was started only to create, import, export or remove a machine. It stops itself when no machine is running, and `shutdown` stops it at once. A stop asks the VM to power off, waits up to 30 seconds, then stops the owned unit.

The VM's idle monitor makes both idle decisions, so the host runs no background process. It stops a running machine after `idle_timeout` without `nsl-run-*` sessions, Waypipe clients or a `start`, `run` or `ssh` request. It powers the VM off 60 seconds after the last machine stopped and the last agent request ended. Every agent request holds a shared lock that the monitor takes exclusively, and keeps, before powering off. A command that arrives then sees the VM stop, and its readiness loop starts it again.

`recover` stops the owned runtime, completes pending growth, checks the data disk's ownership, type and capacity without repairing it, and starts the VM again from a fresh root, since the root holds nothing that must survive. It keeps keys, pinned host keys and machines. It cannot rebuild deleted keys or repair a corrupt filesystem, and it is not a backup.

## Machines

`create` verifies a cached machine image and allocates a machine ID and record under the manager lock. The agent then imports the root filesystem from the read-only cache into a staging subvolume and applies per-machine data:

- the host time-zone link, before anything runs in the tree;
- hostname and hosts entry;
- the account, with the host username, UID and primary GID;
- the `sudo` rule;
- the VM-side record from which nspawn settings are generated.

It publishes the subvolume under the machine's name only after every step succeeds. The agent deletes its staging subvolume on failure. The host releases the name only after cleanup is confirmed. If the create/import response or cleanup request fails, the host keeps the incomplete record and original ID; `remove NAME --yes` retries cleanup. The first machine becomes the default.

Machines run with `PrivateUsers=no` in the VM's network namespace with its resolver and, in the shared VM, bind `/mnt/host`. Machine root is effectively VM root, so machines are not isolated from one another. `start` waits for the machine's manager to report `running` or `degraded`. The agent serializes lifecycle operations on each machine with a lock in `/run/nsl`, so a `start` waits for an idle stop or an export to finish.

An isolated machine gets its own VM, created with it in `isolated/NAME/` from the VM image selected for the shared VM. It has the `isolated` role and the machine's name and ID in its credential and binding, no shares, no display session and `[isolated]` resources, and the agent refuses any other machine in it. Its forwarder carries its ports to host loopback like the shared VM's. Commands reach it like any machine; VM-wide commands (`update`, `shutdown`, `list`, `ports`, `logs`) cover it, and `recover NAME` and `resize NAME` address it. `remove` stops the VM and deletes its directory, renaming it first so an interrupted removal resumes.

## Commands and files

The host translates the working directory by the device and inode of its ancestors against the shared trees, including bind-mount aliases. A shell falls back to the guest home; `run` fails instead. The agent runs argv as a transient unit in the machine through systemd's D-Bus API: literally, with a PAM session through the image's `nsl` service, and with separate or PTY streams. Signal deaths return 128+N.

Machines that are not isolated see the user's home, `/run/media/USER` and `/mnt` at `/mnt/host`, read-write through virtiofs, with relative symlinks for top-level aliases such as `/mnt/host/home → var/home`. virtiofsd runs as the host user, so guest root cannot exceed the host user's permissions. Unix sockets do not connect across the share. Host edits produce no inotify events in machines, so watched builds belong in the guest home. Edits between machines do produce events, because they share a kernel.

## Storage

`remove --yes` requires a stopped machine and the manager and machine locks. It renames the record into `removing/NAME`, and the agent deletes the subvolume and VM-side record. The host record goes last, so a repeated command resumes.

`resize --disk` grows a stopped VM's data disk. It records the target before extending the disk file, then syncs and verifies the disk and commits the new capacity. `recover` or a repeated resize completes interrupted growth. The VM grows the filesystem at its next boot, and shrinking is unsupported. See [ADR-0008](../adr/0008-offline-storage-management.md).

## Export and import

[ADR-0006](../adr/0006-stopped-vm-backups.md) defines machine archives. `export` locks a stopped machine, and the agent streams its root filesystem as a zstd tar with numeric owners, xattrs and ACLs, validating the stream as import will. The host writes it into a private file beside the destination, after space reserved for the manifest, and hashes it on the way. It then fills in the manifest and both tar headers, and publishes the archive with a hard link that refuses an existing path.

`import` reads the manifest and checks the root filesystem's checksum and the archive's end in place, before starting the VM. It then streams the root filesystem to the agent, which verifies the digest again as it stores the stream, validates every entry, extracts into a staging subvolume, checks the account and the machine descriptor, applies per-machine data for the new name, and publishes. The trust tier comes from the import flags.

## Networking

vmspawn's user-mode networking supplies outbound access. A forwarder unit per VM, bound to the VM's unit, asks the agent for the machines' TCP listeners once per second. The agent reads the VM's socket tables and attributes each listening socket to a machine through its process's control group. The forwarder keeps its own SSH connection and binds each port 1024–65535, except 5353 and 5355, on host `127.0.0.1`: to VM `127.0.0.1` for IPv4 and wildcard listeners, and to `[::1]` for listeners only on `::1`, such as a dev server bound to `localhost`. It writes its state to `vm/ports.json`, which `ports` reads. A failed bind is reported and retried, and never displaces an existing listener. Machines share the VM's namespace, so one port serves one machine at a time, as in WSL.

## Desktop and host actions

Each machine that is not isolated gets one persistent desktop session when a command starts it from a Wayland session. A user unit per machine runs `nsl _desktop NAME`: the host's `waypipe client`, the machine's broker, and one SSH session to the agent's `display` operation that forwards both sockets into the VM. In the VM, `waypipe server` serves `/run/nsl/desktop/NAME/wayland-0`, and that directory is bound into the machine at `/run/nsl/desktop`. Agent sessions receive `WAYLAND_DISPLAY`, `BROWSER=nsl-open` and `XDG_SESSION_TYPE=wayland`, so Chromium, Electron and Qt applications choose Wayland too; machines have no X server. The session outlives a stopped machine and ends with the VM; a restarted machine gets the directory bound again.

`nsl-open` in the machine sends its target to the broker over Varlink with `varlinkctl`. The broker accepts only `http`/`https` URLs and `/mnt/host` paths whose host paths, symlinks resolved, lie in shared trees, and runs the host's `xdg-open`. A machine can already write the user's files, so opening them adds no authority. The checks keep a machine from naming host files outside the shares, but they are not a boundary: a machine that can write a shared tree can swap a checked directory for a symlink before the handler opens it.

`ssh-config` prints an alias whose proxy command runs `sshd -i` in the machine through the agent, with a key generated for that machine and the machine's own host key. Remote editors therefore reach the machine account with nothing listening on the network, and their sessions count as nsl command sessions for idle stop.

## Images

`images`, `pull`, `create --distro` and `update` follow the [signed delivery contract](../specs/image-delivery.md). The CLI verifies the catalogue and each descriptor against the embedded Sigstore root and the exact Frostyard workflow identity. It downloads by immutable digest, validates resumed bytes, and bounds decompression before publishing into the cache. Offline use requires fresh metadata and a complete verified cache.

## Requirements that must not regress

Each item was found by a failing check in the shared-VM experiment and carried through the implementation. The specs hold the exact rules; this list says where a change must not go back.

| Requirement | Where |
| --- | --- |
| Blank-disk formatting only; refuse any existing signature | [VM image](../specs/vm-image.md) |
| Machine images apply presets on first boot; integration units ship presets | [Machine images](../specs/machine-images.md) |
| Nesting: a fully visible procfs, `keyring = false`, `default_sysctls = []` | [Machine images](../specs/machine-images.md) |
| No enabled networkd or resolved; bind the VM's resolver | [Machine images](../specs/machine-images.md), [VM image](../specs/vm-image.md) |
| Link the host zone before anything runs in a tree; `Timezone=off`, including offline nspawn runs | [Machine images](../specs/machine-images.md#per-machine-data), [VM image](../specs/vm-image.md) |
| One `nsl` PAM service; no per-distro PAM mapping in the CLI | [Machine images](../specs/machine-images.md), [agent](../specs/agent.md) |
| Literal argv, 128+N signal status, PTY without title or color escapes | [Agent](../specs/agent.md) |
| Directory translation by device and inode, plus `/mnt/host` aliases | [CLI](../specs/cli.md) |
| Waypipe `--display` socket bound into the running machine | [Desktop and host actions](#desktop-and-host-actions) |
| Creation cleans up after failure | [CLI](../specs/cli.md) |
| Four idle machines at or below 1,200 MiB; an additional machine at p95 ≤ 2 s (`scripts/measure-machines.py`) | [Image publication](image-publication.md) |

## References

- Rationale: [ADR-0016](../adr/0016-wsl-style-machines.md), [ADR-0017](../adr/0017-shared-vm-and-machine-images.md), [ADR-0005](../adr/0005-vmspawn-and-nspawn-images.md), [ADR-0006](../adr/0006-stopped-vm-backups.md), [ADR-0008](../adr/0008-offline-storage-management.md).
- Contracts: [CLI](../specs/cli.md), [agent](../specs/agent.md), [VM image](../specs/vm-image.md), [machine images](../specs/machine-images.md), [image delivery](../specs/image-delivery.md).
- Evidence: [shared-VM experiment](https://github.com/frostyard/nsl/blob/e617966e80f6534aa6525f016def59ab58c1d864/docs/plans/shared-vm-experiment.md).
