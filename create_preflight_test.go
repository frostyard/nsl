package main

import (
	"errors"
	"os"
	"strings"
	"testing"
)

const (
	missingKVM  = "kvm group membership (ask an administrator to run: sudo usermod -aG kvm 'u'; then retry nsl; no new login needed)"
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
				if err == nil || err.Error() != prerequisit+want {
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
	if err == nil || err.Error() != prerequisit+missingKVM {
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
