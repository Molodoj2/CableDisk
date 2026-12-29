package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// Імітація сервера adb: «телефон» = тимчасова тека, команди виконує /bin/sh.
type fake struct {
	dir    string
	v2     bool
	state  chan string
	cut    atomic.Int64 // відмовити в записі після стількох байтів
	locked atomic.Bool
}

func (f *fake) real(s string) string {
	return strings.NewReplacer("/sdcard", f.dir+"/sdcard", "/storage", f.dir+"/storage").Replace(s)
}

func (f *fake) handle(c net.Conn) {
	defer c.Close()
	for {
		s, err := adbString(c)
		if err != nil {
			return
		}
		if s == "host:track-devices" {
			io.WriteString(c, "OKAY")
			for st := range f.state {
				fmt.Fprintf(c, "%04x%s", len(st), st)
			}
			return
		}
		io.WriteString(c, "OKAY")
		switch {
		case strings.HasSuffix(s, ":features"):
			ft := "shell_v2,cmd"
			if f.v2 {
				ft += ",ls_v2"
			}
			fmt.Fprintf(c, "%04x%s", len(ft), ft)
			return
		case strings.HasPrefix(s, "host:transport:"):
			continue
		case strings.HasPrefix(s, "exec:"):
			cmd := s[5:]
			switch {
			case strings.Contains(cmd, "getprop"):
				cmd = "echo Тест Фон; echo @RC=0"
			case strings.Contains(cmd, "am broadcast"):
				cmd = "echo @RC=0"
			case strings.Contains(cmd, "ls /sdcard/Android") && f.locked.Load():
				cmd = "echo @RC=1"
			case strings.Contains(cmd, "find "):
				cmd = strings.ReplaceAll(cmd, "stat -c '%s %n'", "stat -f '%z %N'")
			}
			x := exec.Command("/bin/sh", "-c", f.real(cmd))
			x.Stdout = c
			x.Run()
			return
		case s == "sync:":
			f.sync(c)
			return
		}
	}
}

func (f *fake) sync(c net.Conn) {
	le := binary.LittleEndian
	h := make([]byte, 8)
	io.ReadFull(c, h)
	b := make([]byte, le.Uint32(h[4:]))
	io.ReadFull(c, b)
	arg := f.real(string(b))
	switch id := string(h[:4]); id {
	case "LIST", "LIS2":
		l, _ := os.ReadDir(arg)
		for _, e := range l {
			i, err := e.Info()
			if err != nil {
				continue
			}
			mode := uint32(0o100644)
			if e.IsDir() {
				mode = 0o040755
			}
			var o []byte
			if id == "LIST" {
				o = le.AppendUint32([]byte("DENT"), mode)
				o = le.AppendUint32(o, uint32(i.Size()))
				o = le.AppendUint32(o, uint32(i.ModTime().Unix()))
			} else {
				o = append([]byte("DNT2"), make([]byte, 20)...)
				o = le.AppendUint32(o, mode)
				o = append(o, make([]byte, 12)...)
				o = le.AppendUint64(o, uint64(i.Size()))
				o = append(o, make([]byte, 8)...)
				o = le.AppendUint64(o, uint64(i.ModTime().Unix()))
				o = append(o, make([]byte, 8)...)
			}
			o = le.AppendUint32(o, uint32(len(e.Name())))
			c.Write(append(o, e.Name()...))
		}
		n := 16
		if id == "LIS2" {
			n = 72
		}
		c.Write(append([]byte("DONE"), make([]byte, n)...))
	case "SEND":
		p := arg[:strings.LastIndex(arg, ",")]
		w, err := os.Create(p)
		if err != nil {
			fmt.Fprintf(c, "FAIL%s%s", le.AppendUint32(nil, 4), "nope")
			return
		}
		defer w.Close()
		var n int64
		for {
			if _, err := io.ReadFull(c, h); err != nil {
				return
			}
			if string(h[:4]) == "DONE" {
				c.Write([]byte("OKAY\x00\x00\x00\x00"))
				return
			}
			k, err := io.CopyN(w, c, int64(le.Uint32(h[4:])))
			if err != nil {
				return
			}
			n += k
			if m := f.cut.Load(); m > 0 && n >= m {
				s := "write failed: No space left on device"
				c.Write(append(le.AppendUint32([]byte("FAIL"), uint32(len(s))), s...))
				io.Copy(io.Discard, c)
				return
			}
		}
	}
}

func body(seed, n int) []byte {
	b := make([]byte, n)
	x := uint32(seed)*2654435761 + 1
	for i := range b {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		b[i] = byte(x)
	}
	return b
}

func setup(t *testing.T, v2 bool) (*fake, *app, string) {
	f := &fake{dir: t.TempDir(), v2: v2, state: make(chan string)}
	for _, d := range []string{"sdcard/Android", "sdcard/DCIM", "storage/1A2B-3C4D/Music", "storage/emulated"} {
		os.MkdirAll(f.dir+"/"+d, 0o755)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	adbAddr = l.Addr().String()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go f.handle(c)
		}
	}()
	d, _ := filepath.EvalSymlinks(t.TempDir())
	a := &app{root: d + "/Phones", support: d, quiet: true, devs: map[string]*device{}}
	go a.track()
	t.Cleanup(func() { a.shutdown(); l.Close() })
	return f, a, d + "/Phones/Тест Фон"
}

func wait(t *testing.T, a *app, want string) {
	t.Helper()
	var s string
	for range 100 {
		a.mu.Lock()
		s = a.last
		a.mu.Unlock()
		if strings.Contains(s, want) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("чекали %s, маємо %s", want, s)
}

func same(t *testing.T, p string, want []byte) {
	t.Helper()
	b, err := readFile(p)
	if err != nil || !bytes.Equal(b, want) {
		t.Fatalf("%v, %d байтів замість %d: %s", errors.Unwrap(err), len(b), len(want), p[len(p)-30:])
	}
}

func run(t *testing.T, v2 bool) {
	f, a, dir := setup(t, v2)
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sd, card := f.dir+"/sdcard", f.dir+"/storage/1A2B-3C4D"
	ok(os.WriteFile(sd+"/DCIM/it's Її #1 & 50%?.jpg", body(1, 3_000_001), 0o644))
	ok(os.WriteFile(sd+"/DCIM/._junk", []byte("x"), 0o644))
	big, err := os.Create(card + "/big.bin")
	ok(err)
	const tail = 5<<30 + 777
	_, err = big.WriteAt([]byte("кінець"), tail)
	ok(err)
	big.Close()

	f.state <- "S1\tunauthorized\n"
	wait(t, a, `"state":"unauthorized"`)
	f.locked.Store(true)
	f.state <- "S1\tdevice\n"
	wait(t, a, `"state":"locked"`)
	f.locked.Store(false)
	a.check()
	wait(t, a, `"state":"ready"`)

	mem, crd := dir+"/"+T("Пам’ять телефону"), dir+"/"+T("Картка ")+"1A2B-3C4D"
	same(t, mem+"/DCIM/it's Її #1 & 50%?.jpg", body(1, 3_000_001))
	l, _ := os.ReadDir(mem + "/DCIM")
	if len(l) != 1 {
		t.Fatal("службові файли видно:", l)
	}
	if i, err := os.Stat(crd + "/big.bin"); err != nil || i.Size() != tail+12 {
		t.Fatal("розмір великого файлу:", i, err)
	}
	// читання з середини, повз кеш macOS
	a.mu.Lock()
	fs := a.devs["S1"].m.fs
	a.mu.Unlock()
	n, err := fs.find("/" + T("Картка ") + "1A2B-3C4D/big.bin")
	ok(err)
	s := &seeker{p: fs.p, n: n}
	s.Seek(tail, io.SeekStart)
	b, err := io.ReadAll(s)
	s.Close()
	if string(b) != "кінець" || err != nil {
		t.Fatalf("середина: %q %v", b, err)
	}

	// запис
	d := mem + "/Нова тека й"
	ok(os.Mkdir(d, 0o755))
	for _, n := range []int{1, 65536, 65537, 9_000_000, 5} {
		ok(os.WriteFile(d+"/файл й.bin", body(2, n), 0o644))
		same(t, d+"/файл й.bin", body(2, n))
		same(t, sd+"/Нова тека й/файл й.bin", body(2, n))
	}
	ok(os.WriteFile(d+"/порожній", nil, 0o644))
	same(t, sd+"/Нова тека й/порожній", nil)
	ok(os.WriteFile(d+"/.DS_Store", []byte("junk"), 0o644))
	ok(os.Rename(d+"/файл й.bin", d+"/ФАЙЛ Й.bin"))
	ok(os.Rename(d+"/ФАЙЛ Й.bin", crd+"/Music/x.bin")) // між томами телефону
	same(t, card+"/Music/x.bin", body(2, 5))
	if os.Remove(d) == nil {
		t.Fatal("непорожня папка видалилась")
	}
	if os.Remove(mem) == nil || os.Rename(crd, dir+"/x") == nil || os.WriteFile(dir+"/x", []byte("1"), 0o644) == nil {
		t.Fatal("корінь диска змінився")
	}

	// місце скінчилося: старий файл цілий, обрубка немає
	f.cut.Store(100_000)
	exec.Command("/bin/cp", os.Args[0], crd+"/Music/x.bin").Run() // macOS тут мовчить, тож кажемо в меню
	wait(t, a, T("Не записано «")+"x.bin"+T("»: ")+T("на телефоні мало місця"))
	f.cut.Store(0)
	if _, err := fs.put("/"+T("Картка ")+"1A2B-3C4D/Music/x.bin", bytes.NewReader(body(3, 500)), 900); err == nil {
		t.Error("обрив не помічено")
	}
	l, _ = os.ReadDir(card + "/Music")
	if len(l) != 1 {
		t.Error("лишилися обрубки:", l)
	}

	// надсилання повз Finder
	in := t.TempDir() + "/Альбом"
	ok(os.MkdirAll(in+"/cd", 0o755))
	ok(os.WriteFile(in+"/cd/1.mp3", body(4, 2_000_000), 0o644))
	for _, want := range []string{fmt.Sprintf(T("Надіслано файлів: %d"), 1), fmt.Sprintf(T("Надіслано файлів: %d")+T(", уже були: %d"), 0, 1)} {
		j, _ := json.Marshal(sendJob{To: crd + "/Music", Files: []string{in}})
		a.command("send " + string(j))
		wait(t, a, want+`","sending":false`)
	}
	same(t, card+"/Music/Альбом/cd/1.mp3", body(4, 2_000_000))
	ok(os.RemoveAll(crd + "/Music/Альбом"))
	if _, err := os.Stat(card + "/Music/Альбом"); err == nil {
		t.Fatal("папка лишилась")
	}

	// вийняти, під’єднати знову, висмикнути кабель
	a.command("eject S1")
	wait(t, a, `"state":"ejected"`)
	f.state <- "S1\tdevice\n"
	a.command("open S1")
	wait(t, a, `"state":"ready"`)
	same(t, mem+"/DCIM/it's Її #1 & 50%?.jpg", body(1, 3_000_001))
	f.state <- ""
	wait(t, a, `"phones":[]`)
	for range 60 {
		if !isMounted(dir) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if isMounted(dir) || fileExists(dir) {
		t.Fatal("диск лишився після відключення")
	}
}

func TestNew(t *testing.T) { run(t, true) }
func TestOld(t *testing.T) { run(t, false) }

// readFile повторює читання: WebDAV у macOS зрідка (1–2%) дає помилку
// вводу-виводу на файлах понад 64 КБ, з будь-яким сервером.
func readFile(p string) (b []byte, err error) {
	for range 4 {
		if b, err = os.ReadFile(p); !errors.Is(err, syscall.EIO) {
			break
		}
	}
	return
}
