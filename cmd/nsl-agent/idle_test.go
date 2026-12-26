package main

import (
	"errors"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/frostyard/nsl/internal/protocol"
	"golang.org/x/sys/unix"
)

func idleAgent(t *testing.T, timeout string) (*testAgent, *idleMonitor, *time.Time) {
	t.Helper()
	ta := newTestAgent(t, "shared")
	for _, name := range []string{"debian", "fedora"} {
		ta.addMachine(t, name, machineID)
		ta.sys.units[unitOf(name)] = "active"
	}
	ta.sys.managers = map[string]*fakeManager{"debian": {system: "running"}, "fedora": {system: "running"}}
	os.MkdirAll(ta.root+runtimeDir, 0755)
	os.WriteFile(ta.root+runtimeDir+"/idle-timeout", []byte(timeout+"\n"), 0644)
	os.MkdirAll(ta.root+"/proc/net", 0755)
	os.WriteFile(ta.root+"/proc/net/unix", []byte("Num       RefCount Protocol Flags    Type St Inode Path\n"), 0644)
	clock := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
	m := &idleMonitor{a: ta.agent, now: func() time.Time { return clock }, idleSince: map[string]time.Time{}, busy: clock}
	return ta, m, &clock
}

func touch(t *testing.T, path string, when time.Time) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	os.Chtimes(path, when, when)
}

func TestIdleMachinesStop(t *testing.T) {
	ta, m, clock := idleAgent(t, "1")
	began := *clock
	m.step()
	ta.sys.managers["debian"].sessions = 1
	*clock = began.Add(61 * time.Second)
	m.step()
	if ta.sys.units[unitOf("fedora")] != "inactive" || ta.sys.units[unitOf("debian")] != "active" {
		t.Fatal("stopped the wrong machines:", ta.sys.units)
	}
	// A start or run restarts the idle clock.
	ta.sys.managers["debian"].sessions = 0
	os.MkdirAll(ta.root+activityDir, 0755)
	touch(t, ta.root+activityDir+"/debian", began.Add(100*time.Second))
	*clock = began.Add(130 * time.Second)
	m.step()
	if ta.sys.units[unitOf("debian")] != "active" {
		t.Fatal("stopped a machine used 30 s ago")
	}
	// A connected Waypipe client keeps the machine running.
	os.WriteFile(ta.root+"/proc/net/unix", []byte("Num       RefCount Protocol Flags    Type St Inode Path\n"+
		"0000000000000000: 00000002 00000000 00010000 0001 01 100 /run/nsl/desktop/debian/wayland-0\n"+
		"0000000000000000: 00000003 00000000 00000000 0001 03 101 /run/nsl/desktop/debian/wayland-0\n"), 0644)
	*clock = began.Add(300 * time.Second)
	m.step()
	if ta.sys.units[unitOf("debian")] != "active" {
		t.Fatal("stopped a machine with a GUI client")
	}
	os.WriteFile(ta.root+"/proc/net/unix", []byte("Num       RefCount Protocol Flags    Type St Inode Path\n"+
		"0000000000000000: 00000002 00000000 00010000 0001 01 100 /run/nsl/desktop/debian/wayland-0\n"), 0644)
	// A lifecycle operation in progress defers the decision.
	release, _ := ta.lockMachine("debian", 0)
	*clock = began.Add(400 * time.Second)
	m.step()
	if ta.sys.units[unitOf("debian")] != "active" {
		t.Fatal("stopped a machine held by another operation")
	}
	release()
	*clock = began.Add(361*time.Second + 300*time.Second)
	m.step()
	if ta.sys.units[unitOf("debian")] != "inactive" || !strings.Contains(ta.errors(), "stopping debian") {
		t.Fatal("kept an idle machine", ta.sys.units)
	}
}

func TestIdleTimeoutZeroKeepsMachines(t *testing.T) {
	for _, timeout := range []string{"0", "garbage"} {
		ta, m, clock := idleAgent(t, timeout)
		m.step()
		*clock = clock.Add(48 * time.Hour)
		m.step()
		if ta.sys.units[unitOf("debian")] != "active" || ta.r.ran("systemctl", "poweroff") != 0 {
			t.Fatal(timeout, ta.sys.units)
		}
	}
}

// Idle stop is only for a machine with no sessions and no clients, so one that
// cannot be asked keeps running (docs/specs/vm-image.md#machines). The machine
// is asked once without its lock and again under it, and either may fail alone.
func TestUnknownActivityKeepsMachines(t *testing.T) {
	for name, breakIt := range map[string]func(*testAgent) error{
		"sessions": func(*testAgent) error { return errors.New("bus timeout") },
		// Sessions are asked first, so this read of the clients fails.
		"clients": func(ta *testAgent) error { return os.Remove(ta.root + "/proc/net/unix") },
	} {
		for check, underLock := range map[string]bool{"first check": false, "recheck under lock": true} {
			t.Run(name+" "+check, func(t *testing.T) {
				ta, m, clock := idleAgent(t, "1")
				clients, err := os.ReadFile(ta.root + "/proc/net/unix")
				if err != nil {
					t.Fatal(err)
				}
				broken := false
				ta.sys.managers["debian"].probe = func() error {
					os.WriteFile(ta.root+"/proc/net/unix", clients, 0644)
					release, err := ta.lockMachine("debian", 0)
					if err == nil {
						release()
					}
					if (err != nil) != underLock {
						return nil
					}
					broken = true
					return breakIt(ta)
				}
				for range 3 {
					if err := m.step(); err != nil {
						t.Fatal(err)
					}
					*clock = clock.Add(2 * time.Minute)
				}
				if !broken {
					t.Fatal("never reached the", check)
				}
				if ta.sys.units[unitOf("debian")] != "active" {
					t.Fatal("stopped a machine whose activity is unknown")
				}
			})
		}
	}
}

func TestIdleVMPowersOff(t *testing.T) {
	ta, m, clock := idleAgent(t, "0")
	for _, name := range []string{"debian", "fedora"} {
		ta.sys.units[unitOf(name)] = "inactive"
	}
	began := *clock
	lock := ta.root + requestsLock
	touch(t, lock, began.Add(-time.Hour))
	*clock = began.Add(30 * time.Second)
	m.step()
	if ta.r.ran("systemctl", "poweroff") != 0 {
		t.Fatal("powered off within the grace period")
	}
	// A request in flight keeps the VM, and the grace starts again after it.
	held, _ := os.Open(lock)
	unix.Flock(int(held.Fd()), unix.LOCK_SH)
	*clock = began.Add(61 * time.Second)
	m.step()
	held.Close()
	*clock = began.Add(100 * time.Second)
	m.step()
	if ta.r.ran("systemctl", "poweroff") != 0 {
		t.Fatal("powered off during or just after a request")
	}
	// So does a recent request.
	touch(t, lock, began.Add(150*time.Second))
	*clock = began.Add(200 * time.Second)
	m.step()
	if ta.r.ran("systemctl", "poweroff") != 0 {
		t.Fatal("powered off 50 s after a request")
	}
	*clock = began.Add(211 * time.Second)
	m.step()
	if ta.r.ran("systemctl", "poweroff", "--no-block") != 1 || m.off == nil {
		t.Fatal("kept an idle VM")
	}
	// The lock stays held, so new requests wait for the VM to go.
	probe, _ := os.Open(lock)
	defer probe.Close()
	if err := unix.Flock(int(probe.Fd()), unix.LOCK_SH|unix.LOCK_NB); err == nil {
		t.Fatal("released the requests lock while powering off")
	}
	m.step()
	if ta.r.ran("systemctl", "poweroff") != 1 {
		t.Fatal("powered off twice")
	}
}

func TestRunningMachineKeepsTheVM(t *testing.T) {
	ta, m, clock := idleAgent(t, "0")
	touch(t, ta.root+requestsLock, clock.Add(-time.Hour))
	*clock = clock.Add(time.Hour)
	m.step()
	if ta.r.ran("systemctl", "poweroff") != 0 {
		t.Fatal("powered off with machines running")
	}
}

// Inspect the request lock from inside a real handler, after forcing collection.
// Embedding the fake system keeps its other lifecycle behavior unchanged.
type requestLockSystem struct {
	system
	check func()
	fail  bool
}

func (s *requestLockSystem) UnitState(unit string) (string, error) {
	s.check()
	if s.fail {
		return "", errors.New("injected status failure")
	}
	return s.system.UnitState(unit)
}

func TestRequestLockSurvivesGCUntilHandlerReturns(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(strconv.FormatBool(fail), func(t *testing.T) {
			ta := newTestAgent(t, "shared")
			ta.addMachine(t, "debian", machineID)
			checked := false
			ta.agent.sys = &requestLockSystem{system: ta.sys, fail: fail, check: func() {
				probe, err := os.Open(ta.path(requestsLock))
				if err != nil {
					t.Fatal(err)
				}
				defer probe.Close()
				for range 5 {
					runtime.GC()
					runtime.Gosched()
					if err := unix.Flock(int(probe.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != unix.EWOULDBLOCK {
						t.Fatalf("request lock lost during handler: %v", err)
					}
				}
				checked = true
			}}
			_, err := ta.handle(request(t, protocol.Request{Op: "stop", Machine: "debian", ID: machineID}))
			if (err != nil) != fail || !checked {
				t.Fatalf("handler error=%v, checked=%v", err, checked)
			}
			probe, err := os.Open(ta.path(requestsLock))
			if err != nil {
				t.Fatal(err)
			}
			defer probe.Close()
			if err := unix.Flock(int(probe.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
				t.Fatal("request lock retained after handler returned:", err)
			}
		})
	}
}
