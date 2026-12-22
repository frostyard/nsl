package main

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
)

var errFakeOutput = errors.New("fake output failure")

// failWriter fails each write for which fail returns true, and keeps what it
// accepted. After a failure it accepts writes again, so a
// command that keeps emitting would show up in got.
type failWriter struct {
	got    bytes.Buffer
	fail   func(p []byte, call int) bool
	calls  int
	failed int
}

func (w *failWriter) Write(p []byte) (int, error) {
	w.calls++
	if w.fail(p, w.calls) {
		w.failed++
		return 0, errFakeOutput
	}
	return w.got.Write(p)
}

func containing(s string) func([]byte, int) bool {
	return func(p []byte, _ int) bool { return strings.Contains(string(p), s) }
}

func cachedImageApp(t *testing.T) *app {
	t.Helper()
	_, c, _ := newDeliveryFixture(t)
	if _, err := c.pullMachine("debian:13", false); err != nil {
		t.Fatal(err)
	}
	return c.app
}

func saveTestVM(t *testing.T, a *app, image, build, pending string) {
	t.Helper()
	dir := a.vmDir()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	v := &vmRecord{Schema: 1, ID: randomID(), Owner: a.uid, GID: a.gid, Role: "shared", Image: image, ImageBuild: build, PendingImage: pending, DataGiB: 1, dir: dir}
	if err := a.saveVM(v); err != nil {
		t.Fatal(err)
	}
}

func TestImagesReportsOutputFailures(t *testing.T) {
	a := cachedImageApp(t)
	var control bytes.Buffer
	a.out = &control
	if err := a.imageCommand([]string{"images", "--offline"}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(control.String(), "Catalogue ") || !strings.Contains(control.String(), "VM image: none selected yet\n") {
		t.Fatalf("control listing:\n%s", control.String())
	}

	t.Run("header fails once", func(t *testing.T) {
		w := &failWriter{fail: func(_ []byte, call int) bool { return call == 1 }}
		a.out = w
		err := a.imageCommand([]string{"images", "--offline"})
		if !errors.Is(err, errFakeOutput) {
			t.Fatalf("got %v", err)
		}
		if w.calls != 1 || w.got.Len() != 0 {
			t.Fatalf("kept emitting after the failure: %d writes, %q", w.calls, w.got.String())
		}
	})
	t.Run("table fails", func(t *testing.T) {
		w := &failWriter{fail: func(p []byte, _ int) bool { return !strings.HasPrefix(string(p), "Catalogue ") }}
		a.out = w
		err := a.imageCommand([]string{"images", "--offline"})
		if !errors.Is(err, errFakeOutput) {
			t.Fatalf("got %v", err)
		}
		if strings.Contains(w.got.String(), "VM image") || strings.Contains(w.got.String(), "KIND") {
			t.Fatalf("emitted after the table failure: %q", w.got.String())
		}
	})
	for _, tc := range []struct {
		name, image, build, pending string
		line                        string
	}{
		{"none", "", "", "", "VM image: none selected yet\n"},
		{"pending", "", "", strings.Repeat("a", 64), "at the next VM start\n"},
		{"in effect", strings.Repeat("b", 64), "", "", "VM image in effect: sha256:"},
	} {
		t.Run("footer "+tc.name, func(t *testing.T) {
			if tc.name != "none" {
				saveTestVM(t, a, tc.image, tc.build, tc.pending)
			}
			var ok bytes.Buffer
			a.out = &ok
			if err := a.imageCommand([]string{"images", "--offline"}); err != nil || !strings.Contains(ok.String(), tc.line) {
				t.Fatalf("control: %v\n%s", err, ok.String())
			}
			w := &failWriter{fail: containing("VM image")}
			a.out = w
			err := a.imageCommand([]string{"images", "--offline"})
			if !errors.Is(err, errFakeOutput) {
				t.Fatalf("got %v", err)
			}
			if !strings.Contains(w.got.String(), "KIND") || strings.Contains(w.got.String(), "VM image") {
				t.Fatalf("unexpected partial output %q", w.got.String())
			}
		})
	}
	t.Run("json stays", func(t *testing.T) {
		var out bytes.Buffer
		a.out = &out
		if err := a.imageCommand([]string{"images", "--offline", "--json"}); err != nil || !strings.HasPrefix(out.String(), "{") {
			t.Fatal(err, out.String())
		}
	})
}

func TestPullReportsReceiptFailure(t *testing.T) {
	a := cachedImageApp(t)
	var control bytes.Buffer
	a.out = &control
	if err := a.imageCommand([]string{"pull", "debian:13", "--offline"}); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(control.String(), "Verified nsl-machine-debian-trixie-x86-64-r1\n") {
		t.Fatalf("control receipt %q", control.String())
	}
	w := &failWriter{fail: func([]byte, int) bool { return true }}
	a.out = w
	err := a.imageCommand([]string{"pull", "debian:13", "--offline"})
	if !errors.Is(err, errFakeOutput) {
		t.Fatalf("got %v", err)
	}
	// The completed pull stays verified and cached; only the receipt was lost.
	a.out = &control
	if _, err := a.imageClient().pullMachine("debian:13", true); err != nil {
		t.Fatal(err)
	}
}
