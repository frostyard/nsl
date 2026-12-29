package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	systemNSL     = "/usr/bin/nsl"
	brewUninstall = "brew uninstall --cask frostyard/tap/nsl"
)

// reportNSLCopies is informational: installing two copies is not a failure
// of the host prerequisites. Check the cask path even if it is off PATH.
func (a *app) reportNSLCopies() {
	if _, err := exec.LookPath(filepath.Join(a.hostRoot, systemNSL)); err != nil {
		return
	}
	for _, prefix := range []string{os.Getenv("HOMEBREW_PREFIX"), "/home/linuxbrew/.linuxbrew"} {
		if !filepath.IsAbs(prefix) {
			continue
		}
		brew := filepath.Join(prefix, "bin", "nsl")
		if _, err := exec.LookPath(brew); err != nil {
			continue
		}
		fmt.Fprintf(a.out, "nsl system copy: %s\nnsl Homebrew copy: %s\n", systemNSL, brew)
		if winner, err := exec.LookPath("nsl"); err == nil {
			fmt.Fprintln(a.out, "nsl on PATH:", winner)
		} else {
			fmt.Fprintln(a.out, "nsl on PATH:", err)
		}
		fmt.Fprintf(a.out, "To switch to the system copy, run %s migrate-to-system, then %s.\n", systemNSL, brewUninstall)
		return
	}
}

// migrateToSystem hands off one user's existing state without changing it.
// Stop the transient units rather than editing their commands; the next
// start creates them using the running binary. Desktop units bind to their VM.
func (a *app) migrateToSystem() error {
	if _, err := exec.LookPath(filepath.Join(a.hostRoot, systemNSL)); err != nil {
		return fmt.Errorf("install an executable system copy at %s before migrating: %w", systemNSL, err)
	}
	if err := a.stopVMs(func(v *vmRecord) error {
		if err := a.stopVM(v); err != nil {
			return err
		}
		return a.stopHelper(portsUnit(v), portsDescription(v))
	}); err != nil {
		return err
	}
	if err := a.retargetMenuEntries(); err != nil {
		return err
	}
	fmt.Fprintf(a.out, "nsl VMs stopped. You can now run %s.\n", brewUninstall)
	return nil
}

func (a *app) retargetMenuEntries() error {
	files, err := os.ReadDir(a.applicationsDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	names, err := a.machineNames()
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := a.retargetMachineEntries(files, name); err != nil {
			return err
		}
	}
	return nil
}

func (a *app) retargetMachineEntries(files []os.DirEntry, name string) error {
	m, err := a.machine(name)
	if err != nil {
		return err
	}
	lock, m, err := a.lockMachine(m)
	if err != nil {
		return err
	}
	defer unlock(lock)
	return a.scanMenuEntries(files, m, func(path string, entry *desktopEntry) error {
		if app, err := appName(entry.App + ".desktop"); err != nil || path != a.menuEntryPath(m.Name, app) {
			return nil
		}
		if body := systemMenuEntry(entry); body != nil {
			return atomicWrite(path, body, entry.hostMode.Perm())
		}
		return nil
	})
}

// systemMenuEntry replaces only the executable in nsl's generated Exec and
// TryExec, leaving guest arguments, field codes and all other keys intact.
// The old executable need not exist. Only entries with the generated Exec
// prefix match; edits after --cd are preserved.
func systemMenuEntry(entry *desktopEntry) []byte {
	old := entry.TryExec
	if old == systemNSL || !filepath.IsAbs(old) || filepath.Base(old) != "nsl" {
		return nil
	}
	prefix := strings.ReplaceAll(quoteExecArg(old), "%", "%%")
	tail, ok := strings.CutPrefix(entry.Exec, prefix+" run -m "+entry.Machine+" --cd ")
	if !ok {
		return nil
	}
	execLine := "Exec=" + encodeDesktopValue(systemNSL+" run -m "+entry.Machine+" --cd "+tail)
	lines := strings.Split(string(entry.hostContent), "\n")
	inGroup := false
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "[") {
			if inGroup {
				break
			}
			inGroup = line == "[Desktop Entry]"
		}
		if !inGroup {
			continue
		}
		key, _, _ := strings.Cut(line, "=")
		switch strings.TrimSpace(key) {
		case "Exec":
			lines[i] = execLine
		case "TryExec":
			lines[i] = "TryExec=" + systemNSL
		default:
			continue
		}
		if strings.HasSuffix(raw, "\r") {
			lines[i] += "\r"
		}
	}
	return []byte(strings.Join(lines, "\n"))
}
