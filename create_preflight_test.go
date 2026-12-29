package main

import (
	"errors"
	"os"
	"strings"
	"testing"
)

const (
	missingKVM  = "not a member of kvm; sign in at the computer on a host that grants local access, or join the kvm group for SSH (ask an administrator to run: sudo usermod -aG kvm 'u'; then retry nsl; no new login needed)"
	oldSystemd  = "systemd 259 or newer (systemd-vmspawn is from systemd 258)"
	prerequisit = "missing VM prerequisite: "
)

func breakHost(f *fakeRunner, fault string) {
	switch fault {
	case "kvm":
		f.kvmGroup, f.accountGroups = "kvm:x:993:other\n", "1000 1993\n"
	case "systemd":
		f.vmspawnVersion = "systemd 258 (258.1-1.fc43)"
	}
}

func fixHost(f *fakeRunner) {
	f.kvmGroup, f.accountGroups, f.vmspawnVersion = "kvm:x:993:u\n", "1000 993\n", "systemd 262 (262-1)"
}

func TestCreateChecksVMPrerequisitesBeforeDownloading(t *testing.T) {
	for _, isolated := range []bool{false, true} {
		for fault, want := range map[string]string{"kvm": missingKVM, "systemd": oldSystemd} {
			name := fault + "/shared"
			args := []string{"create", "dev", "--distro", "debian:13"}
			if isolated {
				name, args = fault+"/isolated", append(args, "--isolated")
			}
			t.Run(name, func(t *testing.T) {
				d, c, runner := newDeliveryFixture(t)
				a := c.app
				breakHost(runner, fault)
				err := a.execute(args)
				if err == nil || !strings.HasPrefix(err.Error(), prerequisit) || !strings.Contains(err.Error(), want) {
					t.Fatal(err)
				}
				if d.requests != 0 {
					t.Fatalf("made %d registry requests", d.requests)
				}
				if _, err := os.Lstat(a.machinePath("dev")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("kept a machine record:", err)
				}
				if v, err := a.loadVM(); v != nil || err != nil {
					t.Fatal("made a shared VM record:", v, err)
				}
				if entries, _ := os.ReadDir(a.isolatedDir()); len(entries) != 0 {
					t.Fatal("made an isolated VM record:", entries)
				}
				if runner.ran("systemd-run") != 0 {
					t.Fatal("launched a VM")
				}
				// Fixing the host lets the same command succeed.
				fixHost(runner)
				if err := a.execute(args); err != nil {
					t.Fatal(err)
				}
				if d.requests == 0 {
					t.Fatal("did not download after the retry")
				}
				if _, err := a.machine("dev"); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

func TestCreateWithARunningSharedVMNeedsNoLaunchButIsolatedDoes(t *testing.T) {
	d, c, runner := newDeliveryFixture(t)
	a := c.app
	image, digest := localImage(t, "vm image")
	if err := a.execute([]string{"update", "--image", image, "--digest", digest}); err != nil {
		t.Fatal(err)
	}
	v, err := a.loadVM()
	if err != nil {
		t.Fatal(err)
	}
	runner.vm = v
	if _, err = a.runningVM(true); err != nil {
		t.Fatal(err)
	}
	breakHost(runner, "kvm")
	launches := runner.ran("systemd-run")
	// The running shared VM needs no launch, so the missing group is no obstacle.
	if err := a.execute([]string{"create", "shared", "--distro", "debian:13"}); err != nil {
		t.Fatal(err)
	}
	if runner.ran("systemd-run") != launches {
		t.Fatal("launched the running VM again")
	}
	// An isolated machine always needs a launch on the same host.
	before := d.requests
	err = a.execute([]string{"create", "iso", "--distro", "debian:13", "--isolated"})
	if err == nil || !strings.HasPrefix(err.Error(), prerequisit) || !strings.Contains(err.Error(), missingKVM) {
		t.Fatal(err)
	}
	if d.requests != before {
		t.Fatal("downloaded for a refused isolated create")
	}
	if _, err := os.Lstat(a.machinePath("iso")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("kept a record:", err)
	}
}

func TestLaunchKeepsItsPrerequisiteChecksAfterAPassedPreflight(t *testing.T) {
	for fault, want := range map[string]string{"kvm": missingKVM, "systemd": oldSystemd} {
		t.Run(fault, func(t *testing.T) {
			a, f := testApp(t)
			image, digest := localImage(t, "vm image")
			if err := a.execute([]string{"update", "--image", image, "--digest", digest}); err != nil {
				t.Fatal(err)
			}
			v, err := a.loadVM()
			if err != nil {
				t.Fatal(err)
			}
			if err = a.preflightCreate(false); err != nil {
				t.Fatal(err)
			}
			breakHost(f, fault)
			err = a.launchVM(v, "inactive", true)
			if err == nil || !strings.HasPrefix(err.Error(), prerequisit) || !strings.Contains(err.Error(), want) {
				t.Fatal(err)
			}
			if f.ran("systemd-run") != 0 {
				t.Fatal("launched the VM")
			}
		})
	}
}

func TestCreateValidatesSelectorBeforePrerequisitesAndDownloads(t *testing.T) {
	pin := "@sha256:" + strings.Repeat("A", 64)
	for _, sel := range []string{"debian", "debian:13@sha256:abc", "debian:13" + pin} {
		for _, isolated := range []bool{false, true} {
			d, c, runner := newDeliveryFixture(t)
			breakHost(runner, "kvm")
			args := []string{"create", "dev", "--distro", sel}
			if isolated {
				args = append(args, "--isolated")
			}
			err := c.app.execute(args)
			if err == nil || err.Error() != "expected DISTRO:RELEASE[@sha256:HEX]" {
				t.Fatalf("%q: %v", sel, err)
			}
			if d.requests != 0 {
				t.Fatalf("%q: made %d registry requests", sel, d.requests)
			}
		}
	}
}

// occupy makes name owned by an active record, an unprepared one or an
// unfinished removal.
func occupy(t *testing.T, a *app, name, kind string) {
	t.Helper()
	if err := a.initMachines(); err != nil {
		t.Fatal(err)
	}
	m := &machineRecord{Schema: 1, Name: name, ID: randomID(), Tier: "shared", User: "u", Group: "u", UID: a.uid, GID: a.gid, Image: strings.Repeat("a", 64), Prepared: kind == "active"}
	if err := a.saveMachine(m); err != nil {
		t.Fatal(err)
	}
	if kind == "removing" {
		if err := os.Rename(a.machinePath(name), a.removingPath(name)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCreateRejectsAnOccupiedNameBeforeAnyImageWork(t *testing.T) {
	inputs := map[string][]string{
		"ordinary": {"--distro", "debian:13"},
		"isolated": {"--distro", "debian:13", "--isolated"},
		"offline":  {"--distro", "debian:13", "--offline"},
		"local":    nil,
	}
	for input, extra := range inputs {
		for _, kind := range []string{"active", "incomplete", "removing"} {
			t.Run(input+"/"+kind, func(t *testing.T) {
				d, c, runner := newDeliveryFixture(t)
				a := c.app
				extra := extra
				if extra == nil {
					extra = machineImage(t, "rootfs")
				}
				occupy(t, a, "dev", kind)
				if err := a.setDefault("other"); err != nil {
					t.Fatal(err)
				}
				record, _ := os.ReadFile(a.machinePath("dev"))
				before := len(runner.calls)
				images, _ := os.ReadDir(a.machineImages())
				err := a.execute(append([]string{"create", "dev"}, extra...))
				if err == nil || err.Error() != "dev exists or its removal is incomplete; see nsl list" {
					t.Fatal(err)
				}
				if d.requests != 0 || len(runner.calls) != before || len(runner.requests) != 0 {
					t.Fatalf("did work: %d registry requests, %d runner calls, %d agent requests", d.requests, len(runner.calls)-before, len(runner.requests))
				}
				if after, _ := os.ReadDir(a.machineImages()); len(after) != len(images) {
					t.Fatal("cached an image:", after)
				}
				if kind != "removing" {
					if now, _ := os.ReadFile(a.machinePath("dev")); string(now) != string(record) {
						t.Fatal("changed the record")
					}
				}
				if current, _ := a.defaultMachine(); current != "other" {
					t.Fatal("changed the default:", current)
				}
			})
		}
	}
}

func TestCreateNameCheckKeepsValidationPrecedence(t *testing.T) {
	d, c, runner := newDeliveryFixture(t)
	a := c.app
	occupy(t, a, "dev", "active")
	breakHost(runner, "kvm")
	// A bad selector is reported before the occupied name.
	if err := a.execute([]string{"create", "dev", "--distro", "debian"}); err == nil || strings.Contains(err.Error(), "exists") {
		t.Fatal(err)
	}
	// The occupied name is reported before the missing VM prerequisite.
	if err := a.execute([]string{"create", "dev", "--distro", "debian:13"}); err == nil || strings.Contains(err.Error(), prerequisit) || !strings.Contains(err.Error(), "exists") {
		t.Fatal(err)
	}
	if d.requests != 0 {
		t.Fatal("made registry requests")
	}
}

func TestCreateFreeNameStillSucceeds(t *testing.T) {
	d, c, _ := newDeliveryFixture(t)
	a := c.app
	if err := a.execute([]string{"create", "dev", "--distro", "debian:13"}); err != nil {
		t.Fatal(err)
	}
	if d.requests == 0 {
		t.Fatal("did not fetch")
	}
	if m, err := a.machine("dev"); err != nil || !m.Prepared {
		t.Fatal(m, err)
	}
}

func TestCreateLateCollisionIsCaughtAtTheLockedCheck(t *testing.T) {
	d, c, runner := newDeliveryFixture(t)
	a := c.app
	verify := c.verify
	// Another process takes the name while create fetches, after the early check.
	c.verify = func(b, sig []byte) error {
		if _, err := os.Lstat(a.machinePath("dev")); errors.Is(err, os.ErrNotExist) {
			occupy(t, a, "dev", "active")
		}
		return verify(b, sig)
	}
	err := a.execute([]string{"create", "dev", "--distro", "debian:13"})
	if err == nil || err.Error() != "dev exists or its removal is incomplete; see nsl list" {
		t.Fatal(err)
	}
	if d.requests == 0 {
		t.Fatal("the early check should have passed and fetched")
	}
	for _, r := range runner.requests {
		if r.Op == "create" {
			t.Fatal("asked the agent to create over the winner")
		}
	}
	if m, err := a.machine("dev"); err != nil || !m.Prepared || m.Image != strings.Repeat("a", 64) {
		t.Fatal("changed the winner's record:", m, err)
	}
}
