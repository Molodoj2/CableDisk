package main

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

// Копіювання справжнім Finder у папку встановлення (на імітації Switch).
func TestFinderInstall(t *testing.T) {
	if os.Getenv("CABLEDISK_FINDER") == "" {
		t.Skip("потрібен Finder")
	}
	// Finder розрізняє диски за назвою, а справжній теж зветься Switch
	if home, _ := os.UserHomeDir(); mounted(home + "/Phones/Switch") {
		t.Fatal("спершу вийми справжній Switch")
	}
	f := &fake{objs: objs(100), part: true, files: map[uint32][]byte{}}
	dir, _, stop := run(t, f)
	defer stop()
	store := "5. SD Card install"
	if s := os.Getenv("CABLEDISK_FINDER"); s != "1" {
		store = s
	}
	src := t.TempDir() + "/game.nsp"
	want := body(1, 0, 5_000_000)
	os.WriteFile(src, want, 0o644)
	out, err := exec.Command("/usr/bin/osascript", "-e", `with timeout of 20 seconds
tell application "Finder" to duplicate (POSIX file "`+src+`" as alias) to (POSIX file "`+dir+`/`+store+`" as alias)
end timeout`).CombinedOutput()
	t.Logf("Finder: %s", out)
	if err != nil {
		t.Error(err)
	}
	time.Sleep(4 * time.Second)
	f.mu.Lock()
	defer f.mu.Unlock()
	t.Log(f.log)
	if len(f.log) != 1 || len(f.files[f.last]) != len(want) {
		t.Error("на Switch дійшло не те")
	}
}
