# Spec: nsl agent protocol

Contract between the host CLI and the nsl agent, which runs in every nsl VM and acts on its machines under [ADR-0017](../adr/0017-shared-vm-and-machine-images.md). Both ends are built from this repository. The protocol version detects a host and VM built from different sources; a mismatch is rejected, never negotiated.

Callers: the [CLI](cli.md). Host: the [VM image](vm-image.md). Targets: [machine images](machine-images.md).

## Interface

### Transport

- The host reaches the VM over vsock SSH ([ADR-0011](../adr/0011-image-profiles-and-portable-vsock.md)) as VM `root`, with that VM's client key and pinned host key.
- The VM's sshd forces `/usr/lib/nsl/nsl-agent` for every session of that key and permits no password or interactive login. The key allows local TCP forwarding to VM loopback (`permitopen="127.0.0.1:*"` and `permitopen="[::1]:*"`) and remote Unix-socket forwarding, which the host places under `/run/nsl/` for a machine's desktop session. sshd grants a remote Unix-socket forward only when `AllowTcpForwarding` permits remote forwarding too. It allows no X11 or agent forwarding. The key is VM root in any case; the limits keep mistakes narrow rather than draw a trust boundary.
- The host sends exactly one request per SSH session as the session's command string. The agent reads it from `SSH_ORIGINAL_COMMAND`.
- The session's stdin, stdout and stderr belong to the operation: a command's streams for `run`, JSON results for the others. The SSH exit status is the result.

### Request

A request is the standard padded base64 encoding of one UTF-8 JSON object of at most 64 KiB. Duplicate keys, unknown fields, missing required fields and trailing data are rejected.

| Field | Type | Operations | Meaning |
| --- | --- | --- | --- |
| `protocol` | integer | all | Agent protocol version. MUST equal the agent's, which is `1`. |
| `op` | string | all | One of the operations below. |
| `machine` | string | machine operations | Machine name, as in the [CLI](cli.md#interface). |
| `id` | string | machine operations | The machine's 32 lowercase hex ID recorded by the host. |
| `argv` | array of strings | `run`, `vm` | At least one argument; no NUL bytes. Passed literally. |
| `directory` | string | `run` | Absolute path in the machine, or empty for the user's home (`/root` with `root`). |
| `root` | boolean | `run` | Run as machine root instead of the machine account. |
| `tty` | boolean | `run` | Run on a PTY. Requires a terminal on the session's stdin. |
| `env` | object | `run` | Environment from the host. Names are `TERM`, `COLORTERM`, `LANG`, `LANGUAGE` or `LC_` followed by capital letters; values are at most 256 bytes without NUL or newline. Any other name is rejected. |
| `idle_timeout` | integer | `start`, `run`, `ssh` | Minutes, 0–1440, from the [configuration](cli.md#configuration). The VM's idle monitor uses the latest value it receives. |
| `account` | object | `create`, `import` | `user`, `group`, `uid`, `gid` of the host user, as in [account rules](cli.md#account-and-execution). |
| `image` | object | `create` | `path` under the read-only image share, `digest` and `size` of the compressed root filesystem, and `build_id`. An empty `build_id` accepts the image's own; otherwise the descriptor must match it. |
| `rootfs` | object | `import` | `digest` and `size` of the compressed root filesystem on stdin, and the `build_id` its descriptor must carry, from the archive's [manifest](cli.md#export-and-import). |
| `public_key` | string | `ssh` | The machine's `ssh-ed25519` client key from the host, one line. |
| `time_zone` | string | `create`, `import` | The host's IANA zone name, or `Etc/UTC`. |

Example `run` request, before base64 encoding:

```json
{"protocol": 1, "op": "run", "machine": "debian", "id": "4f0c6a1e9b2d4c7f8e3a5b6c7d8e9f01",
 "argv": ["printf", "%s\\n", "$HOME", "with space"], "directory": "/mnt/host/var/home/bjk/projects",
 "root": false, "tty": false, "env": {"TERM": "xterm-256color", "LANG": "en_US.UTF-8"}, "idle_timeout": 15}
```

### Operations

| Operation | Input | Output on success |
| --- | --- | --- |
| `identity` | none | JSON: `protocol`, `vm` (the binding: `version`, `id`, `role`, `uid`, `gid`, and `machine` in an isolated VM) and `image`, the VM descriptor from [`/usr/lib/nsl/image.json`](vm-image.md#descriptor). Readiness uses this. |
| `vm` | `argv` | Runs argv as VM root, with the session's streams and the same exit mapping as `run`, for diagnostics, `shutdown` and acceptance probes. |
| `machines` | none | JSON array: `machine`, `id`, `state` (`running`, `starting`, `stopping` or `stopped`), `sessions`, `build_id`. |
| `start` | `machine`, `id`, `idle_timeout` | Rewrites the machine's nspawn settings, starts it if needed and waits up to 60 s for its manager to report `running` or `degraded`. JSON: `state`, `seconds`. |
| `stop` | `machine`, `id` | Powers the machine off, waiting up to 30 s before terminating it. |
| `run` | see below | The command's streams and exit status. |
| `create` | `machine`, `id`, `account`, `image`, `time_zone` | Imports the image into a new subvolume and applies per-machine data. JSON: `build_id`, from the image's descriptor. |
| `export` | `machine`, `id` | The stopped machine's root filesystem on stdout as a zstd tar with numeric owners, modes, xattrs and ACLs. The agent validates the stream as `import` would while writing it, and fails if it would be refused. |
| `import` | `machine`, `id`, `account`, `rootfs`, `time_zone`; the root filesystem on stdin | Verifies the stream's digest and size, validates and extracts it into a new subvolume, requires the account with its UID and GID, then applies per-machine data. JSON: `build_id`. |
| `remove` | `machine`, `id` | Deletes a stopped machine's subvolume, settings and record. Resumable. |
| `listeners` | none | JSON array of the TCP sockets listening in the VM's network namespace that belong to a machine: `port` (1024–65535, except 5353 and 5355), `address` (`127.0.0.1`, `0.0.0.0`, `::1` or `::`) and `machine`. The port forwarder polls it. |
| `display` | `machine`, `id` | Serves the machine's [desktop session](#display) until the SSH session ends. Writes `ready` and a newline once the machine can use it. |
| `ssh` | `machine`, `id`, `public_key`, `idle_timeout` | Runs `sshd -i` in the running machine on the session's streams, for [`ssh-config`](cli.md#desktop-and-host-actions). Exit status as for `run`. |

`identity`, `machines`, `listeners` and `display` observe or serve the VM and are passive: they do not count as activity for the idle monitor.

### `run`

The agent starts a transient service named `nsl-run-` followed by 32 random hex digits and `.service` in the machine's service manager, reached as VM root through D-Bus. Machines run with `PrivateUsers=no`, so VM root is machine root.

- **Argv:** `ExecStartEx` with the `no-env-expand` flag, so `$VAR`, `${VAR}`, `$$` and `%` reach the program literally. A command name without a slash is found through `ExecSearchPath`: `~/.local/bin`, `/usr/local/sbin`, `/usr/local/bin`, `/usr/sbin`, `/usr/bin`, `/sbin` and `/bin`, which also becomes the command's `PATH`.
- **Identity:** `User=` is the machine account, or root with `root`. Account sessions use `PAMName=nsl`, the image's [`nsl` PAM service](machine-images.md#machine-layer), which supplies a logind session, `XDG_RUNTIME_DIR` and the user manager. Root commands have no PAM session.
- **Directory and environment:** `WorkingDirectory=` is the requested directory; a missing directory fails the command without running it. `Environment=` holds the allowlisted `env`, except locale variables naming a locale the machine lacks: such a `LANG` becomes `C.UTF-8`, which every machine image has, and such an `LC_*` variable is dropped so that `LANG` applies. glibc would otherwise fall back to the ASCII `C` locale and programs would warn. A locale is present when `/usr/lib/locale/NAME/LC_CTYPE` exists or the name table of `/usr/lib/locale/locale-archive` lists it, under its own name or with its codeset normalized as glibc does (`en_US.UTF-8` is `en_US.utf8`); the agent reads the tree through the machine's root and never loads the archive's locale data. When the machine's desktop session is live, the agent adds `WAYLAND_DISPLAY=/run/nsl/desktop/wayland-0`, `BROWSER=nsl-open`, `XDG_SESSION_TYPE=wayland` and `XDG_SESSION_CLASS=background`. Chromium, Electron and Qt choose Wayland by the session type; pam_systemd registers the session with both, so logind keeps the `background` class a session without a display gets.
- **Streams without a PTY:** the agent passes its own stdin, stdout and stderr to the unit as file descriptors. It copies no bytes, so binary data and separate streams survive.
- **PTY:** the agent opens a PTY in the machine through machined's `OpenMachinePTY` and runs the unit on it. It copies bytes between its stdio and the PTY unchanged. It adds no terminal-title or color sequences; OSC 3008 context sequences from the machine pass. The PTY takes the session terminal's size at start and follows its changes. Ctrl-C reaches the command through the PTY's line discipline.
- **Lifetime:** the unit has `RemainAfterExit=yes`, so its result stays readable until the agent collects it by stopping and resetting the unit. If the SSH session ends first, the agent stops the unit, delivering SIGTERM and SIGHUP and then SIGKILL after 10 s. Commands see SIGPIPE as they would in a shell (`IgnoreSIGPIPE=no`).
- **Exit status:** read from `ExecMainCode` and `ExecMainStatus` once the unit is inactive, failed or exited and has no pending job. A unit whose start job is still queued is inactive too, and systemd answers D-Bus calls before it runs queued jobs.

| Outcome | Exit status |
| --- | --- |
| The command exited with status N | N |
| The command was killed by signal N, with or without a core dump | 128 + N |
| systemd could not start the command, for example `200/CHDIR`, `203/EXEC`, `217/USER` or `224/PAM` | systemd's status, and the agent SHOULD name the step on stderr |
| The agent refused or failed before starting the command, or the unit ended without running it (`ExecMainCode` 0) | 255, with an error line on stderr |

A running `nsl-run-*` unit whose command has not exited is an nsl command session for idle accounting.

### `ssh`

The agent writes the request's key to `/etc/ssh/nsl/authorized_keys` in the machine, and creates the machine's own host key, `/etc/ssh/nsl/ssh_host_ed25519_key`, when it is missing. It then starts `sshd -i` as a `run` unit as root, without a PTY, with `RuntimeDirectory=sshd`. The options pin that host key and key file, allow only the machine account, and refuse passwords, keyboard-interactive logins and root. sshd authenticates the host's client and then serves it as the machine account, with the machine's PAM stack. Nothing listens on the network.

### `display`

A machine's desktop session joins the host's Waypipe client and broker to the machine through the VM. The host holds one SSH session per machine, running this operation, with two remote Unix-socket forwards:

| VM path | Host end |
| --- | --- |
| `/run/nsl/waypipe-NAME.sock` | The host's `waypipe client` socket for the machine |
| `/run/nsl/desktop/NAME/open.sock` | The host's broker socket for the machine |

`start` creates `/run/nsl/desktop/NAME` in a shared VM, before any session. The operation then:

1. waits up to 10 s for both sockets;
2. runs `waypipe --no-gpu --socket /run/nsl/waypipe-NAME.sock --display /run/nsl/desktop/NAME/wayland-0 server -- sleep infinity` as VM root;
3. gives `wayland-0` and `open.sock` to the machine account with mode 0600;
4. binds `/run/nsl/desktop/NAME` into the running machine at `/run/nsl/desktop`, unless it is bound already. `start` binds it too whenever the machine starts;
5. writes `ready`.

The machine therefore sees `/run/nsl/desktop/wayland-0` and `/run/nsl/desktop/open.sock` while the session lasts. The operation ends when its stdin reaches end of file or the Waypipe server exits; it stops the server and removes both machine-visible sockets. It is refused in an isolated VM.

### Errors

An agent error writes one line to stderr, `nsl-agent: CODE: message`, and exits 255. For `run`, 255 can also be the command's own status; the host relies on the message, not the status, to tell them apart.

| Code | Meaning |
| --- | --- |
| `bad-request` | Framing, JSON, a field or a value is invalid. |
| `protocol` | The request's protocol differs from the agent's. |
| `unknown-machine` | No machine with that name exists in this VM. |
| `machine-id` | The machine exists, but its recorded ID differs from the request's. |
| `not-running` | `run` targets a stopped machine; the host starts it first. |
| `busy` | Another lifecycle operation holds the machine, or `remove` or `export` found it running. |
| `refused` | The VM's role forbids the request, such as a second machine in an isolated VM. |
| `failed` | The operation failed; the message explains. |

## Rules

- The agent MUST reject a request before acting on it if any field fails validation. Names MUST match the CLI's machine-name rule, IDs MUST be 32 lowercase hex digits, account names MUST match the CLI's `--user` rule, and the UID and GID MUST be from 1 to 2147483646 and not 65534.
- Every machine operation MUST compare the request's `id` with the VM's record for that machine, and fail with `machine-id` on a mismatch.
- The agent MUST enforce the VM's trust tier from its boot identity:
  - A `shared` VM hosts any number of machines, each with `Bind=/mnt/host`.
  - An `isolated` VM hosts only the machine named in its identity, with no `/mnt/host` binding, display session or broker.
- Lifecycle operations on one machine (`start`, `stop`, `create`, `import`, `export` and `remove`) MUST serialize in the VM. One waits up to 30 s for another, then fails with `busy`. `run` MAY proceed concurrently with other sessions.
- Every request other than a passive one MUST hold the VM's request lock, shared, for its lifetime, and mark the time it arrived. `start`, `run` and `ssh` MUST also mark the machine's latest activity. The [idle monitor](vm-image.md#machines) reads both.
- `listeners` MUST attribute each socket to a machine through the owning process's control group, `systemd-nspawn@NAME.service`, and MUST NOT report sockets of the VM's own services.
- `create` and `import` MUST build the machine in a staging subvolume and publish it under its name only after every step succeeds. On failure they MUST delete the staging subvolume, even if the SSH session ended, and leave the name free.
- `create` and `import` MUST verify the compressed digest and size while reading the root filesystem. They MUST refuse entries with absolute or `..` paths, links leaving the tree, entries below a symlink, duplicates, unsupported types and trailing data. Device nodes and OCI whiteouts (entries whose own name, the last element of the path, starts with `.wh.`) are refused in machine images and accepted in archives. Parent names are not checked: an image entry below a `.wh.*` directory that the image does not list is accepted, and extraction creates the directory. In an archive, an entry with such a name is an ordinary entry: it MUST be kept like any other and MUST NOT delete or hide anything. They MUST preserve numeric owners, modes, xattrs (including file capabilities) and ACLs.
- The agent MUST NOT run commands through a shell, `machinectl shell` or `nsenter`.
- `display` MUST NOT expose the Waypipe transport socket or any VM path other than `/run/nsl/desktop/NAME` to the machine.
- The agent MUST NOT change `/mnt/host` content or host files except as the command it runs directs.

## Implementation

The agent is written in Go (`cmd/nsl-agent`) and uses a pinned `github.com/godbus/dbus/v5` for systemd and machined. It reaches a machine's service manager through the machine's system bus, at the leader's `/run/dbus/system_bus_socket`, as root. The manager's private socket refuses peers from another PID namespace. It reaches machined through the VM's system bus. It is statically linked and installed in the VM image, and it shares the request types and their validation with the CLI through `internal/protocol`. The same binary provides the VM's boot services: `nsl-agent storage`, `setup` and `boot`. A Python agent using `jeepney` was the alternative. Go avoids a second implementation of the framing and validation, and avoids interpreter startup on every command.

## Test cases

Phase 6 turns these into the agent's acceptance matrix, run through the CLI on every machine image. Protocol decoding and validation also have unit tests on both ends.

| Case | Expected |
| --- | --- |
| `printf '%s\0'` with `plain`, `with space`, `single'quote`, `double"quote`, `$HOME`, `${HOME}`, `$$`, `%h`, `%%`, `*`, an empty string, `new\nline`, `tab\there`, `ünïcødé`, `--flag`, `;`, `\|`, `&&`, `\backslash` | Output is the same arguments, NUL-separated, byte for byte. |
| `sh -c 'exit 42'` | 42 |
| `sh -c 'kill -TERM $$'`, and the same with `-INT`, `-HUP`, `-PIPE`, `-KILL`, `-SEGV` | 143, 130, 129, 141, 137, 139 |
| `sh -c 'printf out; printf err >&2'` | stdout is `out`; stderr is `err`. |
| `cat` with 1 MiB of random bytes followed by `\0\r\n\x03\x04` repeated 64 times | Output identical to input. |
| Identity script as the account, in a `/mnt/host` directory | UID, GID, user, hostname = machine name, `HOME=/home/USER`, working directory, and `/mnt/host` owner = host UID:GID. |
| Session probe | `XDG_RUNTIME_DIR=/run/user/UID`; `systemctl --user is-system-running` is `running` or `degraded`. |
| `tty` with `test -t 0 && test -t 1 && tty` | `/dev/pts/N`, with no escape sequences other than OSC 3008. |
| `sleep 30` on a PTY, then Ctrl-C from a host terminal | Exits within 3 s. |
| `run` with `LANG=en_US.UTF-8` and `LC_TIME=xx_XX.UTF-8` in a machine without either | `LANG=C.UTF-8`, no `LC_TIME`, a `UTF-8` charmap and no locale warnings. |
| `run` on a stopped machine | `not-running`; nothing runs. |
| A wrong `id`, a wrong `protocol`, an unknown field, a duplicate key, `env` with `PATH`, a relative `directory`, NUL in argv, empty argv | 255 with the matching error code; nothing runs. |
| `root: true` with `id -u` | `0`, with no PAM session. |
| `listeners` with servers on `0.0.0.0`, `::1`, `10.0.2.15` and port 80 in machines, and one in the VM | The first two, each with its machine; nothing else. |
| `display` while the host forwards both sockets | The machine sees `/run/nsl/desktop/wayland-0` and `open.sock`, owned by the account; `run` sessions get `WAYLAND_DISPLAY` and `BROWSER`, and logind sessions of type `wayland` and class `background`; both sockets go when the session ends. |
| `ssh` twice with the host's key | sshd serves the account both times with the same machine host key; no TCP port listens. |
| No-op `true`, 50 times | Median latency recorded against the experiment's 65 ms. |

## References

- Rationale: [ADR-0017](../adr/0017-shared-vm-and-machine-images.md). Evidence: the entry-method comparison in the [shared-VM experiment](https://github.com/frostyard/nsl/blob/e617966e80f6534aa6525f016def59ab58c1d864/docs/plans/shared-vm-experiment.md#phase-2--machines-as-containers).
- [org.freedesktop.systemd1](https://www.freedesktop.org/software/systemd/man/latest/org.freedesktop.systemd1.html), [org.freedesktop.machine1](https://www.freedesktop.org/software/systemd/man/latest/org.freedesktop.machine1.html), [sshd forced commands](https://man.openbsd.org/sshd#AUTHORIZED_KEYS_FILE_FORMAT).
