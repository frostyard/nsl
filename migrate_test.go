package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func executableFixture(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0755); err != nil {
		t.Fatal(err)
	}
}

func TestDoctorNamesSystemAndBrewCopiesAndPathWinner(t *testing.T) {
	a, f := testApp(t)
	f.blocking = func(_ context.Context, bin string, args []string) (bool, error) {
		return bin == "systemctl" && len(args) == 2 && args[1] == "show-environment", nil
	}
	var out bytes.Buffer
	a.out = &out
	system := filepath.Join(a.hostRoot, systemNSL)
	prefix := t.TempDir()
	brew := filepath.Join(prefix, "bin", "nsl")
	cask := filepath.Join(prefix, "Caskroom", "nsl", "0.15.1", "nsl")
	executableFixture(t, cask)
	if err := os.Mkdir(filepath.Dir(brew), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(cask, brew); err != nil {
		t.Fatal(err)
	}
	executableFixture(t, system)
	t.Setenv("HOMEBREW_PREFIX", prefix)
	for _, order := range [][]string{{brew, system}, {system, brew}, {system}} {
		var dirs []string
		for _, binary := range order {
			dirs = append(dirs, filepath.Dir(binary))
		}
		t.Setenv("PATH", strings.Join(dirs, string(os.PathListSeparator)))
		out.Reset()
		_ = a.execute([]string{"doctor"}) // unrelated host prerequisites are absent
		for _, want := range []string{"nsl system copy: /usr/bin/nsl\n", "nsl Homebrew copy: " + brew + "\n",
			"nsl on PATH: " + order[0] + "\n", "/usr/bin/nsl migrate-to-system", "brew uninstall --cask frostyard/tap/nsl"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("doctor did not print %q:\n%s", want, out.String())
			}
		}
	}
}

func TestMigrateToSystemStopsSharedAndIsolatedAndRetargetsOwnedLaunchers(t *testing.T) {
	a, f, _, isolated := withIsolated(t)
	shared, err := a.loadVM()
	if err != nil {
		t.Fatal(err)
	}
	m, err := a.machine("debian")
	if err != nil {
		t.Fatal(err)
	}
	executableFixture(t, filepath.Join(a.hostRoot, systemNSL))
	prefix := filepath.Join(t.TempDir(), "brew % path")
	brew := filepath.Join(prefix, "bin", "nsl")
	executableFixture(t, brew)
	t.Setenv("PATH", filepath.Dir(brew)+":"+os.Getenv("PATH"))

	// An owned entry whose old executable is a versioned, now absent cask
	// path, with quoting and a file field code. The guest argument also
	// mentions that path: it must not be rewritten.
	old := filepath.Join(prefix, "Caskroom", "nsl", "0.15.1", "nsl")
	entry := menuInput{Machine: m.Name, ID: m.ID, App: "editor", Guest: &desktopEntry{Name: "Editor"},
		Nsl: old, Argv: []string{"editor", "", old}, Field: &execField{Code: "F", Index: 1},
		Dir: "/home/user with spaces", Icon: "/some/icon.png", MimeType: "text/plain;"}
	const extra = "Name[fr]=Éditeur\n# Keep this comment\n[Desktop Action Start]\nExec=/usr/bin/other\n"
	// Make the same hand edits to the old cask entry and the expected system
	// entry. Changes after --cd do not stop the executable from being moved.
	editTail := strings.NewReplacer("/home/user with spaces", "/home/edited dir", " -- editor %F ", " -- custom-editor %F ")
	before := editTail.Replace(string(renderMenuEntry(entry))) + extra
	path := a.menuEntryPath(m.Name, entry.App)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		t.Fatal(err)
	}
	put := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	put(path, before)
	untouched := map[string]string{
		a.menuEntryPath(m.Name, "other"):    before, // valid markers, wrong basename
		a.menuEntryPath(m.Name, "stale"):    strings.ReplaceAll(strings.ReplaceAll(before, m.ID, strings.Repeat("a", 32)), "X-Nsl-App=editor", "X-Nsl-App=stale"),
		a.menuEntryPath(m.Name, "custom"):   strings.ReplaceAll(strings.ReplaceAll(before, "X-Nsl-App=editor", "X-Nsl-App=custom"), " run -m debian ", " version "),
		a.menuEntryPath(m.Name, "unmarked"): "[Desktop Entry]\nName=Other\nExec=other\n",
	}
	for file, body := range untouched {
		put(file, body)
	}
	link := a.menuEntryPath(m.Name, "link")
	target := filepath.Join(t.TempDir(), "link.desktop")
	untouched[target] = strings.ReplaceAll(before, "X-Nsl-App=editor", "X-Nsl-App=link")
	put(target, untouched[target])
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	all := []*vmRecord{shared, isolated}
	for _, v := range all {
		// fakeRunner leaves bound helpers active when a VM powers off.
		if f.states[vmUnit(v)] != "active" || f.states[portsUnit(v)] != "active" {
			t.Fatal("expected VM and forwarder running before handoff")
		}
		for _, name := range []string{"vm.json", "ssh.config"} {
			file := filepath.Join(v.dir, name)
			untouched[file] = migrationRead(t, file)
		}
	}
	untouched[a.machinePath(m.Name)] = migrationRead(t, a.machinePath(m.Name))
	f.calls = nil
	var out bytes.Buffer
	a.out = &out
	if err := a.execute([]string{"migrate-to-system"}); err != nil {
		t.Fatal(err)
	}
	if want := "nsl VMs stopped. You can now run brew uninstall --cask frostyard/tap/nsl.\n"; out.String() != want {
		t.Errorf("success message with skipped entries: got %q, want %q", out.String(), want)
	}
	for _, v := range all {
		if f.states[vmUnit(v)] != "inactive" || f.ran("systemctl", "--user", "stop", portsUnit(v)) != 1 || f.states[portsUnit(v)] != "inactive" {
			t.Errorf("VM %s or its forwarder did not stop", v.ID)
		}
	}
	if f.ran("systemd-run") != 0 {
		t.Error("handoff must not start a VM")
	}
	entry.Nsl = systemNSL
	want := editTail.Replace(string(renderMenuEntry(entry))) + extra
	if got := migrationRead(t, path); got != want {
		t.Fatalf("launcher:\n%s\nwant:\n%s", got, want)
	}
	if err := os.Remove(brew); err != nil {
		t.Fatal(err)
	}
	if err := a.execute([]string{"migrate-to-system"}); err != nil {
		t.Fatal(err)
	}
	if got := migrationRead(t, path); got != want {
		t.Fatal("repeating handoff should leave the launcher unchanged")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
		t.Errorf("changed entry permissions: %v (%v)", info, err)
	}
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("changed a symlink: %v (%v)", info, err)
	}
	for file, body := range untouched {
		if migrationRead(t, file) != body {
			t.Errorf("modified %s", file)
		}
	}
}

func TestMigrateToSystemChecksBinaryAndRefusesForeignUnits(t *testing.T) {
	a, f, v := startedVM(t)
	f.calls = nil
	if err := a.execute([]string{"migrate-to-system"}); err == nil || !strings.Contains(err.Error(), systemNSL) {
		t.Fatalf("expected missing system nsl, got %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("called host tools with no system binary: %v", f.calls)
	}
	executableFixture(t, filepath.Join(a.hostRoot, systemNSL))
	for _, unit := range []string{vmUnit(v), portsUnit(v)} {
		original := f.descriptions[unit]
		f.descriptions[unit] = "foreign description"
		if err := a.execute([]string{"migrate-to-system"}); err == nil || !strings.Contains(err.Error(), "refusing foreign systemd unit "+unit) {
			t.Errorf("expected refusal for %s, got %v", unit, err)
		}
		if f.states[unit] != "active" || f.ran("systemctl", "--user", "stop", unit) != 0 {
			t.Errorf("stopped foreign unit %s", unit)
		}
		f.descriptions[unit] = original
	}
}

func migrationRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
