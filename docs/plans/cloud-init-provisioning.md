# Plan: Optional cloud-init provisioning

**Status: Phase 0 complete, 2026-11-10. Phase 1 in progress: the image capability and the host check of the input are done; the guest schema check is next.** Deliver reusable machine bootstrap, such as toolchains and dotfiles, without weakening nsl's account, identity or readiness. [ADR-0013](../adr/0013-optional-cloud-init-provisioning.md) records the decision; the [provisioning contract](../specs/provisioning.md) defines flags, states and persistence. Start after Phase 7 of the [shared-VM implementation](https://github.com/frostyard/nsl/blob/e617966e80f6534aa6525f016def59ab58c1d864/docs/plans/shared-vm-implementation.md), when machines, exports and imports work through the CLI.

## Phase 0 — Re-validate cloud-init in machines

- In Debian and Fedora machine images, install cloud-init with only the NoCloud datasource and a seed directory in the machine's tree.
- Show that user modules run after the nsl account exists, and without the machine layer's disabled networkd and resolved.
- Show that a machine with no seed boots with no discovery delay and runs no user module.
- **Done when:** both distros provision packages, files and a command from a seed. The findings are recorded here and the contract is corrected, or the decision is revisited.

**Result, 2026-11-10: complete. The decision stands, and the contract is corrected.**

Local builds only, all discarded: VM image r11 built from `e480414`, and from the same tree Debian 13 r6 and Fedora 44 r5 baselines plus r7 and r6 variants. The variants add only the `cloud-init` package and `datasource_list: [ NoCloud ]` in `/etc/cloud/cloud.cfg.d/`. The first run created 8 machines and the second 6, each in a disposable state directory; the second run's later-seed check reused 2 of its machines. The harness wrote the seed, and the guard file, into each machine's tree after `nsl create` and before the first start, with the agent's offline nspawn. The evidence is private.

| | Debian 13 | Fedora 44 |
| --- | --- | --- |
| cloud-init | 25.1.4 | 26.1 |
| Image growth (zstd) | 26.3 MB | 35.1 MB |
| First start, baseline / marker, no seed | 1.16 s / 1.61 s | 1.83 s / 1.87 s |
| Restart median of 3, baseline / marker, no seed | 0.50 s / 0.49 s | 0.55 s / 0.59 s |
| First start, no marker, no seed | 6.40 s, status `error` | 5.66 s, status `error` |
| First start, seed (`package_update`, 2 packages, 2 files, 1 command) | 7.82 s | 11.98 s |
| cloud-init stages, seed | 6.86 s | 10.94 s |

- **Provisioning works.** On both distros a seed installed `jq` and `tree`, wrote a root file with mode 0644 and a deferred file owned by the account with mode 0600, and ran a command. `cloud-init status` reported `done` with no errors and no `degraded`. A restart ran no once-per-instance work again. A seed added later also ran, after 4 boots without one: cloud-init does not need the seed before the first boot.
- **The account comes first.** The agent creates it offline at `create`, before anything boots. The deferred file resolved the account's owner, and the command recorded `id` of the account. The account's `/etc/passwd` change preceded cloud-init's start by 1.5 s on Debian and 1.6 s on Fedora.
- **networkd and resolved stay masked** and inactive, with and without a seed. With `network: {config: disabled}`, cloud-init writes no network configuration and leaves `/etc/resolv.conf`, `/etc/hostname` and `/etc/hosts` unchanged. No wait-online unit ran.
- **No seed needs a marker.** `ds-identify` enables a single-entry `datasource_list` without looking for the seed. So with `[ NoCloud ]` alone, a machine with no seed ran every stage, reported `error` with 4 failed units on Debian and 2 on Fedora, and started about 5 s later. No user module ran. With `/etc/cloud/cloud-init.disabled`, the generator added no cloud-init unit: no service ran, no instance directory appeared, and no unit failed. Restarts took as long as the baseline's, and the first start was within 0.5 s of it.
- **Defaults conflict with the machine layer.** With the stock configuration and a seed, both distros created their default account with UID 1002 and passwordless `sudo`, wrote DHCP network configuration and generated SSH host keys; Fedora also wrote `PasswordAuthentication no`. Explicit module lists for the selectable keys, `users: []`, `network: {config: disabled}`, `preserve_hostname: true` and `manage_etc_hosts: false` stopped all of it except the SSH units, with no cloud-init warning.
- **SSH units.** `cloud-init-network.service` wants `sshd.service` and `sshd-keygen.service`, so a seed pulls in the units the machine layer disables. Debian's `sshd-keygen.service` generated distribution host keys. Fedora's `sshd.service` started, exited for want of host keys and stayed in its restart loop. Nothing listened on TCP 22, and `ssh-config` worked on both, because nsl's `sshd -i` uses its own keys and options. Debian also enables `cloud-init-hotplugd.socket`, a FIFO in `/run`.
- **Readiness waits for provisioning.** `cloud-init.target` joins the boot transaction, and `start` returns only when the machine's manager reports `running` or `degraded`. With a 20 s command in the seed, `start` returned after 30.0 s on Debian and 34.7 s on Fedora. An ordinary `nsl run` sent 3 s after `start` waited 27.2 s on Debian; on Fedora it failed with `busy` after the agent's 30 s machine lock. Provisioning longer than 60 s would fail `start` itself.

## Phase 1 — Image capability

- Add the `provisioning.cloud_init` capability and its supported key set to the machine descriptor, for images that passed Phase 0.
- Ship cloud-init as the contract's [image integration](../specs/provisioning.md#image-integration) says: off through the marker, the module lists, the guard settings, and the distribution's SSH and hotplug units masked. Show that masking keeps the units from starting.
- Validate bounded `#cloud-config` input against the guest schema and the nsl allowlist before user modules run. Keep the machine usable when validation or provisioning fails.
- **Done when:** the capability appears only on accepted images; conflicting options fail clearly; failed configuration leaves the machine reachable for diagnosis.

**Progress, 2026-11-16: the image capability and the image integration are done (step 1). Input validation (step 2) is in progress: the host check is done, and the guest schema check is next.**

- Debian 13 r9 and Fedora 44 r8 ship cloud-init through the optional `image/machines/cloud-init/` layer, which a profile selects by listing its keys in `profile.json`. `scripts/compose-image.py` writes `/etc/cloud/cloud.cfg.d/99_nsl.cfg` from the keys, and the layer's finalize script masks the 5 SSH and hotplug names and records the version. Their descriptors declare `provisioning.cloud_init`: interface 1, cloud-init 25.1.4 on Debian and 26.1 on Fedora, `nocloud`, and 7 keys each (Debian `apt`, Fedora `yum_repos`). Other images get no cloud-init layer.
- The probe's `cloud_init` check accepts the capability, on the shared machine of each declaring image and on the isolated sample. Publication refuses an image whose declared capability has no passing check, and an unknown capability.

Local builds only, all discarded, at `c572c4e`: VM image r13, the baselines Debian 13 r8 and Fedora 44 r7 from `203a7ac` (the same tree without cloud-init), Debian 13 r9 and Fedora 44 r8, and Arch r8 and Tumbleweed r8 for the memory budget. The evidence is private.

| | Debian 13 | Fedora 44 |
| --- | --- | --- |
| Image growth (zstd) | 26.4 MB | 35.3 MB |
| First start, median of 6, baseline / cloud-init, no seed | 1.99 s / 2.34 s | 2.70 s / 2.47 s |
| Restart, median of 6 medians of 3, baseline / cloud-init | 0.62 s / 0.59 s | 0.78 s / 0.79 s |
| First start minus the time of `systemd-machine-id-commit.service`, median of 6, baseline / cloud-init | 0.74 s / 0.74 s | 0.85 s / 0.90 s |

- **Off without a seed.** In all 15 machines from the cloud-init images (6 per distro in the timing run, and the probe's 3), `cloud-init status` said `disabled`, no cloud-init unit was active or failed, and cloud-init kept no instance state (`/var/lib/cloud/instance`). cloud-init's generator adds `cloud-init.target` under `/run/systemd/generator.early`: in the 12 timing machines that directory did not exist, after the first start and after 3 restarts, and in the 3 probe machines the `cloud-init.target` link there was absent. `systemctl --failed` was empty and the system was `running`.
- **Masks hold.** `ssh.service`, `sshd.service`, `sshd-keygen.service`, `sshd-keygen@.service` and `cloud-init-hotplugd.socket` were `masked` and the 4 concrete units `inactive`, after the first start and after 3 restarts. No SSH host key appeared.
- **Start time.** First-start and restart medians stay within 0.5 s of the baselines. First starts vary: `systemd-machine-id-commit.service` took 0.46 s to 3.0 s on every first boot, in baseline and cloud-init machines alike. An earlier run with 2 samples per image gave Fedora first-start medians of 2.39 s and 3.29 s, baseline and cloud-init; that run did not establish the cause of the difference. `systemd-analyze blame` gives a unit's duration, not its share of `nsl start`, so the row without that unit is an estimate.
- **The machine still works.** `probe-machines.py` passed every check on Debian r9, Fedora r8, Arch and an isolated Debian r9 machine, the new `cloud_init` check included. It ran without `--gui`, and the broker check was skipped, because this host has no Wayland compositor. `nsl run`, the login shell `nsl -m` and `ssh-config` worked in both cloud-init machines, with nothing listening on TCP 22. `measure-machines.py` with Debian r9, Fedora r8, Arch and Tumbleweed: 4 idle machines 844.1 MiB (limit 1,200), an additional machine at p95 1.37 s (limit 2 s).

**Step 2, host check, 2026-11-30.** `internal/provisioning.ValidateCloudConfig` checks a `#cloud-config` file against the rules of the contract's [input](../specs/provisioning.md#input-and-capability): its size, encoding, header, single mapping document, duplicate keys, reserved and selectable keys, the image's declared keys and the shape of each value. Unit tests cover each rule and its edge inputs. No command calls it yet: Phase 2's `--cloud-init` calls it before it changes the machine. Next: the guest's `cloud-init schema` check of the input before user modules run, and a machine that stays usable when that check fails.

## Phase 2 — Creation, seed and archives

- Add `--cloud-init FILE`, a private input copy, its digest and a persistent provisioning ID. The agent writes the seed into the machine's tree at creation and removes the image's `cloud-init.disabled` marker.
- Keep provisioning out of machine readiness, so `start`, `run` and the machine lock do not wait for cloud-init's config and final stages.
- Carry the provisioning ID and input digest in the export manifest; import keeps the seed and cloud-init's markers.
- **Done when:** changing the source file has no effect on a created machine. Machines exported before first boot, after success, after failure and after interruption import with the documented behavior.

## Phase 3 — Status, wait and diagnosis

- Add `provision status`, `provision wait`, `provision logs` and create-with-wait, reporting machine and provisioning state separately.
- Map cloud-init's status and errors to the contract's states, with timestamps and freshness. Keep startup and provisioning timeouts separate.
- **Done when:** scripts can tell success, failure and timeout apart; cached status is labeled; ordinary commands work while packages install.

## Phase 4 — Acceptance

Run on Debian and Fedora, then on each family that advertises the capability:

- fresh provisioning, including a service forwarded to host loopback;
- a restart and an import of a completed machine that do not rerun once-per-instance work;
- malformed input, a failing command, interruption and a wait timeout, each reported accurately without losing state;
- startup time with provisioning omitted, pending and complete.

**Done when:** this matrix passes and published descriptors advertise only tested capabilities.

## Open questions

- How readiness leaves provisioning out (Phase 2): the agent could treat the boot as ready when only cloud-init's jobs remain, or the image could move the config and final stages out of the boot transaction and the agent start them after readiness. The choice also sets what `provision status` reads.

## Later / ideas

- Raw scripts, multipart user data and more modules, after defining their validation.
- Team templates chosen explicitly by the user; never run configuration merely found in a project directory.
- A clone operation with a fresh identity.

## References

- Implements: [ADR-0013](../adr/0013-optional-cloud-init-provisioning.md), [provisioning contract](../specs/provisioning.md).
- Related: [machine images](../specs/machine-images.md), [agent](../specs/agent.md), [shared-VM implementation](https://github.com/frostyard/nsl/blob/e617966e80f6534aa6525f016def59ab58c1d864/docs/plans/shared-vm-implementation.md).
- [NoCloud](https://docs.cloud-init.io/en/latest/reference/datasources/nocloud.html), [module reference](https://cloudinit.readthedocs.io/en/latest/reference/modules.html), [cloud-init status](https://cloudinit.readthedocs.io/en/24.1/howto/status.html).
