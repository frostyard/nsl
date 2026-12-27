package main

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/frostyard/nsl/internal/protocol"
	"golang.org/x/sys/unix"
)

const capNetRaw = "\x01\x00\x00\x02\x00\x20\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"

const userNamespace = "NSL_TEST_USERNS"

// exportImport fills a machine's tree with prepare, exports the machine and
// imports the archive as another one with the real tar. It returns both trees.
func exportImport(t *testing.T, prepare func(source string)) (string, string) {
	t.Helper()
	ta := newTestAgent(t, "shared")
	ta.addMachine(t, "debian", machineID)
	source := ta.root + machinesDir + "/debian"
	for _, d := range []string{"/etc", "/usr/lib/nsl", "/usr/bin"} {
		if err := os.MkdirAll(source+d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	build := "nsl-machine-debian-trixie-x86-64-r1"
	descriptor := `{"role":"machine","build_id":"` + build + `","architecture":"x86-64","machine_protocol":1}`
	if err := os.WriteFile(source+"/usr/lib/nsl/machine.json", []byte(descriptor), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source+"/usr/bin/ping", []byte("ping"), 0755); err != nil {
		t.Fatal(err)
	}
	prepare(source)
	ta.r.handler = func(argv []string, stdin io.Reader, stdout io.Writer) error {
		switch {
		case argv[0] == "tar":
			c := exec.Command(argv[0], argv[1:]...)
			var stderr strings.Builder
			c.Stdout, c.Stderr = stdout, &stderr
			if err := c.Run(); err != nil {
				return errors.New(err.Error() + ": " + stderr.String())
			}
		case argv[0] == "btrfs" && argv[2] == "create":
			return os.Mkdir(argv[3], 0755)
		case argv[0] == "btrfs" && argv[2] == "delete":
			return os.RemoveAll(argv[4])
		case argv[0] == "systemd-nspawn" && strings.Contains(strings.Join(argv, " "), "getent passwd u"):
			io.WriteString(stdout, "u:x:1000:1000::/home/u:/bin/bash\n")
		}
		return nil
	}
	if status := ta.serve(request(t, protocol.Request{Op: "export", Machine: "debian", ID: machineID})); status != 0 {
		t.Fatal(ta.errors())
	}
	archive := []byte(ta.output())
	stdin, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdin.Close() })
	if _, err = stdin.Write(archive); err != nil {
		t.Fatal(err)
	}
	if _, err = stdin.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	ta.stdin = stdin
	if status := ta.serve(request(t, protocol.Request{Op: "import", Machine: "copy", ID: strings.Repeat("cd", 16), TimeZone: "Europe/Berlin",
		Account: &protocol.Account{User: "u", Group: "u", UID: 1000, GID: 1000},
		Rootfs:  &protocol.Rootfs{Digest: "sha256:" + hashHex(archive), Size: int64(len(archive)), BuildID: build}})); status != 0 {
		t.Fatal(ta.errors())
	}
	return source, ta.root + machinesDir + "/copy"
}

func roundTrip(t *testing.T, attribute, value string) string {
	t.Helper()
	_, copied := exportImport(t, func(source string) {
		if err := unix.Setxattr(source+"/usr/bin/ping", attribute, []byte(value), 0); err != nil {
			t.Skip("cannot set "+attribute+":", err)
		}
	})
	got := make([]byte, 64)
	n, err := unix.Getxattr(copied+"/usr/bin/ping", attribute, got)
	if err != nil {
		t.Fatal("lost "+attribute+":", err)
	}
	return string(got[:n])
}

// A machine may hold files with the names of OCI whiteouts, such as in a
// rootless container store. In its archive they are ordinary files.
func TestExportImportKeepsWhiteoutNames(t *testing.T) {
	// Import rewrites etc/hosts, so only its content must stay. It would write
	// the line for copy by itself; the sentinel shows the file was kept.
	const hosts = "192.0.2.1\tsentinel\n127.0.1.1\tcopy\n"
	paths := []string{"etc/.wh.hosts", "etc/.wh.dir", "etc/.wh.dir/.wh.inside", "etc/.wh.dir/plain", "etc/.wh..wh..opq"}
	source, copied := exportImport(t, func(source string) {
		if err := os.WriteFile(source+"/etc/hosts", []byte(hosts), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(source+"/etc/.wh.dir", 0700); err != nil {
			t.Fatal(err)
		}
		for _, p := range paths {
			full := source + "/" + p
			mode := os.FileMode(0750)
			if p != "etc/.wh.dir" {
				mode = 0640
				if err := os.WriteFile(full, []byte("content of "+p+"\n"), mode); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(full, mode); err != nil {
				t.Fatal(err)
			}
			// Only root can give a file away; see the owners in a user namespace.
			if os.Geteuid() == 0 {
				if err := os.Chown(full, 1234, 2345); err != nil && !errors.Is(err, unix.EINVAL) {
					t.Fatal(err)
				}
			}
			if err := unix.Setxattr(full, "user.nsl", []byte(p), 0); err != nil && !errors.Is(err, unix.ENOTSUP) {
				t.Fatal(err)
			}
		}
	})
	if b, err := os.ReadFile(copied + "/etc/hosts"); err != nil || string(b) != hosts {
		t.Fatalf("etc/hosts: %q %v", b, err)
	}
	for _, p := range paths {
		var want, got unix.Stat_t
		if err := unix.Lstat(source+"/"+p, &want); err != nil {
			t.Fatal(err)
		}
		if err := unix.Lstat(copied+"/"+p, &got); err != nil {
			t.Fatal("lost "+p+":", err)
		}
		if got.Mode != want.Mode || got.Uid != want.Uid || got.Gid != want.Gid {
			t.Fatalf("%s: mode %o owner %d:%d, want %o %d:%d", p, got.Mode, got.Uid, got.Gid, want.Mode, want.Uid, want.Gid)
		}
		if want.Mode&unix.S_IFMT == unix.S_IFREG {
			a, _ := os.ReadFile(source + "/" + p)
			b, err := os.ReadFile(copied + "/" + p)
			if err != nil || string(a) != string(b) {
				t.Fatalf("%s: %q %v", p, b, err)
			}
		}
		attribute, copiedAttribute := make([]byte, 64), make([]byte, 64)
		if n, err := unix.Getxattr(source+"/"+p, "user.nsl", attribute); err == nil {
			m, err := unix.Getxattr(copied+"/"+p, "user.nsl", copiedAttribute)
			if err != nil || string(copiedAttribute[:m]) != string(attribute[:n]) {
				t.Fatal("lost the attribute of "+p+":", err)
			}
		}
	}
}

func tarCall(t *testing.T, ta *testAgent) []string {
	t.Helper()
	var calls [][]string
	for _, c := range ta.r.calls {
		if c[0] == "tar" {
			calls = append(calls, c)
		}
	}
	if len(calls) != 1 {
		t.Fatal("want one tar run:", ta.r.calls)
	}
	return calls[0]
}

func TestArchiveTarArguments(t *testing.T) {
	t.Run("export", func(t *testing.T) {
		ta := exportAgent(t, nil, nil)
		if status := ta.serve(request(t, protocol.Request{Op: "export", Machine: "debian", ID: machineID})); status != 0 {
			t.Fatal(ta.errors())
		}
		want := []string{"tar", "--create", "--file=-", "--directory", ta.root + machinesDir + "/debian",
			"--format=posix", "--numeric-owner", "--xattrs", "--xattrs-include=*", "--acls", "."}
		if got := tarCall(t, ta); !slices.Equal(got, want) {
			t.Fatal(got)
		}
	})
	t.Run("import", func(t *testing.T) {
		ta, req := importAgent(t, archivedRootfs())
		if status := ta.serve(request(t, req)); status != 0 {
			t.Fatal(ta.errors())
		}
		staging := ta.root + machinesDir + "/.nsl-create-" + req.ID
		want := []string{"tar", "--extract", "--zstd", "--file", staging + ".tar.zst", "--directory", staging,
			"--numeric-owner", "--same-owner", "--same-permissions", "--xattrs", "--xattrs-include=*", "--acls"}
		if got := tarCall(t, ta); !slices.Equal(got, want) {
			t.Fatal(got)
		}
	})
}

func TestExportImportKeepsExtendedAttributes(t *testing.T) {
	t.Run("user", func(t *testing.T) {
		if got := roundTrip(t, "user.nsl", "kept"); got != "kept" {
			t.Fatalf("%q", got)
		}
	})
	t.Run("capability", func(t *testing.T) {
		if os.Getenv(userNamespace) != "" {
			if got := roundTrip(t, "security.capability", capNetRaw); got != capNetRaw {
				t.Fatalf("%x", got)
			}
			return
		}
		c := exec.Command(os.Args[0], "-test.run=^TestExportImportKeepsExtendedAttributes$/^capability$", "-test.v")
		c.Env = append(os.Environ(), userNamespace+"=1")
		c.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  syscall.CLONE_NEWUSER,
			UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		}
		var out strings.Builder
		c.Stdout, c.Stderr = &out, &out
		if err := c.Start(); err != nil {
			t.Skip("no unprivileged user namespaces:", err)
		}
		err := c.Wait()
		if err != nil {
			t.Fatal(err, out.String())
		}
		if strings.Contains(out.String(), "--- SKIP") {
			t.Skip(out.String())
		}
	})
}
