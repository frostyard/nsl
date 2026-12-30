package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/frostyard/nsl/internal/protocol"
	"golang.org/x/sys/unix"
)

// machineRecord is the host's record of one machine.
type machineRecord struct {
	Schema   int    `json:"schema"`
	Name     string `json:"name"`
	ID       string `json:"id"`
	Tier     string `json:"tier"`
	User     string `json:"user"`
	Group    string `json:"group"`
	UID      int    `json:"uid"`
	GID      int    `json:"gid"`
	Image    string `json:"image,omitempty"` // the machine image's digest; empty when imported
	BuildID  string `json:"build_id,omitempty"`
	Prepared bool   `json:"prepared"`
	Created  string `json:"created"`
}

func (a *app) machinesDir() string            { return filepath.Join(a.home, "machines") }
func (a *app) machinePath(name string) string { return filepath.Join(a.machinesDir(), name+".json") }
func (a *app) removingPath(name string) string {
	return filepath.Join(a.home, "removing", name+".json")
}

func (a *app) readMachine(path, name string) (*machineRecord, error) {
	if err := privateFile(path, a.uid, 0077); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m machineRecord
	if err = protocol.DecodeStrict(b, &m); err != nil {
		err = fmt.Errorf("machine record %s: %w", name, err)
	} else if m.Schema != 1 || m.Name != name || !protocol.ValidID(m.ID) || (m.Tier != "shared" && m.Tier != "isolated") || !protocol.ValidAccount(m.User) ||
		!protocol.ValidAccount(m.Group) || m.UID != a.uid || m.GID != a.gid || (m.Image != "" && !protocol.ValidDigest("sha256:"+m.Image)) ||
		(m.BuildID != "" && !protocol.ValidBuildID(m.BuildID)) {
		err = fmt.Errorf("unsupported machine record or identity mismatch: %s", name)
	}
	if err != nil {
		a.problems.Error(codeMachineRecordInvalid, err)
		return nil, err
	}
	return &m, nil
}

// machine loads an owned machine's record.
func (a *app) machine(name string) (*machineRecord, error) {
	if !protocol.ValidName(name) {
		return nil, errors.New("machine names are 1–24 lowercase letters, digits or interior hyphens, starting with a letter")
	}
	if err := a.initMachines(); err != nil {
		return nil, err
	}
	m, err := a.readMachine(a.machinePath(name), name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no machine named %s; see nsl list", name)
	}
	return m, err
}

func (a *app) initMachines() error {
	if err := a.init(); err != nil {
		return err
	}
	for _, p := range []string{a.machinesDir(), filepath.Join(a.home, "removing")} {
		if err := os.MkdirAll(p, 0700); err != nil {
			return err
		}
		if err := checkPrivateDir(p, a.uid); err != nil {
			return err
		}
	}
	return nil
}

func (a *app) saveMachine(m *machineRecord) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return atomicWrite(a.machinePath(m.Name), append(b, '\n'), 0600)
}

func (a *app) machineNames() ([]string, error) {
	if err := a.initMachines(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(a.machinesDir())
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if name, ok := strings.CutSuffix(e.Name(), ".json"); ok && protocol.ValidName(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// lockMachine serializes lifecycle changes and rejects a replaced machine.
func (a *app) lockMachine(expected *machineRecord) (*os.File, *machineRecord, error) {
	l, err := fileLock(filepath.Join(a.machinesDir(), "."+expected.Name+".lock"))
	if err != nil {
		return nil, nil, err
	}
	m, err := a.machine(expected.Name)
	if err == nil && m.ID != expected.ID {
		err = errors.New(expected.Name + " was replaced while waiting; retry")
	}
	if err != nil {
		unlock(l)
		return nil, nil, err
	}
	return l, m, nil
}

func (a *app) defaultPath() string { return filepath.Join(a.home, "default") }

func (a *app) defaultMachine() (string, error) {
	b, err := os.ReadFile(a.defaultPath())
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if err = privateFile(a.defaultPath(), a.uid, 0077); err != nil {
		return "", err
	}
	name := strings.TrimSpace(string(b))
	if !protocol.ValidName(name) {
		return "", errors.New("invalid default machine record")
	}
	return name, nil
}

func (a *app) setDefault(name string) error {
	if name == "" {
		err := os.Remove(a.defaultPath())
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return atomicWrite(a.defaultPath(), []byte(name+"\n"), 0600)
}

func (a *app) idleTimeout() (*int, error) {
	c, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	n := c.idleTimeout.value
	return &n, nil
}

// create prepares a machine from a verified catalogue selection or a local
// machine image.
func (a *app) create(args []string) error {
	usage := errors.New("usage: create NAME --distro DISTRO:RELEASE [--offline] [--isolated] [--default] [--user NAME] [--group NAME] | create NAME --image FILE --digest sha256:HEX [--isolated] [--default] [--user NAME] [--group NAME]")
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return usage
	}
	name := args[0]
	fs := flag.NewFlagSet("create", flag.ContinueOnError)
	fs.SetOutput(a.err)
	image := fs.String("image", "", "local machine image (rootfs.tar.zst)")
	digest := fs.String("digest", "", "sha256:HEX of the local image")
	distro := fs.String("distro", "", "verified catalogue selection DISTRO:RELEASE")
	offline := fs.Bool("offline", false, "use only verified cached data")
	isolated := fs.Bool("isolated", false, "run the machine in its own VM without host access")
	makeDefault := fs.Bool("default", false, "make this the default machine")
	account := fs.String("user", a.user, "guest account name")
	group := fs.String("group", a.group, "guest group name")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	groupSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "group" {
			groupSet = true
		}
	})
	groupName := *group
	if !groupSet && !protocol.ValidAccount(groupName) && protocol.ValidAccount(*account) {
		groupName = *account
	}
	switch {
	case fs.NArg() != 0:
		return errors.New("unexpected arguments after the options")
	case !protocol.ValidName(name):
		return errors.New("machine names are 1–24 lowercase letters, digits or interior hyphens, starting with a letter")
	case (*distro == "") == (*image == "") || (*image == "") != (*digest == "") || (*offline && *distro == ""):
		return usage
	case *image != "" && !digestPattern.MatchString(*digest):
		return errors.New("--digest must be sha256: followed by 64 lowercase hex digits")
	case !protocol.ValidAccount(*account):
		return errors.New("--user must be a lowercase POSIX account name of at most 32 characters")
	case !protocol.ValidAccount(groupName):
		return errors.New("--group must be a lowercase POSIX account name of at most 32 characters")
	case runtime.GOARCH != "amd64":
		return errors.New("machines are x86-64 only")
	}
	if err := a.initMachines(); err != nil {
		return err
	}
	var cached *cachedImage
	if *distro != "" {
		if _, _, _, err := parseSelector(*distro); err != nil {
			return err
		}
	}
	// Read-only early check; newMachine repeats it under the lock and reserves the name.
	if err := a.checkNameFree(name); err != nil {
		return err
	}
	if *distro != "" {
		var err error
		// Fail before any download when the VM this machine needs cannot launch.
		if err = a.preflightCreate(*isolated); err != nil {
			return err
		}
		if cached, err = a.imageClient().pullMachine(*distro, *offline); err != nil {
			return err
		}
		if err = a.ensureVMImage(*offline); err != nil {
			return err
		}
	} else {
		hexDigest := strings.TrimPrefix(*digest, "sha256:")
		path := filepath.Join(a.machineImages(), hexDigest+".tar.zst")
		if err := a.importFile(*image, path, hexDigest); err != nil {
			return err
		}
		st, err := os.Stat(path)
		if err != nil {
			return err
		}
		// A local image's build ID is whatever its descriptor says.
		cached = &cachedImage{path: path, ref: blobRef{Digest: *digest, Size: st.Size()}}
	}
	hexDigest := strings.TrimPrefix(cached.ref.Digest, "sha256:")
	m := &machineRecord{Schema: 1, Name: name, ID: randomID(), Tier: tier(*isolated), User: *account, Group: groupName, UID: a.uid, GID: a.gid,
		Image: hexDigest, Created: time.Now().UTC().Format(time.RFC3339)}
	request := &protocol.Image{Path: protocol.ImageShare + "/" + hexDigest + ".tar.zst", Digest: cached.ref.Digest, Size: cached.ref.Size, BuildID: cached.buildID}
	if err := a.newMachine(m, protocol.Request{Op: "create", Image: request}, nil, 20*time.Minute, *makeDefault); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "Created %s from %s\n", name, m.BuildID)
	return nil
}

// preflightCreate checks the VM launch prerequisites before create downloads
// images, when creating the machine will need a launch: always for an isolated
// machine, and for a shared one unless the shared VM is already running. It
// only reads state; launchVM checks again at launch.
func (a *app) preflightCreate(isolated bool) error {
	if !isolated {
		v, err := a.loadVM()
		if err != nil {
			return err
		}
		if v != nil {
			state, err := a.vmState(v)
			if err != nil {
				return err
			}
			if state == "running" {
				return nil
			}
		}
	}
	return a.requireLaunchPrerequisites()
}

func tier(isolated bool) string {
	if isolated {
		return "isolated"
	}
	return "shared"
}

// checkNameFree reads whether a machine record or an unfinished removal owns
// the name. It takes no lock and fails closed on any Lstat result but absence.
func (a *app) checkNameFree(name string) error {
	for _, p := range []string{a.machinePath(name), a.removingPath(name)} {
		if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s exists or its removal is incomplete; see nsl list", name)
		}
	}
	return nil
}

// newMachine reserves the name with an unprepared record, has the agent build
// the machine, and makes it the default when there is none or when asked.
func (a *app) newMachine(m *machineRecord, req protocol.Request, stdin io.Reader, timeout time.Duration, makeDefault bool) error {
	manager, err := fileLock(filepath.Join(a.home, "lock"))
	if err != nil {
		return err
	}
	if err := a.checkNameFree(m.Name); err != nil {
		unlock(manager)
		return err
	}
	// The unprepared record reserves the name; remove cleans it up if we stop here.
	err = a.saveMachine(m)
	unlock(manager)
	if err != nil {
		return err
	}
	l, locked, err := a.lockMachine(m)
	if err != nil {
		return err
	}
	defer unlock(l)
	*m = *locked
	if err = a.prepareMachine(m, req, stdin, timeout); err != nil {
		if _, recordErr := os.Lstat(a.machinePath(m.Name)); !errors.Is(recordErr, os.ErrNotExist) {
			return fmt.Errorf("creating %s failed; its record is retained; run nsl remove %s --yes to clean up: %w", m.Name, m.Name, err)
		}
		return fmt.Errorf("creating %s failed; nothing was kept: %w", m.Name, err)
	}
	current, err := a.defaultMachine()
	if err != nil {
		return err
	}
	if current == "" || makeDefault {
		return a.setDefault(m.Name)
	}
	return nil
}

// prepareMachine has the agent build the machine. On failure it removes the
// guest machine or isolated VM before discarding the host recovery record.
// An unconfirmed cleanup retains the identity so remove can retry safely.
func (a *app) prepareMachine(m *machineRecord, req protocol.Request, stdin io.Reader, timeout time.Duration) error {
	v, err := a.machineVM(m, false)
	if err == nil {
		req.Machine, req.ID, req.TimeZone = m.Name, m.ID, hostZone()
		req.Account = &protocol.Account{User: m.User, Group: m.Group, UID: m.UID, GID: m.GID}
		var result protocol.CreateResult
		if err = a.agentJSON(v, req, stdin, timeout, &result); err == nil {
			m.BuildID, m.Prepared = result.BuildID, true
			return a.saveMachine(m)
		}
		if m.Tier == "shared" {
			cleanupErr := a.agentJSON(v, protocol.Request{Op: "remove", Machine: m.Name, ID: m.ID}, nil, time.Minute, nil)
			var agentErr *protocol.Error
			if cleanupErr != nil && (!errors.As(cleanupErr, &agentErr) || agentErr.Code != protocol.CodeUnknownMachine) {
				return errors.Join(err, fmt.Errorf("cleanup was not confirmed: %w", cleanupErr))
			}
		}
	}
	if m.Tier == "isolated" {
		if removeErr := a.removeIsolatedVM(m); removeErr != nil {
			return errors.Join(err, removeErr)
		}
	}
	if removeErr := os.Remove(a.machinePath(m.Name)); removeErr != nil {
		return errors.Join(err, removeErr)
	}
	return err
}

// hostZone is the host's IANA time zone, which machines show as WSL does.
func hostZone() string {
	target, err := os.Readlink("/etc/localtime")
	if err != nil {
		return "Etc/UTC"
	}
	_, zone, ok := strings.Cut(target, "zoneinfo/")
	if !ok || !protocol.ValidZone(zone) {
		return "Etc/UTC"
	}
	return zone
}

func (a *app) requirePrepared(m *machineRecord) error {
	if !m.Prepared {
		return fmt.Errorf("creating %s did not finish; run nsl remove %s --yes", m.Name, m.Name)
	}
	return nil
}

// startMachine starts the VM and the machine and waits for both.
func (a *app) startMachine(m *machineRecord) (*vmRecord, error) {
	if err := a.requirePrepared(m); err != nil {
		return nil, err
	}
	v, err := a.machineVM(m, true)
	if err != nil {
		return nil, err
	}
	idle, err := a.idleTimeout()
	if err != nil {
		return nil, err
	}
	var started protocol.StartResult
	if err = a.agentJSON(v, protocol.Request{Op: "start", Machine: m.Name, ID: m.ID, IdleTimeout: idle}, nil, 90*time.Second, &started); err != nil {
		return nil, err
	}
	// A machine without its desktop still runs commands.
	if err = a.startDesktop(v, m); err != nil {
		fmt.Fprintln(a.err, "nsl: desktop session:", err)
	}
	return v, nil
}

func (a *app) machineCommand(op string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: %s NAME", op)
	}
	m, err := a.machine(args[0])
	if err != nil {
		return err
	}
	switch op {
	case "start":
		_, err = a.startMachine(m)
		return err
	case "default":
		if err = a.requirePrepared(m); err != nil {
			return err
		}
		return a.setDefault(m.Name)
	}
	// stop: a machine in a stopped VM is already stopped.
	v, err := a.vmOf(m)
	if err != nil || v == nil {
		return err
	}
	if state, err := a.vmState(v); err != nil || state != "running" {
		return err
	}
	return a.agentJSON(v, protocol.Request{Op: "stop", Machine: m.Name, ID: m.ID}, nil, 60*time.Second, nil)
}

// statuses asks the running VMs for their machines' states.
func (a *app) statuses(vms []*vmRecord) map[string]protocol.MachineStatus {
	out := map[string]protocol.MachineStatus{}
	for _, v := range vms {
		if state, err := a.vmState(v); err != nil || state != "running" {
			continue
		}
		var list []protocol.MachineStatus
		if a.agentJSON(v, protocol.Request{Op: "machines"}, nil, 10*time.Second, &list) == nil {
			for _, s := range list {
				out[s.Machine] = s
			}
		}
	}
	return out
}

// machineListing is one machine in list, as the table and as JSON.
type machineListing struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Image   string `json:"image"`
	Tier    string `json:"tier"`
	Default bool   `json:"default"`
}

// machineListings reports every owned machine and every unfinished removal.
func (a *app) machineListings(vms []*vmRecord) ([]machineListing, error) {
	out := []machineListing{}
	names, err := a.machineNames()
	if err != nil {
		return nil, err
	}
	removing, _ := filepath.Glob(filepath.Join(a.home, "removing", "*.json"))
	if len(names) == 0 && len(removing) == 0 {
		return out, nil
	}
	current, err := a.defaultMachine()
	if err != nil {
		return nil, err
	}
	statuses := a.statuses(vms)
	for _, name := range names {
		m, err := a.machine(name)
		if err != nil {
			return nil, err
		}
		state := "stopped"
		if s, ok := statuses[name]; ok && s.ID == m.ID {
			state = s.State
		}
		if !m.Prepared {
			state = "incomplete"
		}
		out = append(out, machineListing{Name: name, State: state, Image: m.BuildID, Tier: m.Tier, Default: name == current})
	}
	for _, p := range removing {
		out = append(out, machineListing{Name: strings.TrimSuffix(filepath.Base(p), ".json"), State: "removing"})
	}
	return out, nil
}

func (a *app) listMachines(w io.Writer, vms []*vmRecord) error {
	machines, err := a.machineListings(vms)
	if err != nil {
		return err
	}
	return printMachines(w, machines)
}

func printMachines(w io.Writer, machines []machineListing) error {
	if len(machines) == 0 {
		fmt.Fprintln(w, "No machines; create one with nsl create NAME --distro DISTRO:RELEASE")
		return nil
	}
	t := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(t, "MACHINE\tSTATE\tIMAGE\tTIER\tDEFAULT")
	for _, m := range machines {
		mark := ""
		if m.Default {
			mark = "*"
		}
		fmt.Fprintf(t, "%s\t%s\t%s\t%s\t%s\n", m.Name, m.State, m.Image, m.Tier, mark)
	}
	return t.Flush()
}

// removalRecord reads either the active record or a pending removal. Callers
// recheck its identity after waiting for the machine lock.
func (a *app) removalRecord(name string) (*machineRecord, bool, error) {
	m, err := a.readMachine(a.removingPath(name), name)
	if errors.Is(err, os.ErrNotExist) {
		m, err = a.machine(name)
		return m, false, err
	}
	return m, err == nil, err
}

// reserveRemoval holds the manager lock only while moving the record. The
// caller already holds the machine lock and keeps it until removal finishes.
func (a *app) reserveRemoval(expected *machineRecord) (*machineRecord, error) {
	manager, err := fileLock(filepath.Join(a.home, "lock"))
	if err != nil {
		return nil, err
	}
	defer unlock(manager)
	m, pending, err := a.removalRecord(expected.Name)
	if err != nil {
		return nil, err
	}
	if m.ID != expected.ID {
		return nil, errors.New(expected.Name + " was replaced while waiting; retry")
	}
	if !pending {
		if err = os.Rename(a.machinePath(m.Name), a.removingPath(m.Name)); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// remove previews, then permanently removes a stopped machine. The record
// moves to removing/ first, so an interrupted removal resumes.
func (a *app) remove(args []string) error {
	if len(args) == 0 || !protocol.ValidName(args[0]) {
		return errors.New("usage: remove NAME [--yes]")
	}
	name := args[0]
	fs := flag.NewFlagSet("remove", flag.ContinueOnError)
	fs.SetOutput(a.err)
	yes := fs.Bool("yes", false, "permanently remove the stopped machine")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: remove NAME [--yes]")
	}
	if err := a.initMachines(); err != nil {
		return err
	}
	m, _, err := a.removalRecord(name)
	if err != nil {
		return err
	}
	if !*yes {
		fmt.Fprintf(a.out, "This permanently deletes machine %s (%s): its packages, services and home.\n", name, m.BuildID)
		entries, err := a.menuEntryCount(m)
		if err != nil {
			return err
		}
		if entries != 0 {
			if entries == 1 {
				fmt.Fprintln(a.out, "Its 1 menu entry is removed too.")
			} else {
				fmt.Fprintf(a.out, "Its %d menu entries are removed too.\n", entries)
			}
		}
		fmt.Fprintf(a.out, "Host files under /mnt/host are not touched. Run nsl remove %s --yes to proceed.\n", name)
		return nil
	}
	// Never wait for a machine while holding the manager lock: creation needs
	// the manager to create its VM while it holds this same machine lock.
	l, err := fileLock(filepath.Join(a.machinesDir(), "."+name+".lock"))
	if err != nil {
		return err
	}
	defer unlock(l)
	m, err = a.reserveRemoval(m)
	if err != nil {
		return err
	}
	tombstone := a.removingPath(name)
	if m.Tier == "isolated" {
		// The machine's VM holds nothing else, so it goes with the machine.
		err = a.removeIsolatedVM(m)
	} else {
		var v *vmRecord
		v, err = a.runningVM(false)
		if err == nil {
			err = a.stopHelper(desktopUnit(v, name), desktopDescription(v, name))
		}
		if err != nil {
			return fmt.Errorf("removal of %s is pending; retry nsl remove %s --yes: %w", name, name, err)
		}
		err = a.agentJSON(v, protocol.Request{Op: "remove", Machine: name, ID: m.ID}, nil, 10*time.Minute, nil)
	}
	var agentErr *protocol.Error
	if err != nil && (!errors.As(err, &agentErr) || agentErr.Code != protocol.CodeUnknownMachine) {
		if errors.As(err, &agentErr) && agentErr.Code == protocol.CodeBusy {
			// Still running: put the record back so the machine stays usable.
			if renameErr := os.Rename(tombstone, a.machinePath(name)); renameErr != nil {
				return errors.Join(err, renameErr)
			}
			return fmt.Errorf("stop %s first: %w", name, err)
		}
		return fmt.Errorf("removal of %s is pending; retry nsl remove %s --yes: %w", name, name, err)
	}
	if current, _ := a.defaultMachine(); current == name {
		if err = a.setDefault(""); err != nil {
			return err
		}
	}
	if err = os.RemoveAll(a.sshDir(name)); err != nil {
		return err
	}
	if err = a.removeMenuEntries(m); err != nil {
		return err
	}
	if err = os.Remove(tombstone); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "Removed %s\n", name)
	return nil
}

// removeIsolatedVM stops an isolated machine's VM and deletes it with its
// disks. The directory is renamed first, so an interrupted removal resumes.
func (a *app) removeIsolatedVM(m *machineRecord) error {
	dir, gone := a.isolatedVMDir(m.Name), filepath.Join(a.isolatedDir(), ".removing-"+m.Name)
	v, err := a.loadVMAt(dir)
	if err != nil {
		return err
	}
	if v != nil {
		if v.Machine.ID != m.ID {
			return fmt.Errorf("%s belongs to another machine; inspect it before removing", dir)
		}
		l, v, err := a.lockVM(v)
		if err != nil {
			return err
		}
		defer unlock(l)
		if err = a.requireIsolatedStopped(v, m); err != nil {
			return err
		}
		if err = a.stopVM(v); err != nil {
			return err
		}
		if err = os.Rename(dir, gone); err != nil {
			return err
		}
	}
	return os.RemoveAll(gone)
}

// requireIsolatedStopped checks destructive removal independently of the
// best-effort status listing. The caller holds the VM lock.
func (a *app) requireIsolatedStopped(v *vmRecord, m *machineRecord) error {
	state, err := a.vmState(v)
	if err != nil {
		return err
	}
	if state == "stopped" || state == "failed" {
		return nil
	}
	if state != "running" {
		return fmt.Errorf("the VM of %s is %s; retry after it stops", m.Name, state)
	}
	var statuses []protocol.MachineStatus
	if err = a.agentJSON(v, protocol.Request{Op: "machines"}, nil, 10*time.Second, &statuses); err != nil {
		return fmt.Errorf("checking whether %s is stopped: %w", m.Name, err)
	}
	for _, status := range statuses {
		if status.Machine != m.Name {
			continue
		}
		if status.ID != m.ID {
			return fmt.Errorf("%s in its VM has another ID; refusing removal", m.Name)
		}
		if status.State != "stopped" {
			return &protocol.Error{Code: protocol.CodeBusy, Message: m.Name + " is " + status.State + "; stop it first"}
		}
		return nil
	}
	// Failed creation can leave an empty VM with no published machine.
	if !m.Prepared && len(statuses) == 0 {
		return nil
	}
	return fmt.Errorf("%s is missing from its VM's status report; refusing removal", m.Name)
}

// translate maps a host directory to its machine path under /mnt/host,
// matching ancestors by device and inode so that bind-mount and symlink
// aliases translate.
func translate(dir string, shares []protocol.Share) (string, bool) {
	rest := ""
	for current := filepath.Clean(dir); ; current = filepath.Dir(current) {
		for _, s := range shares {
			if sameFile(current, s.Source) {
				return filepath.Join("/mnt/host"+s.Source, rest), true
			}
		}
		if current == "/" || current == "." {
			return "", false
		}
		rest = filepath.Join(filepath.Base(current), rest)
	}
}

var hostFileSchemePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)

// parseHostFiles parses CODE:BEFORE:AFTER. It keeps the decimal counts bounded
// to the same six-digit size used by desktop launchers.
func parseHostFiles(value string) (code string, before, after int, err error) {
	parts := strings.Split(value, ":")
	if len(parts) != 3 || len(parts[1]) == 0 || len(parts[1]) > 6 || len(parts[2]) == 0 || len(parts[2]) > 6 {
		return "", 0, 0, fmt.Errorf("bad --host-files value %q", value)
	}
	if len(parts[0]) != 1 || !strings.ContainsRune("fFuU", rune(parts[0][0])) {
		return "", 0, 0, fmt.Errorf("bad --host-files value %q", value)
	}
	for _, count := range parts[1:] {
		for i := 0; i < len(count); i++ {
			if count[i] < '0' || count[i] > '9' {
				return "", 0, 0, fmt.Errorf("bad --host-files value %q", value)
			}
		}
	}
	before, err = strconv.Atoi(parts[1])
	if err != nil {
		return "", 0, 0, fmt.Errorf("bad --host-files value %q", value)
	}
	after, err = strconv.Atoi(parts[2])
	if err != nil {
		return "", 0, 0, fmt.Errorf("bad --host-files value %q", value)
	}
	if before < 1 {
		return "", 0, 0, fmt.Errorf("bad --host-files value %q: BEFORE must be at least 1", value)
	}
	return parts[0], before, after, nil
}

func resolveHostFilePath(path, cwd string) (string, error) {
	if !filepath.IsAbs(path) {
		if cwd == "" {
			return "", errors.New("relative host path has no working directory")
		}
		path = cwd + "/" + path
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	trimmed := strings.TrimRight(path, "/")
	if trimmed == "" {
		trimmed = "/"
	}
	if _, lstatErr := os.Lstat(trimmed); lstatErr == nil {
		return "", errors.New("host path is a symlink to a missing file")
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return "", lstatErr
	}

	lastSlash := strings.LastIndex(trimmed, "/")
	last := trimmed
	parent := ""
	if lastSlash >= 0 {
		last = trimmed[lastSlash+1:]
		parent = trimmed[:lastSlash]
	}
	if last == "" || last == "." || last == ".." {
		return "", errors.New("host path has no file name")
	}
	if parent == "" {
		parent = "/"
	}
	resolvedParent, err := filepath.EvalSymlinks(parent)
	if err == nil {
		return filepath.Join(resolvedParent, last), nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return "", errors.New("host parent does not exist")
	}
	return "", err
}

// translateHostFiles translates argv's marked file slice without starting a
// machine. It is intentionally pure except for file/ancestor stat checks.
func translateHostFiles(argv []string, code string, before, after int, cwd string, shares []protocol.Share, isolated bool) ([]string, error) {
	if before < 1 {
		return nil, errors.New("--host-files BEFORE must be at least 1")
	}
	if len(argv) < before+after {
		return nil, errors.New("--host-files marks arguments outside argv")
	}
	end := len(argv) - after
	if end < before {
		return nil, errors.New("--host-files marks arguments outside argv")
	}
	files := argv[before:end]
	if (code == "f" || code == "u") && len(files) > 1 {
		return nil, fmt.Errorf("--host-files %s accepts at most one file", code)
	}
	if isolated && len(files) != 0 {
		return nil, errors.New("isolated machines cannot receive host files")
	}
	translated := append([]string{}, argv[:before]...)
	for _, arg := range files {
		var result string
		switch code {
		case "u", "U":
			if hostFileSchemePattern.MatchString(arg) {
				parsed, err := url.Parse(arg)
				if err != nil {
					return nil, fmt.Errorf("invalid host file URL %q: %w", arg, err)
				}
				if !strings.EqualFold(parsed.Scheme, "file") {
					result = arg
					break
				}
				if parsed.User != nil || (parsed.Host != "" && !strings.EqualFold(parsed.Host, "localhost")) {
					return nil, fmt.Errorf("file: URL has another host: %s", arg)
				}
				if parsed.Opaque != "" || parsed.Path == "" || !filepath.IsAbs(parsed.Path) {
					return nil, fmt.Errorf("file: URL is not an absolute file URL: %s", arg)
				}
				resolved, err := resolveHostFilePath(parsed.Path, "")
				if err != nil {
					return nil, fmt.Errorf("cannot resolve file URL path %s: %w", parsed.Path, err)
				}
				machinePath, ok := translate(resolved, shares)
				if !ok {
					return nil, fmt.Errorf("%s is not in a shared host tree", parsed.Path)
				}
				if !strings.HasPrefix(machinePath, "/mnt/host/") {
					return nil, fmt.Errorf("translated file URL is outside /mnt/host: %s", machinePath)
				}
				output := &url.URL{Scheme: "file", Path: machinePath, RawQuery: parsed.RawQuery}
				output.Fragment = parsed.Fragment
				output.RawFragment = parsed.RawFragment
				result = output.String()
				if !strings.HasPrefix(result, "file:///mnt/host/") {
					return nil, fmt.Errorf("translated file URL is outside /mnt/host: %s", result)
				}
				break
			}
			fallthrough
		case "f", "F":
			path, err := resolveHostFilePath(arg, cwd)
			if err != nil {
				return nil, fmt.Errorf("cannot resolve host path %s: %w", arg, err)
			}
			machinePath, ok := translate(path, shares)
			if !ok {
				return nil, fmt.Errorf("%s is outside the shared host trees", arg)
			}
			result = machinePath
		}
		translated = append(translated, result)
	}
	translated = append(translated, argv[end:]...)
	return translated, nil
}

func isTerminal(v any) bool {
	f, ok := v.(*os.File)
	if !ok {
		return false
	}
	_, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	return err == nil
}

// forwardedEnv is the host environment a command receives: terminal and locale.
func forwardedEnv() map[string]string {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if k == "TERM" || k == "COLORTERM" || k == "LANG" || k == "LANGUAGE" || (strings.HasPrefix(k, "LC_") && strings.Trim(k[3:], "ABCDEFGHIJKLMNOPQRSTUVWXYZ") == "" && len(k) > 3) {
			if len(v) <= 256 && !strings.ContainsAny(v, "\x00\n") {
				env[k] = v
			}
		}
	}
	return env
}

// run executes argv in a machine, or a login shell when shell is set.
func (a *app) run(args []string, shell bool) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(a.err)
	name := fs.String("m", "", "machine name (default: the default machine)")
	root := fs.Bool("root", false, "run as machine root")
	cd := fs.String("cd", "", "absolute machine directory")
	var hostFilesFlag *string
	if !shell {
		hostFilesFlag = fs.String("host-files", "", "host files or URLs: CODE:BEFORE:AFTER")
	}
	if shell {
		fs = flag.NewFlagSet("nsl", flag.ContinueOnError)
		fs.SetOutput(a.err)
		name = fs.String("m", "", "machine name")
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	argv := fs.Args()
	if shell != (len(argv) == 0) {
		if shell {
			return errors.New("unexpected arguments; use nsl run to run a command")
		}
		return errors.New("usage: run [-m NAME] [--root] [--cd PATH] [--host-files CODE:BEFORE:AFTER] COMMAND [ARGS...]")
	}
	if *cd != "" && !filepath.IsAbs(*cd) {
		return errors.New("--cd takes an absolute machine path")
	}
	if *name == "" {
		current, err := a.defaultMachine()
		if err != nil {
			return err
		}
		if current == "" {
			var w strings.Builder
			_ = a.listMachines(&w, nil)
			return errors.New("there is no default machine; use -m NAME or nsl default NAME\n" + w.String())
		}
		*name = current
	}
	m, err := a.machine(*name)
	if err != nil {
		return err
	}
	if hostFilesFlag != nil && *hostFilesFlag != "" {
		code, before, after, err := parseHostFiles(*hostFilesFlag)
		if err != nil {
			return err
		}
		shares, err := a.hostShares()
		if err != nil {
			return err
		}
		cwd, err := os.Getwd()
		if err != nil {
			cwd = ""
		}
		argv, err = translateHostFiles(argv, code, before, after, cwd, shares, m.Tier == "isolated")
		if err != nil {
			return err
		}
	}
	directory := *cd
	if directory == "" {
		shares, err := a.hostShares()
		if err != nil {
			return err
		}
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		// An isolated machine sees no host files, so nothing translates.
		translated, ok := translate(cwd, shares)
		switch {
		case ok && m.Tier == "shared":
			directory = translated
		case shell:
			fmt.Fprintf(a.err, "nsl: %s is not shared with %s; starting in the home directory\n", cwd, m.Name)
		default:
			return fmt.Errorf("%s is not shared with %s; use --cd to choose a machine directory", cwd, m.Name)
		}
	}
	if shell {
		// The account's login shell, from passwd, which systemd puts in $SHELL.
		argv = []string{"/bin/sh", "-c", `exec "${SHELL:-/bin/sh}" -l`}
	}
	v, err := a.startMachine(m)
	if err != nil {
		return err
	}
	idle, err := a.idleTimeout()
	if err != nil {
		return err
	}
	tty := isTerminal(a.in) && isTerminal(a.out)
	encoded, err := protocol.Encode(protocol.Request{Protocol: protocol.Version, Op: "run", Machine: m.Name, ID: m.ID, Argv: argv,
		Directory: directory, Root: *root, TTY: tty, Env: forwardedEnv(), IdleTimeout: idle})
	if err != nil {
		return err
	}
	return a.call(a.in, a.out, "ssh", append(a.sshArgs(v, tty), encoded)...)
}
