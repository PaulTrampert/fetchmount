package nohydrate

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMatch(t *testing.T) {
	f, err := New([]string{"rsync", "my backup*"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		p    Process
		want bool
	}{
		{Process{Comm: "baloo_file"}, true},
		{Process{Comm: "baloo_file_extr", Argv0: "baloo_file_extractor"}, true},
		{Process{Comm: "kioworker", Argv0: "kioworker",
			Cmdline: "/usr/lib64/libexec/kf6/kioworker /usr/lib64/qt6/plugins/kf6/kio/thumbnail.so thumbnail local:/run/user/1000/dolphin1 local:/run/user/1000/klauncher"}, true},
		{Process{Comm: "kioworker", Argv0: "kioworker",
			Cmdline: "/usr/lib64/libexec/kf6/kioworker /usr/lib64/qt6/plugins/kf6/kio/file.so file local:/run/user/1000/x"}, false},
		{Process{Comm: "localsearch-3", Argv0: "localsearch-3"}, true},
		{Process{Comm: "localsearch-ext", Argv0: "localsearch-extractor-3"}, true},
		{Process{Comm: "tracker-miner-f", Argv0: "tracker-miner-fs-3"}, true},
		{Process{Comm: "gdk-pixbuf-thum", Argv0: "gdk-pixbuf-thumbnailer", Cmdline: "/usr/bin/gdk-pixbuf-thumbnailer -s 256 a b"}, true},
		{Process{Comm: "ffmpegthumbnail", Argv0: "ffmpegthumbnailer"}, true},
		{Process{Comm: "rsync", Argv0: "rsync"}, true},
		{Process{Comm: "sh", Argv0: "sh", Cmdline: "sh -c run my backup now"}, false},
		{Process{Comm: "python3", Argv0: "python3", Cmdline: "my backup --all"}, true},
		{Process{Comm: "dolphin", Argv0: "dolphin", Cmdline: "/usr/bin/dolphin"}, false},
		{Process{Comm: "cat", Argv0: "cat", Cmdline: "cat thumbnailer-notes.txt"}, false},
		{Process{Comm: "vim", Argv0: "vim", Cmdline: "vim nautilus-thumbnailer.py"}, false},
		{Process{Comm: "kioworker", Argv0: "kioworker", Cmdline: "kioworker x"}, false},
		{Process{}, false},
		// Dolphin's GUI thread, not its workers.
		{Process{Comm: "dolphin", Argv0: "dolphin", Cmdline: "dolphin --new-window /home/u/Cloud", Main: true}, true},
		{Process{Comm: "KIO::WorkerThr", Argv0: "dolphin", Cmdline: "dolphin"}, false},
		{Process{Comm: "kwrite", Argv0: "kwrite", Main: true}, false},
	} {
		if _, got := f.Match(tc.p); got != tc.want {
			t.Errorf("Match(%+v) = %v, want %v", tc.p, got, tc.want)
		}
	}
	for _, bad := range []string{" ", "main:", "main: ", "tree:", "tree: "} {
		if _, err := New([]string{bad}); err == nil {
			t.Errorf("pattern %q accepted", bad)
		}
	}
}

func TestRead(t *testing.T) {
	proc := t.TempDir()
	dir := filepath.Join(proc, "42")
	os.Mkdir(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "comm"), []byte("kioworker\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "status"), []byte("Name:\tkioworker\nUmask:\t0022\nTgid:\t42\nNgid:\t0\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "cmdline"),
		[]byte("/usr/libexec/kf6/kioworker\x00/usr/lib64/qt6/plugins/kf6/kio/thumbnail.so\x00thumbnail\x00local:/x\x00"), 0o644)
	f, _ := New(nil)
	f.Proc = proc
	p, pat, ok := f.Refused(42)
	if !ok || pat != "tree:*/kio/thumbnail.so *" || p.Argv0 != "kioworker" || !p.Main ||
		!strings.HasPrefix(p.String(), "/usr/libexec/kf6/kioworker /usr") {
		t.Errorf("Refused(42) = %+v, %q, %v", p, pat, ok)
	}
	if _, _, ok := f.Refused(43); ok {
		t.Error("a process that is gone is refused")
	}
	if _, _, ok := f.Refused(0); ok {
		t.Error("pid 0 refused")
	}
	// Our own process (the test binary) is not refused; its main thread
	// is recognised as such.
	f.Proc = "/proc"
	if p, _, ok := f.Refused(uint32(os.Getpid())); ok || p.Comm == "" || !p.Main {
		t.Errorf("self: %+v, %v", p, ok)
	}
}

// TestRefusedParents: a helper of the thumbnail worker is refused, the same
// program started by anything else is not (#174).
func TestRefusedParents(t *testing.T) {
	proc := t.TempDir()
	add := func(pid, ppid int, args ...string) {
		dir := filepath.Join(proc, fmt.Sprint(pid))
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		comm := filepath.Base(args[0])
		for name, content := range map[string]string{
			"comm":    comm[:min(len(comm), 15)] + "\n",
			"cmdline": strings.Join(args, "\x00") + "\x00",
			"status":  fmt.Sprintf("Name:\t%s\nTgid:\t%d\nNgid:\t0\nPid:\t%d\nPPid:\t%d\nTracerPid:\t0\n", comm, pid, pid, ppid),
		} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	gs := []string{"gs", "-sDEVICE=png16m", "-q", "-", "/home/u/Cloud/a.pdf"}
	const worker, plugins = "/usr/libexec/kf6/kioworker", "/usr/lib64/qt6/plugins/kf6/kio/"
	add(1, 0, "/usr/lib/systemd/systemd")
	add(10, 1, "/usr/lib/systemd/systemd", "--user")
	add(20, 10, "/usr/bin/dolphin")
	add(30, 20, worker, plugins+"thumbnail.so", "thumbnail", "local:/x")
	add(31, 30, gs...)
	add(32, 30, "sh", "-c", "gs")
	add(33, 32, gs...)
	add(40, 10, "/bin/zsh")
	add(41, 40, gs...)
	add(50, 20, gs...) // main:dolphin doesn't cover what Dolphin starts
	add(60, 20, worker, plugins+"file.so", "file", "local:/x")
	add(61, 60, gs...)
	add(70, 999, gs...) // its parent can't be read
	add(80, 10, gs...)  // its parent exited: it belongs to the user manager
	add(90, 90, gs...)  // never seen, but must not loop
	add(100, 10, "mybackup")
	add(101, 100, gs...) // a pattern without tree:
	f, err := New([]string{"mybackup"})
	if err != nil {
		t.Fatal(err)
	}
	f.Proc = proc
	for pid, want := range map[uint32]string{
		31: "tree:*/kio/thumbnail.so *", 33: "tree:*/kio/thumbnail.so *",
		41: "", 50: "", 61: "", 70: "", 80: "", 90: "", 100: "mybackup", 101: "",
	} {
		p, pat, ok := f.Refused(pid)
		if pat != want || ok != (want != "") {
			t.Errorf("Refused(%d) = %q, %v, want %q", pid, pat, ok, want)
		}
		if pid != 100 && p.Argv0 != "gs" {
			t.Errorf("Refused(%d) describes %+v, not the reader", pid, p)
		}
	}
}

func BenchmarkRefusedSelf(b *testing.B) {
	f, _ := New(nil)
	pid := uint32(os.Getpid())
	for b.Loop() {
		f.Refused(pid)
	}
}
