package nohydrate

import (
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
	for _, bad := range []string{" ", "main:", "main: "} {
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
	if !ok || pat != "*/kio/thumbnail.so *" || p.Argv0 != "kioworker" || !p.Main ||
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
