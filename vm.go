package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/frostyard/nsl/internal/protocol"
	"golang.org/x/sys/unix"
)

func vmUnit(v *vmRecord) string        { return fmt.Sprintf("nsl-%d-vm-%s.service", v.Owner, v.ID) }
func vmDescription(v *vmRecord) string { return "nsl VM " + v.ID }
func cid(v *vmRecord) uint32 {
	b, _ := hex.DecodeString(v.ID)
	return 0x40000000 | (binary.BigEndian.Uint32(b[:4]) & 0x3fffffff)
}

// isUserSystemd reports whether the command talks to the user systemd manager,
// the one a shell without XDG_RUNTIME_DIR cannot reach.
func isUserSystemd(bin string, args []string) bool {
	if bin != "systemctl" && bin != "systemd-run" {
		return false
	}
	return slices.Contains(args, "--user")
}

// isSocket reports whether path names a Unix socket.
func isSocket(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

// userSystemdHint explains a failed user systemd call, or returns "" when the
// shell can reach the manager. With XDG_RUNTIME_DIR set, it checks the
// systemd/private and bus sockets. It only reports a missing socket when
// DBUS_SESSION_BUS_ADDRESS is unset.
func userSystemdHint() string {
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		privateSocket := filepath.Join(runtimeDir, "systemd", "private")
		if isSocket(privateSocket) || os.Getenv("DBUS_SESSION_BUS_ADDRESS") != "" {
			return ""
		}
		busSocket := filepath.Join(runtimeDir, "bus")
		if !isSocket(busSocket) {
			return fmt.Sprintf("no user bus socket in XDG_RUNTIME_DIR=%s (systemd/private and bus are absent): this shell cannot reach the user systemd manager; check that XDG_RUNTIME_DIR is /run/user/%d, and if the manager is not running, log in to start it or run loginctl enable-linger", runtimeDir, os.Getuid())
		}
		return ""
	}
	unset := "XDG_RUNTIME_DIR is unset"
	if os.Getenv("DBUS_SESSION_BUS_ADDRESS") == "" {
		unset += " (and DBUS_SESSION_BUS_ADDRESS is unset)"
	}
	return fmt.Sprintf("%s: the user systemd manager is not reachable from this shell; run nsl in a login session, or set XDG_RUNTIME_DIR=/run/user/%d", unset, os.Getuid())
}

func (a *app) capture(timeout time.Duration, bin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var out, stderr bytes.Buffer
	err := a.r.run(ctx, nil, &out, &stderr, os.Environ(), bin, args...)
	if err != nil {
		err = fmt.Errorf("%s: %w: %s", bin, err, strings.TrimSpace(stderr.String()))
		if hint := userSystemdHint(); hint != "" && isUserSystemd(bin, args) {
			return out.Bytes(), fmt.Errorf("%w; %s", err, hint)
		}
		return out.Bytes(), err
	}
	return out.Bytes(), nil
}

// unitState returns a user unit's ActiveState after checking that the unit
// belongs to this VM.
func (a *app) unitState(name, description string) (string, error) {
	b, err := a.capture(5*time.Second, "systemctl", "--user", "show", name, "--property=LoadState,ActiveState,Description")
	values := map[string]string{}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			values[k] = v
		}
	}
	if values["LoadState"] == "not-found" {
		return "inactive", nil
	}
	if err != nil {
		return "", err
	}
	if values["Description"] != description {
		return "", errors.New("refusing foreign systemd unit " + name)
	}
	return values["ActiveState"], nil
}

func (a *app) vmState(v *vmRecord) (string, error) {
	state, err := a.unitState(vmUnit(v), vmDescription(v))
	switch {
	case err != nil:
		return "", err
	case state == "active" || state == "activating":
		return "running", nil
	case state == "deactivating":
		return "stopping", nil
	case state == "failed":
		return "failed", nil
	}
	return "stopped", nil
}

func (a *app) sshArgs(v *vmRecord, tty bool) []string {
	mode := "-T"
	if tty {
		mode = "-tt"
	}
	return []string{"-F", filepath.Join(v.dir, "ssh.config"), mode, "vm"}
}

type boundedBuffer struct {
	buffer bytes.Buffer
	limit  int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buffer.Len()
	if len(p) > remaining {
		n, _ := b.buffer.Write(p[:remaining])
		return n, io.ErrShortBuffer
	}
	return b.buffer.Write(p)
}

// agentStream sends one request; the operation's stdin and stdout belong to the
// caller, and an agent error on stderr becomes a *protocol.Error.
func (a *app) agentStream(v *vmRecord, req protocol.Request, stdin io.Reader, stdout io.Writer, timeout time.Duration) error {
	req.Protocol = protocol.Version
	encoded, err := protocol.Encode(req)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	stderr := &boundedBuffer{limit: 16 << 10}
	err = a.r.run(ctx, stdin, stdout, stderr, os.Environ(), "ssh", append(a.sshArgs(v, false), encoded)...)
	if agentErr := protocol.ParseError(stderr.buffer.String()); err != nil && agentErr != nil {
		return agentErr
	}
	if err != nil {
		return fmt.Errorf("ssh: %w: %s", err, strings.TrimSpace(stderr.buffer.String()))
	}
	return nil
}

// agentJSON sends one request whose answer is JSON, and decodes it strictly.
func (a *app) agentJSON(v *vmRecord, req protocol.Request, stdin io.Reader, timeout time.Duration, dst any) error {
	out := &boundedBuffer{limit: 1 << 20}
	if err := a.agentStream(v, req, stdin, out, timeout); err != nil {
		return err
	}
	if dst == nil {
		return nil
	}
	return protocol.DecodeStrict(out.buffer.Bytes(), dst)
}

// vmDescriptor is /usr/lib/nsl/image.json in the VM image.
type vmDescriptor struct {
	Schema            int    `json:"schema"`
	Role              string `json:"role"`
	BuildID           string `json:"build_id"`
	Distribution      string `json:"distribution"`
	Release           string `json:"release"`
	Architecture      string `json:"architecture"`
	Revision          int    `json:"revision"`
	AgentProtocol     int    `json:"agent_protocol"`
	MachineProtocol   int    `json:"machine_protocol"`
	Transport         string `json:"transport"`
	Systemd           string `json:"systemd"`
	Kernel            string `json:"kernel"`
	IntegrationSHA256 string `json:"integration_sha256"`
	RecipesRevision   string `json:"recipes_revision"`
	MkosiRevision     string `json:"mkosi_revision"`
}

func (d *vmDescriptor) compatible() error {
	if d.Schema != 1 || d.Role != "vm" || d.Architecture != "x86-64" || d.Transport != "nsl-vsock-ssh" ||
		d.AgentProtocol != protocol.Version || d.MachineProtocol != protocol.MachineVersion || !imageWord.MatchString(d.BuildID) {
		return fmt.Errorf("%w: need a VM image with agent protocol %d and machine protocol %d on x86-64", errIncompatibleImage, protocol.Version, protocol.MachineVersion)
	}
	return nil
}

// ready authenticates the VM and checks it is the VM this record describes.
func (a *app) ready(v *vmRecord) (*vmDescriptor, error) {
	var id protocol.Identity
	if err := a.agentJSON(v, protocol.Request{Op: "identity"}, nil, 5*time.Second, &id); err != nil {
		return nil, err
	}
	if id.Protocol != protocol.Version {
		return nil, fmt.Errorf("%w: agent protocol %d, CLI protocol %d", errIncompatibleImage, id.Protocol, protocol.Version)
	}
	b := id.VM
	if b.Version != 1 || b.ID != v.ID || b.Role != v.Role || b.UID != v.Owner || b.GID != v.GID || !reflect.DeepEqual(b.Machine, v.Machine) {
		return nil, errors.New("VM identity does not match its record")
	}
	var d vmDescriptor
	if err := protocol.DecodeStrict(id.Image, &d); err != nil {
		return nil, fmt.Errorf("%w: %v", errIncompatibleImage, err)
	}
	return &d, d.compatible()
}

// hostShares are the ADR-0016 trees shared with machines: the home,
// /run/media/USER and /mnt, at their canonical paths, when they exist.
func (a *app) hostShares() ([]protocol.Share, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	var shares []protocol.Share
	seen := map[string]bool{}
	for _, tree := range []string{home, filepath.Join(a.hostRoot, "run/media", a.user), filepath.Join(a.hostRoot, "mnt")} {
		st, err := os.Stat(tree)
		if err != nil || !st.IsDir() {
			continue
		}
		canonical, err := filepath.EvalSymlinks(tree)
		if err != nil {
			return nil, err
		}
		if !protocol.SafeHostPath(canonical) {
			return nil, fmt.Errorf("cannot share %s: unsupported characters in its path", canonical)
		}
		if !seen[canonical] {
			seen[canonical] = true
			shares = append(shares, protocol.Share{Source: canonical})
		}
	}
	return shares, nil
}

func sameFile(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

// hostAliases finds top-level host directories that are another path to an
// ancestor of a shared tree, such as /home for /var/home, whether through a
// symlink or a bind mount.
func (a *app) hostAliases(shares []protocol.Share) []protocol.Alias {
	root := filepath.Clean(a.hostRoot)
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var aliases []protocol.Alias
	for _, e := range entries {
		top := filepath.Join(root, e.Name())
	search:
		for _, s := range shares {
			for ancestor := filepath.Dir(s.Source); ancestor != root && strings.HasPrefix(ancestor, root); ancestor = filepath.Dir(ancestor) {
				if ancestor != top && sameFile(top, ancestor) {
					target, _ := filepath.Rel(root, ancestor)
					aliases = append(aliases, protocol.Alias{Path: "/mnt/host/" + e.Name(), Target: target})
					break search
				}
			}
		}
	}
	return aliases
}

func (a *app) writeCredential(v *vmRecord, c *config, autostart bool) error {
	public, err := os.ReadFile(filepath.Join(v.dir, "keys", "identity.pub"))
	if err != nil {
		return err
	}
	cred := protocol.Credential{
		Binding:   protocol.Binding{Version: 1, ID: v.ID, Role: v.Role, UID: v.Owner, GID: v.GID, Machine: v.Machine},
		PublicKey: strings.TrimSpace(string(public)), Autostart: autostart && c.autostart.value, IdleTimeout: c.idleTimeout.value,
		Shares: []protocol.Share{}, Aliases: []protocol.Alias{},
	}
	// An isolated VM gets nothing from the host's file system.
	if v.Role == "shared" {
		shares, err := a.hostShares()
		if err != nil {
			return err
		}
		if len(shares) > 0 {
			cred.Shares = shares
		}
		if aliases := a.hostAliases(shares); len(aliases) > 0 {
			cred.Aliases = aliases
		}
	}
	if err = cred.Validate(); err != nil {
		return err
	}
	b, _ := json.Marshal(cred)
	return atomicWrite(filepath.Join(v.dir, "nsl.vm"), b, 0600)
}

func (a *app) runtimeFiles(v *vmRecord) error {
	for _, p := range []string{"data.raw", "ssh.config", "keys/identity"} {
		if err := privateFile(filepath.Join(v.dir, p), a.uid, 0077); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(a.socket(v)), 0700); err != nil {
		return err
	}
	return checkPrivateDir(filepath.Dir(a.socket(v)), a.uid)
}

func (a *app) vmImagePath(digest string) string {
	return filepath.Join(a.home, "images", "vm", digest+".raw")
}

// rootGiB is the root's capacity; the root filesystem grows into it.
const rootGiB = 16

// ensureRoot gives the VM a fresh root from the selected image when the
// image changed or no root exists. The root holds no user state.
func (a *app) ensureRoot(v *vmRecord) error {
	root := filepath.Join(v.dir, "root.raw")
	selected := v.PendingImage
	if selected == "" {
		selected = v.Image
	}
	if selected == "" {
		return errors.New("no VM image selected; run nsl update --image FILE --digest sha256:HEX")
	}
	_, err := os.Lstat(root)
	if err == nil && selected == v.Image {
		return privateFile(root, a.uid, 0077)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	image := a.vmImagePath(selected)
	if err = privateFile(image, a.uid, 0222); err != nil {
		return fmt.Errorf("selected VM image: %w", err)
	}
	temporary := filepath.Join(v.dir, ".root.raw")
	os.Remove(temporary)
	if err = copyRoot(image, temporary); err != nil {
		os.Remove(temporary)
		return err
	}
	if err = os.Rename(temporary, root); err != nil {
		return err
	}
	v.Image, v.PendingImage, v.ImageBuild = selected, "", ""
	return a.saveVM(v)
}

// copyRoot writes a VM image to a new root file, sharing the image's extents
// where the filesystem can (btrfs, XFS) and copying its data elsewhere, then
// extends it to the root's capacity.
func copyRoot(image, path string) error {
	in, err := os.Open(image)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	if st.Size() > rootGiB*gib {
		return fmt.Errorf("the VM image is larger than the %d GiB root", rootGiB)
	}
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if err = unix.IoctlFileClone(int(out.Fd()), int(in.Fd())); err != nil {
		err = copyData(out, in, st.Size())
	}
	if err == nil {
		err = out.Truncate(rootGiB * gib)
	}
	if err == nil {
		err = out.Sync()
	}
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	return err
}

// copyData copies in's first size bytes to the same offsets in out, a new
// file. It skips in's holes and zero blocks, which stay holes in out: most of
// a VM image's allocated blocks are zeros.
func copyData(out, in *os.File, size int64) error {
	const block = 4096
	buf, zero := make([]byte, 1<<20), make([]byte, block)
	isZero := func(b []byte) bool { return bytes.Equal(b, zero[:len(b)]) }
	for offset := int64(0); offset < size; {
		start, err := unix.Seek(int(in.Fd()), offset, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) {
			return nil // only a hole remains
		}
		if err != nil {
			return err
		}
		if offset, err = unix.Seek(int(in.Fd()), start, unix.SEEK_HOLE); err != nil {
			return err
		}
		for at := start; at < offset; {
			n, err := in.ReadAt(buf[:min(int64(len(buf)), offset-at)], at)
			if err != nil {
				return err
			}
			// Write each run of blocks that are not all zeros.
			for b := 0; b < n; {
				for b < n && isZero(buf[b:min(b+block, n)]) {
					b += block
				}
				run := b
				for b < n && !isZero(buf[b:min(b+block, n)]) {
					b += block
				}
				if b = min(b, n); b > run {
					if _, err = out.WriteAt(buf[run:b], at+int64(run)); err != nil {
						return err
					}
				}
			}
			at += int64(n)
		}
	}
	return nil
}

// vmReadyTimeout bounds the wait for a starting VM's authenticated readiness.
var vmReadyTimeout = 90 * time.Second

// startVM launches the VM if needed and waits for authenticated readiness. A
// VM that powers off while idle is started again. autostart lets the VM start
// every machine; commands that only manage machines start it without.
// The caller holds the VM lock.
func (a *app) startVM(v *vmRecord, autostart bool) error {
	if v.ResizeTarget != 0 {
		return errors.New("data disk growth is incomplete; run nsl recover")
	}
	if err := a.runtimeFiles(v); err != nil {
		return err
	}
	launched := false
	deadline := time.Now().Add(vmReadyTimeout)
	var readiness error
	for {
		state, err := a.vmState(v)
		if err != nil {
			return err
		}
		switch {
		case state == "running":
		case launched:
			err = errors.New("the VM exited; see journalctl --user -u " + vmUnit(v) + ", then run nsl recover")
			a.problems.Error(codeVMExitedOnStart, err)
			return err
		case state == "stopping":
			// An idle VM powering itself off: wait, then start it again.
		default:
			if err = a.launchVM(v, state, autostart); err != nil {
				return err
			}
			launched, deadline = true, time.Now().Add(vmReadyTimeout)
			continue
		}
		if time.Now().After(deadline) {
			err = fmt.Errorf("VM readiness timed out; disks retained; see journalctl --user -u %s or run nsl recover: %w", vmUnit(v), readiness)
			a.problems.Error(codeVMReadinessTimeout, err)
			return err
		}
		if state == "running" {
			var d *vmDescriptor
			if d, readiness = a.ready(v); readiness == nil {
				if !v.Initialized || v.ImageBuild != d.BuildID {
					v.Initialized, v.ImageBuild = true, d.BuildID
					if err = a.saveVM(v); err != nil {
						return err
					}
				}
				// Forwarding follows readiness; commands work without it. A fresh
				// report shows a running forwarder without asking systemd.
				if launched || !a.forwarding(v) {
					if err = a.startHelper(v, portsUnit(v), portsDescription(v), nil, "_forward", v.ID); err != nil {
						fmt.Fprintln(a.err, "nsl: port forwarding:", err)
					}
				}
				return nil
			}
			if errors.Is(readiness, errIncompatibleImage) {
				return readiness
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func (a *app) launchVM(v *vmRecord, state string, autostart bool) error {
	if err := a.requireLaunchPrerequisites(); err != nil {
		return err
	}
	c, err := a.loadConfig()
	if err != nil {
		return err
	}
	if state == "failed" {
		if _, err = a.capture(5*time.Second, "systemctl", "--user", "reset-failed", vmUnit(v)); err != nil {
			return err
		}
	}
	if err = a.ensureRoot(v); err != nil {
		return err
	}
	if err = a.writeCredential(v, c, autostart); err != nil {
		return err
	}
	v.CPUs, v.Memory = c.resources(v)
	if err = a.saveVM(v); err != nil {
		return err
	}
	args := []string{"--user", "--quiet", "--unit=" + vmUnit(v), "--description=" + vmDescription(v), "--collect",
		"--property=Type=exec", "--property=TimeoutStopSec=30", "--property=KillMode=mixed",
		"--setenv=NSL_HOME=" + a.home, "--setenv=NSL_DEBUG=" + os.Getenv("NSL_DEBUG"), "--", a.self, "_devices", v.ID}
	return a.call(nil, a.err, "systemd-run", args...)
}

// requireLaunchPrerequisites checks device access (or eligibility for the
// existing group path) and vmspawn's version. The launch unit still has to
// open both devices under its own credentials.
func (a *app) requireLaunchPrerequisites() error {
	if err := a.probeVMDevices(); err != nil {
		if groupErr := a.requireKVMGroup(); groupErr != nil {
			return fmt.Errorf("missing VM prerequisite: %w", a.deviceAccessError(err, groupErr))
		}
	}
	if _, err := a.requireSystemd(); err != nil {
		return fmt.Errorf("missing VM prerequisite: %w", err)
	}
	return nil
}

// requireKVMGroup checks the account database, not the session's stale group
// list. Host tools preserve NSS support in our CGO_ENABLED=0 releases.
func (a *app) requireKVMGroup() error {
	b, err := a.capture(5*time.Second, "getent", "group", "kvm")
	if err != nil {
		return fmt.Errorf("cannot look up kvm group: %w", err)
	}
	group := strings.Split(strings.TrimSpace(string(b)), ":")
	if len(group) != 4 || group[0] != "kvm" {
		return errors.New("cannot look up kvm group: invalid getent response")
	}
	if _, err := strconv.ParseUint(group[2], 10, 32); err != nil {
		return fmt.Errorf("cannot look up kvm group: invalid GID: %w", err)
	}
	b, err = a.capture(5*time.Second, "id", "-G", "--", a.user)
	if err != nil {
		return fmt.Errorf("cannot look up kvm group membership for %s: %w", a.user, err)
	}
	groups := strings.Fields(string(b))
	if len(groups) == 0 {
		return errors.New("cannot look up kvm group membership: empty id response")
	}
	for _, gid := range groups {
		if _, err := strconv.ParseUint(gid, 10, 32); err != nil {
			return fmt.Errorf("cannot look up kvm group membership: invalid GID: %w", err)
		}
	}
	if !slices.Contains(groups, group[2]) {
		return errors.New("not a member of kvm")
	}
	return nil
}

// inGroup is the argv that runs script with group as the primary group, keeping
// inherited descriptors. util-linux's newgrp takes the group after -c COMMAND and
// runs it with the user's shell rather than /bin/sh; the scripts are plain execs.
func (a *app) inGroup(group, script string) []string {
	if a.groupSwitch == "newgrp" {
		return []string{"newgrp", "-c", script, group}
	}
	return []string{"sg", group, "-c", script}
}

// runningVM starts the shared VM if needed and returns it ready.
func (a *app) runningVM(autostart bool) (*vmRecord, error) {
	v, err := a.ensureVM()
	if err != nil {
		return nil, err
	}
	return a.running(v, autostart)
}

// running starts a VM if needed and returns it ready.
func (a *app) running(v *vmRecord, autostart bool) (*vmRecord, error) {
	l, v, err := a.lockVM(v)
	if err != nil {
		return nil, err
	}
	defer unlock(l)
	return v, a.startVM(v, autostart)
}

// vmOf returns the VM a machine runs in, or nil when that VM does not exist.
func (a *app) vmOf(m *machineRecord) (*vmRecord, error) {
	if m.Tier == "isolated" {
		return a.loadVMAt(a.isolatedVMDir(m.Name))
	}
	return a.loadVM()
}

// machineVM starts the VM a machine runs in, creating it if needed.
func (a *app) machineVM(m *machineRecord, autostart bool) (*vmRecord, error) {
	if m.Tier != "isolated" {
		return a.runningVM(autostart)
	}
	v, err := a.ensureIsolatedVM(m)
	if err != nil {
		return nil, err
	}
	return a.running(v, autostart)
}

func (a *app) stopVM(v *vmRecord) error {
	state, err := a.vmState(v)
	if err != nil || state == "stopped" {
		return err
	}
	if state == "running" {
		poweroff := protocol.Request{Op: "vm", Argv: []string{"systemctl", "poweroff"}}
		_ = a.agentJSON(v, poweroff, nil, 5*time.Second, nil)
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if state, err = a.vmState(v); err != nil {
				return err
			}
			if state == "stopped" || state == "failed" {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	if state != "stopped" {
		if _, err = a.capture(40*time.Second, "systemctl", "--user", "stop", vmUnit(v)); err != nil {
			return err
		}
	}
	_, _ = a.capture(5*time.Second, "ssh", "-F", filepath.Join(v.dir, "ssh.config"), "-O", "exit", "vm")
	return nil
}

// shutdown stops every machine and every nsl VM.
func (a *app) shutdown() error {
	return a.stopVMs(a.stopVM)
}

func (a *app) stopVMs(stop func(*vmRecord) error) error {
	all, err := a.allVMs()
	if err != nil {
		return err
	}
	var errs []error
	for _, v := range all {
		l, v, err := a.lockVM(v)
		if err == nil {
			err = stop(v)
			unlock(l)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// namedVM is the shared VM, or with a name the isolated machine's VM.
func (a *app) namedVM(args []string) (*vmRecord, error) {
	if len(args) == 0 {
		v, err := a.loadVM()
		if err == nil && v == nil {
			err = errors.New("there is no nsl VM yet")
		}
		return v, err
	}
	m, err := a.machine(args[0])
	if err != nil {
		return nil, err
	}
	if m.Tier != "isolated" {
		return nil, fmt.Errorf("%s runs in the shared VM; leave out the name", m.Name)
	}
	v, err := a.vmOf(m)
	if err == nil && v == nil {
		err = fmt.Errorf("%s has no VM yet", m.Name)
	}
	return v, err
}

// recover restarts a VM from a fresh root, completing interrupted growth and
// checking the data disk. Machines and keys are kept.
func (a *app) recover(args []string) error {
	if len(args) > 1 {
		return errors.New("usage: recover [NAME]")
	}
	v, err := a.namedVM(args)
	if err != nil {
		return err
	}
	l, v, err := a.lockVM(v)
	if err != nil {
		return err
	}
	defer unlock(l)
	if err = a.stopVM(v); err != nil {
		return err
	}
	if err = a.prepareVM(v); err != nil {
		return err
	}
	if v.ResizeTarget != 0 {
		if err = a.finishGrowth(v); err != nil {
			return err
		}
	}
	if err = a.checkDataDisk(v); err != nil {
		return err
	}
	// The root holds no user state, so a fresh one repairs it.
	if err = os.Remove(filepath.Join(v.dir, "root.raw")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if v.PendingImage == "" {
		v.PendingImage = v.Image
	}
	if err = a.startVM(v, true); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "Recovered the %s VM with a fresh root; its data disk, machines and keys are unchanged\n", v.label())
	return nil
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

var vmDevicePaths = [...]string{"/dev/kvm", "/dev/vhost-vsock"}

func (a *app) openVMDevices() ([]*os.File, error) {
	var files []*os.File
	for _, path := range vmDevicePaths {
		f, err := os.OpenFile(filepath.Join(a.hostRoot, path), os.O_RDWR, 0)
		if err != nil {
			closeVMDevices(files)
			return nil, err
		}
		files = append(files, f)
	}
	return files, nil
}

func closeVMDevices(files []*os.File) {
	for _, f := range files {
		f.Close()
	}
}

func (a *app) probeVMDevices() error {
	files, err := a.openVMDevices()
	closeVMDevices(files)
	return err
}

const kvmGroupSwitchTools = "sg, or util-linux newgrp (on Debian 14: util-linux-extra)"

func (a *app) deviceAccessError(direct, fallback error) error {
	return fmt.Errorf("KVM/vsock access: %w; group fallback: %w; sign in at the computer on a host that grants local access, or join the kvm group for SSH (ask an administrator to run: sudo usermod -aG kvm %s; then retry nsl; no new login needed)", direct, fallback, shellQuote(a.user))
}

func (a *app) devices(args []string) error {
	viaGroup := len(args) == 2 && args[1] == "--group"
	if (len(args) != 1 && !viaGroup) || !protocol.ValidID(args[0]) {
		return errors.New("internal device launch requires a VM")
	}

	// Open in the service, not just in the caller: the user manager can
	// have different groups, and seat access can change after preflight.
	files, err := a.openVMDevices()
	if err != nil {
		if viaGroup {
			return fmt.Errorf("opening devices through kvm: %w", err)
		}
		if groupErr := a.requireKVMGroup(); groupErr != nil {
			return a.deviceAccessError(err, groupErr)
		}
		script := "exec " + shellQuote(a.self) + " _devices " + args[0] + " --group"
		argv := a.inGroup("kvm", script)
		bin, groupErr := exec.LookPath(argv[0])
		if groupErr != nil {
			return a.deviceAccessError(err, fmt.Errorf("need %s: %w", kvmGroupSwitchTools, groupErr))
		}
		return syscall.Exec(bin, argv, os.Environ())
	}
	defer closeVMDevices(files)

	argv := []string{"unshare", "--user", "--map-current-user", "--keep-caps", a.self, "_launch", args[0]}
	if viaGroup {
		// Restore the account's primary group after opening through kvm.
		script := "exec unshare --user --map-current-user --keep-caps " + shellQuote(a.self) + " _launch " + args[0]
		argv = a.inGroup(a.group, script)
	}
	c := exec.Command(argv[0], argv[1:]...)
	c.Env = os.Environ()
	c.ExtraFiles = files
	c.Stdin, c.Stdout, c.Stderr = a.in, a.out, a.err
	return c.Run()
}

func (a *app) launchArgs(v *vmRecord, cred *protocol.Credential) []string {
	// Every flag here is one systemd 259's vmspawn accepts (ADR-0005). Without
	// --user, vmspawn still runs in the user's scope: the launch namespace
	// keeps the user's UID.
	args := []string{"--no-ask-password", "--keep-unit", "--register=no",
		"--image=" + filepath.Join(v.dir, "root.raw"), "--machine=nsl-" + v.ID,
		"--cpus=" + strconv.Itoa(v.CPUs), "--ram=" + strconv.Itoa(v.Memory) + "G",
		"--kvm=yes", "--vsock=yes", "--vsock-cid=" + strconv.FormatUint(uint64(cid(v)), 10), "--tpm=no",
		"--network-user-mode", "--notify-ready=no", "--pass-ssh-key=no", "--console=read-only",
		"--load-credential=nsl.vm:" + filepath.Join(v.dir, "nsl.vm"),
		"--extra-drive=" + filepath.Join(v.dir, "data.raw"), "--secure-boot=no",
		"--bind-ro=" + a.machineImages() + ":" + protocol.ImageShare}
	// The credential names no shares for an isolated VM.
	for _, s := range cred.Shares {
		args = append(args, "--bind="+s.Source+":/mnt/host"+s.Source)
	}
	if os.Getenv("NSL_DEBUG") == "1" {
		args = append(args, "systemd.journald.forward_to_console=yes")
	}
	// vmspawn creates bind mount points on the root, so it must be writable.
	return append(args, "rw")
}

func (a *app) launch(args []string) error {
	if len(args) != 1 || !protocol.ValidID(args[0]) {
		return errors.New("internal launch requires a VM")
	}
	v, err := a.vmByID(args[0])
	if err != nil {
		return err
	}
	if err = a.runtimeFiles(v); err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(v.dir, "nsl.vm"))
	if err != nil {
		return err
	}
	var cred protocol.Credential
	if err = protocol.DecodeStrict(b, &cred); err != nil {
		return err
	}
	if err = cred.Validate(); err != nil {
		return err
	}
	// ExtraFiles from _devices are 3/4, inherited through unshare (and the
	// primary-group restoration if used). Verify them before passing them to
	// vmspawn's socket activation API.
	for i, path := range vmDevicePaths {
		var got, want syscall.Stat_t
		if err := syscall.Fstat(3+i, &got); err != nil {
			return err
		}
		if err := syscall.Stat(path, &want); err != nil {
			return err
		}
		if got.Rdev != want.Rdev || got.Mode&syscall.S_IFMT != syscall.S_IFCHR {
			return errors.New("unexpected VM device descriptor")
		}
	}
	bin, err := exec.LookPath("systemd-vmspawn")
	if err != nil {
		return err
	}
	env := []string{}
	for _, s := range os.Environ() {
		if !strings.HasPrefix(s, "LISTEN_") {
			env = append(env, s)
		}
	}
	env = append(env, "LISTEN_FDS=2", "LISTEN_FDNAMES=kvm:vhost-vsock", "LISTEN_PID="+strconv.Itoa(os.Getpid()))
	return syscall.Exec(bin, append([]string{bin}, a.launchArgs(v, &cred)...), env)
}

// minSystemd is the oldest systemd whose vmspawn accepts every launch flag
// (ADR-0005).
const minSystemd = 259

// vmspawnVersion returns the systemd release of the host's vmspawn, from a
// first line such as "systemd 259 (259.9-1.fc44)" or "systemd 262~rc3 (...)".
func (a *app) vmspawnVersion() (int, error) {
	b, err := a.capture(5*time.Second, "systemd-vmspawn", "--version")
	if err != nil {
		return 0, err
	}
	line, _, _ := strings.Cut(string(b), "\n")
	fields := strings.Fields(line)
	if len(fields) < 2 || fields[0] != "systemd" {
		return 0, fmt.Errorf("unexpected systemd-vmspawn version %q", line)
	}
	release := fields[1]
	if i := strings.IndexFunc(release, func(r rune) bool { return r < '0' || r > '9' }); i >= 0 {
		release = release[:i]
	}
	version, err := strconv.Atoi(release)
	if err != nil {
		return 0, fmt.Errorf("unexpected systemd-vmspawn version %q", line)
	}
	return version, nil
}

// requireSystemd returns vmspawn's systemd release, refusing one older than
// minSystemd, whose vmspawn rejects launch's flags.
func (a *app) requireSystemd() (int, error) {
	version, err := a.vmspawnVersion()
	if err == nil && version < minSystemd {
		err = fmt.Errorf("systemd-vmspawn is from systemd %d", version)
	}
	if err != nil {
		return 0, fmt.Errorf("systemd %d or newer (%w)", minSystemd, err)
	}
	return version, nil
}

// firmwareDescriptor holds the fields of a QEMU firmware descriptor that
// vmspawn selects firmware by.
type firmwareDescriptor struct {
	InterfaceTypes []string `json:"interface-types"`
	Mapping        struct {
		Executable struct {
			Filename string `json:"filename"`
		} `json:"executable"`
		NVRAMTemplate struct {
			Filename string `json:"filename"`
		} `json:"nvram-template"`
	} `json:"mapping"`
	Targets []struct {
		Architecture string   `json:"architecture"`
		Machines     []string `json:"machines"`
	} `json:"targets"`
	Features []string `json:"features"`
}

// launchable reports whether systemd 259 to 262 would all select the firmware
// for launch's --secure-boot=no: UEFI with an NVRAM template, an x86-64 q35
// target, and neither Secure Boot nor enrolled keys.
func (d *firmwareDescriptor) launchable() bool {
	if !slices.Contains(d.InterfaceTypes, "uefi") || d.Mapping.Executable.Filename == "" || d.Mapping.NVRAMTemplate.Filename == "" ||
		slices.Contains(d.Features, "secure-boot") || slices.Contains(d.Features, "enrolled-keys") {
		return false
	}
	for _, t := range d.Targets {
		// Targets name machine globs such as "pc-q35-*"; vmspawn runs q35.
		if t.Architecture == "x86_64" && slices.ContainsFunc(t.Machines, func(m string) bool { return strings.Contains(m, "q35") }) {
			return true
		}
	}
	return false
}

// firmware returns the UEFI image vmspawn selects for launch. vmspawn 259
// cannot describe its choice, and --firmware=list succeeds even without
// firmware, so doctor reads the descriptors vmspawn lists, in its order, and
// returns the first launchable one.
func (a *app) firmware() (string, error) {
	b, err := a.capture(5*time.Second, "systemd-vmspawn", "--firmware=list")
	if err != nil {
		return "", err
	}
	for _, path := range strings.Split(string(b), "\n") {
		if path == "" {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			continue // vmspawn skips descriptors it cannot load, too
		}
		var d firmwareDescriptor
		err = json.NewDecoder(io.LimitReader(f, 1<<20)).Decode(&d)
		f.Close()
		if err == nil && d.launchable() {
			return d.Mapping.Executable.Filename, nil
		}
	}
	return "", errors.New("vmspawn lists no x86-64 UEFI firmware without Secure Boot")
}

func (a *app) doctor() error {
	a.reportNSLCopies()
	failed, vmspawn := false, false
	for _, tool := range []string{"systemd-vmspawn", "systemd-run", "systemctl", "qemu-system-x86_64", "ssh", "ssh-keygen", "unshare", "/usr/libexec/virtiofsd", "/usr/lib/systemd/systemd-ssh-proxy"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			failed = true
			fmt.Fprintln(a.out, "MISSING", tool)
		} else {
			vmspawn = vmspawn || tool == "systemd-vmspawn"
			fmt.Fprintln(a.out, "OK", p)
		}
	}
	// Without vmspawn there is nothing to ask; its MISSING line already fails doctor.
	// Its version comes first, so an old vmspawn is not mistaken for missing firmware.
	if vmspawn {
		if version, err := a.requireSystemd(); err != nil {
			failed = true
			fmt.Fprintln(a.out, "MISSING", err)
		} else {
			fmt.Fprintf(a.out, "OK systemd %d\n", version)
		}
		if p, err := a.firmware(); err != nil {
			failed = true
			fmt.Fprintf(a.out, "MISSING UEFI firmware (%v; install ovmf)\n", err)
		} else {
			fmt.Fprintln(a.out, "OK", p)
		}
	}
	if direct := a.probeVMDevices(); direct == nil {
		fmt.Fprintln(a.out, "OK direct KVM/vsock access")
	} else if err := a.requireKVMGroup(); err != nil {
		// A non-member's group switch can prompt for a password.
		failed = true
		fmt.Fprintln(a.out, "MISSING", a.deviceAccessError(direct, err))
	} else {
		fmt.Fprintln(a.out, "OK kvm group membership")
		check := a.inGroup("kvm", "exec "+shellQuote(a.self)+" _check-devices")
		if _, err := a.capture(5*time.Second, check[0], check[1:]...); err != nil {
			failed = true
			if errors.Is(err, exec.ErrNotFound) {
				err = fmt.Errorf("need %s: %w", kvmGroupSwitchTools, err)
			}
			fmt.Fprintln(a.out, "MISSING", a.deviceAccessError(direct, err))
		} else {
			fmt.Fprintln(a.out, "OK KVM/vsock group access")
		}
	}
	if _, err := a.capture(5*time.Second, "unshare", "--user", "--map-current-user", "true"); err != nil {
		failed = true
		fmt.Fprintln(a.out, "User namespaces:", err)
	}
	if _, err := a.capture(5*time.Second, "systemctl", "--user", "show-environment"); err != nil {
		failed = true
		fmt.Fprintln(a.out, "User systemd:", err)
	}
	if p, err := exec.LookPath(a.waypipe); err == nil {
		fmt.Fprintln(a.out, "GUI", p)
	} else {
		fmt.Fprintln(a.out, "GUI: Waypipe unavailable (optional)")
	}
	if failed {
		return errors.New("missing VM prerequisites")
	}
	return nil
}
