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

// capNetRaw is a security.capability value granting cap_net_raw=ep, as ping
// has: a revision 2 vfs_cap_data with the effective flag.
const capNetRaw = "\x01\x00\x00\x02\x00\x20\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"

// userNamespace marks the test binary rerun as root of its own user namespace.
const userNamespace = "NSL_TEST_USERNS"

// roundTrip exports a machine whose file carries an extended attribute and
// imports the archive as another, with the agent's own tar arguments, and
// returns the imported file's attribute. btrfs and systemd-nspawn are faked.
func roundTrip(t *testing.T, attribute, value string) string {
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
	if err := unix.Setxattr(source+"/usr/bin/ping", attribute, []byte(value), 0); err != nil {
		t.Skip("cannot set "+attribute+":", err)
	}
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
	got := make([]byte, 64)
	n, err := unix.Getxattr(ta.root+machinesDir+"/copy/usr/bin/ping", attribute, got)
	if err != nil {
		t.Fatal("lost "+attribute+":", err)
	}
	return string(got[:n])
}

// tarCall returns the arguments of the one tar run.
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

// Export and import keep file capabilities only with the right tar arguments:
// without --xattrs-include=*, GNU tar extracts just the user.* attributes. This
// compares both whole command lines, so any change to them fails, an added
// --xattrs-exclude included, and it needs no privileges. It guards the
// arguments only, not what tar does with them or a later step that takes a
// capability away. The round trip below checks a restored capability, where the
// host lets it set one; its user.* case needs no such privilege.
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

// Export and import keep extended attributes, file capabilities included
// (docs/specs/cli.md#export-and-import).
func TestExportImportKeepsExtendedAttributes(t *testing.T) {
	t.Run("user", func(t *testing.T) {
		if got := roundTrip(t, "user.nsl", "kept"); got != "kept" {
			t.Fatalf("%q", got)
		}
	})
	// Setting a capability needs root, here root of a new user namespace.
	// Ubuntu's AppArmor restricts that by default, so this is expected to skip
	// on CI's runners, where only TestArchiveTarArguments guards the arguments.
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
