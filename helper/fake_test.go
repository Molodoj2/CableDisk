package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"
)

// Імітація DBI MTP Responder: два сховища, вкладені папки, файл понад 4 ГБ.

type fobj struct {
	id, store, parent uint32
	name              string
	size              int64
	folder            bool
}

type fake struct {
	objs   []fobj
	part   bool
	zlp    bool
	q      [][]byte
	stream func() []byte
	gone   atomic.Bool
	mu     sync.Mutex
	files  map[uint32][]byte
	cmd    []byte // команда, що чекає на дані
	want   int
	in     []byte
	next   uint32
	last   uint32
	failAt int // обірвати наступний SendObject помилкою
	log    []string
}

func (f *fake) slow(bool) {}

// dataPhase приймає дані команди; true = дані зібрано, відповідь у черзі.
func (f *fake) dataPhase(r []byte) {
	if len(f.in) == 0 {
		f.want = int(binary.LittleEndian.Uint32(r))
	}
	f.in = append(f.in, r...)
	if len(f.in) < f.want || len(f.in)%512 == 0 && len(r) > 0 {
		return
	}
	d, c := f.in[12:], f.cmd
	f.in, f.cmd = nil, nil
	op := binary.LittleEndian.Uint16(c[6:])
	arg := func(i int) uint32 { return binary.LittleEndian.Uint32(c[12+4*i:]) }
	rc, par := uint16(respOK), []uint32{}
	switch op {
	case opSendInfo:
		x := &dec{b: d}
		x.u32()
		folder := x.u16() == 0x3001
		x.u16()
		x.u32()
		x.skip(26 + 4 + 2 + 8)
		name := x.str()
		p := arg(1)
		if p == rootParent {
			p = 0
		}
		for _, o := range f.objs {
			if o.store == arg(0) && o.parent == p && strings.EqualFold(o.name, name) {
				rc = 0x2002
			}
		}
		if rc == respOK {
			f.next++
			f.last = 1000 + f.next
			f.objs = append(f.objs, fobj{f.last, arg(0), p, name, 0, folder})
			par = []uint32{arg(0), p, f.last}
			f.log = append(f.log, "new "+name)
		}
	case opSendObject:
		if f.failAt > 0 {
			f.failAt = 0
			rc = 0x200C
			break
		}
		f.files[f.last] = append([]byte{}, d...)
		for i := range f.objs {
			if f.objs[i].id == f.last {
				f.objs[i].size = int64(len(d))
			}
		}
	case opSetPropValue:
		for i := range f.objs {
			if f.objs[i].id == arg(0) {
				f.objs[i].name = (&dec{b: d}).str()
			}
		}
	}
	f.q = append(f.q, new(w).p(uint32(12+4*len(par)), uint16(3), rc, binary.LittleEndian.Uint32(c[8:]), par).Bytes())
}

func body(id uint32, off int64, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		x := off + int64(i)
		b[i] = byte(x) ^ byte(x>>12) ^ byte(x>>32) ^ byte(id)
	}
	return b
}

func mstr(s string) []byte {
	u := append(utf16.Encode([]rune(s)), 0)
	if len(u) == 1 {
		return []byte{0}
	}
	b := []byte{byte(len(u))}
	for _, c := range u {
		b = binary.LittleEndian.AppendUint16(b, c)
	}
	return b
}

type w struct{ bytes.Buffer }

func (b *w) p(v ...any) *w {
	for _, x := range v {
		if s, ok := x.(string); ok {
			b.Write(mstr(s))
		} else {
			binary.Write(b, binary.LittleEndian, x)
		}
	}
	return b
}

func (f *fake) packet() int   { return 512 }
func (f *fake) present() bool { return !f.gone.Load() }
func (f *fake) Close()        {}
func (f *fake) Read(b []byte) (int, error) {
	if f.gone.Load() {
		return 0, io.ErrClosedPipe
	}
	if f.stream != nil {
		if d := f.stream(); d != nil {
			return copy(b, d), nil
		}
		f.stream = nil
	}
	if len(f.q) == 0 {
		return 0, io.ErrNoProgress
	}
	n := copy(b, f.q[0])
	if n < len(f.q[0]) {
		f.q[0] = f.q[0][n:]
	} else {
		f.q = f.q[1:]
	}
	return n, nil
}

func (f *fake) Write(r []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cmd != nil {
		f.dataPhase(r)
		return len(r), nil
	}
	switch binary.LittleEndian.Uint16(r[6:]) {
	case opSendInfo, opSendObject, opSetPropValue:
		f.cmd = append([]byte{}, r...)
		return len(r), nil
	}
	op, tid := binary.LittleEndian.Uint16(r[6:]), binary.LittleEndian.Uint32(r[8:])
	var a [5]uint32
	for i := 0; i*4+12 < len(r); i++ {
		a[i] = binary.LittleEndian.Uint32(r[12+4*i:])
	}
	hdr := func(size uint32, typ, code uint16) []byte {
		return new(w).p(size, typ, code, tid).Bytes()
	}
	send := func(d []byte) {
		all := append(hdr(uint32(len(d)+12), 2, op), d...)
		f.q = append(f.q, all)
		if len(all)%512 == 0 {
			f.q = append(f.q, []byte{})
		}
	}
	rc := uint16(respOK)
	find := func(id uint32) fobj {
		for _, o := range f.objs {
			if o.id == id {
				return o
			}
		}
		rc = 0x2009
		return fobj{}
	}
	switch op {
	case opDeviceInfo:
		d := new(w).p(uint16(100), uint32(6), uint16(100), "x", uint16(0))
		ops := []uint16{opGetObject, opSetPropValue, opMove}
		if f.part {
			ops = append(ops, opGetPartial)
		}
		d.p(uint32(len(ops)), ops, uint32(0), uint32(0), uint32(0), uint32(0), "Nintendo", "Switch", "1", "SN")
		send(d.Bytes())
	case opOpenSession, opCloseSession:
	case opStorageIDs:
		send(new(w).p(uint32(3), uint32(0x10001), uint32(0x10005), uint32(savesStore)).Bytes())
	case opStorageInfo:
		n := map[uint32]string{0x10001: "1: SD Card", 0x10005: "5: SD Card install", savesStore: "7: Saves"}[a[0]]
		send(new(w).p(uint16(4), uint16(2), uint16(0), uint64(256<<30), uint64(64<<30), uint32(0), n, "").Bytes())
	case opObjectHandles:
		p := a[2]
		if p == rootParent {
			p = 0
		}
		var ids []uint32
		for _, o := range f.objs {
			if o.store == a[0] && o.parent == p {
				ids = append(ids, o.id)
			}
		}
		send(new(w).p(uint32(len(ids)), ids).Bytes())
	case opObjectInfo:
		o := find(a[0])
		fm, as, sz := uint16(0x3000), uint16(0), uint32(min(o.size, unknown32))
		if o.folder {
			fm, as = 0x3001, 1
		}
		send(new(w).p(o.store, fm, uint16(0), sz, uint16(0), make([]byte, 24), o.parent, as, make([]byte, 8), o.name, "", "20261229T101112", "").Bytes())
	case opGetPropValue:
		send(new(w).p(uint64(find(a[0]).size)).Bytes())
	case opDelete:
		find(a[0])
		var keep []fobj
		for _, o := range f.objs {
			if o.id != a[0] {
				keep = append(keep, o)
			}
		}
		f.objs = keep
	case opMove:
		for i := range f.objs {
			if f.objs[i].id == a[0] {
				if f.objs[i].parent = a[2]; a[2] == rootParent {
					f.objs[i].parent = 0
				}
			}
		}
	case opGetPartial:
		o := find(a[0])
		if b, ok := f.files[o.id]; ok {
			send(b[a[1]:min(int(a[1]+a[2]), len(b))])
			break
		}
		send(body(o.id, int64(a[1]), int(min(int64(a[2]), o.size-int64(a[1])))))
	case opGetObject:
		o := find(a[0])
		if o.size < 1<<32-13 {
			send(body(o.id, 0, int(o.size)))
			break
		}
		off, first := int64(0), true
		h := hdr(unknown32, 2, op)
		f.stream = func() []byte {
			if first {
				first = false
				off = 500
				return append(h, body(o.id, 0, 500)...)
			}
			n := min(o.size-off, bufSize)
			if n <= 0 {
				if f.zlp && (o.size+12)%512 == 0 {
					f.zlp = false
					return []byte{}
				}
				return nil
			}
			d := make([]byte, n) // великі файли: нулі, щоб тест був швидким
			off += n
			return d
		}
	default:
		rc = 0x2005
	}
	f.q = append(f.q, hdr(12, 3, rc))
	return len(r), nil
}

func run(t *testing.T, f *fake) (string, *app, func()) {
	d := t.TempDir()
	d, _ = filepath.EvalSymlinks(d)
	a := &app{stateFile: d + "/switch.json", dir: d + "/Switch", cmds: make(chan string)}
	first := true
	a.open = func() (pipe, error) {
		if first {
			first = false
			return f, nil
		}
		return nil, errNone
	}
	done := make(chan bool)
	go func() { a.loop(); close(done) }()
	for i := 0; !mounted(a.dir); i++ {
		if i > 100 {
			t.Fatal("не змонтувалось")
		}
		time.Sleep(100 * time.Millisecond)
	}
	return a.dir, a, func() { close(a.cmds); <-done }
}

func objs(big int64) []fobj {
	return []fobj{
		{1, 0x10001, 0, "atmosphere", 0, true},
		{2, 0x10001, 1, "Zelda™ & Її пригоди #1?.txt", 3_000_001, false},
		{3, 0x10001, 0, "empty.bin", 0, false},
		{4, 0x10007, 0, "same", 500, false},
		{5, 0x10007, 0, "same", 512*1024 - 12, false},
		{6, 0x10007, 0, "Game: X", 0, true},
		{7, 0x10007, 6, "a/b.sav", 1000, false},
		{8, 0x10001, 1, "big.nsp", big, false},
	}
}

func check(t *testing.T, p string, id uint32, n int) {
	b, err := readFile(p)
	if err != nil || sha256.Sum256(b) != sha256.Sum256(body(id, 0, n)) {
		t.Fatalf("%s: %v, %d байтів", p, err, len(b))
	}
}

func testMount(t *testing.T, part bool) {
	f := &fake{objs: objs(5<<30 + 700), part: part}
	dir, a, stop := run(t, f)
	sd := dir + "/1. SD Card"
	if _, err := os.Stat(sd); err != nil {
		es, _ := os.ReadDir(dir)
		t.Fatal(err, es)
	}
	check(t, sd+"/atmosphere/Zelda™ & Її пригоди #1?.txt", 2, 3_000_001)
	check(t, sd+"/empty.bin", 3, 0)
	check(t, dir+"/7. Saves/same", 4, 500)
	check(t, dir+"/7. Saves/same (5)", 5, 512*1024-12)
	check(t, dir+"/7. Saves/Game - X/a_b.sav", 7, 1000)
	if st, err := os.Stat(sd + "/atmosphere/big.nsp"); err != nil || st.Size() != 5<<30+700 {
		t.Fatal("великий файл", err, st)
	}
	if err := os.WriteFile(dir+"/7. Saves/x", []byte("x"), 0o644); err == nil {
		t.Fatal("запис у сейви мав бути заборонений")
	}
	if os.Remove(dir+"/7. Saves/Game - X/a_b.sav") == nil {
		t.Fatal("видалення сейва мало бути заборонене")
	}
	a.cmds <- "eject"
	time.Sleep(time.Second)
	if mounted(dir) {
		t.Fatal("не вийнялось")
	}
	a.cmds <- "open"
	time.Sleep(time.Second)
	if !mounted(dir) {
		t.Fatal("не під’єдналось знову")
	}
	f.gone.Store(true)
	time.Sleep(5 * time.Second)
	if mounted(dir) {
		t.Fatal("висить після від’єднання")
	}
	stop()
}

func TestPartial(t *testing.T) { testMount(t, true) }
func TestWhole(t *testing.T)   { testMount(t, false) }

func TestBigStream(t *testing.T) {
	const size = 4<<30 + 512*3 - 12
	for _, zlp := range []bool{false, true} {
		m, err := openMTP(&fake{objs: objs(size), zlp: zlp})
		if err != nil {
			t.Fatal(err)
		}
		var n int64
		if err := m.runSized(count{&n}, size, opGetObject, 8); err != nil || n != size {
			t.Fatal(zlp, err, n)
		}
		if _, err := m.storages(); err != nil {
			t.Fatal("сеанс збився:", err)
		}
	}
}

type count struct{ n *int64 }

func (c count) Write(b []byte) (int, error) { *c.n += int64(len(b)); return len(b), nil }

func same(t *testing.T, p string, want []byte) {
	t.Helper()
	b, err := readFile(p)
	if err != nil || !bytes.Equal(b, want) {
		t.Fatalf("%s: %v, %d байтів замість %d", p, err, len(b), len(want))
	}
}

func TestWrite(t *testing.T) {
	cacheFor = 0
	defer func() { cacheFor = 30 * time.Second }()
	f := &fake{objs: objs(100), part: true, files: map[uint32][]byte{}}
	dir, a, stop := run(t, f)
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	sd := dir + "/1. SD Card"
	ok(os.Mkdir(sd+"/Нова папка й", 0o755))
	d := sd + "/Нова папка й"
	for _, n := range []int{1, 500, 512*1024 - 12, 512 * 1024, 3_000_000, 20_000_000} {
		ok(os.WriteFile(d+"/файл", body(9, 0, n), 0o644)) // і перезапис
		same(t, d+"/файл", body(9, 0, n))
		if len(f.files[f.last]) != n {
			t.Fatal("на Switch не той розмір", n)
		}
	}
	ok(os.WriteFile(d+"/порожній", nil, 0o644))
	same(t, d+"/порожній", nil)
	ok(os.Rename(d+"/файл", d+"/інший"))
	ok(os.Rename(d+"/інший", sd+"/atmosphere/moved.bin"))
	same(t, sd+"/atmosphere/moved.bin", body(9, 0, 20_000_000))
	ok(os.WriteFile(d+"/.DS_Store", []byte("junk"), 0o644))
	ok(os.WriteFile(d+"/._x", []byte("junk"), 0o644))
	if os.Remove(d) == nil {
		t.Fatal("непорожня папка видалилась")
	}
	// невдалий перезапис не повинен зіпсувати старий файл
	f.mu.Lock()
	f.failAt = 1
	f.mu.Unlock()
	if os.WriteFile(sd+"/atmosphere/moved.bin", body(3, 0, 700), 0o644) == nil {
		t.Log("macOS не повідомила про помилку запису")
	}
	kept := false
	for _, o := range f.objs {
		kept = kept || o.name == "moved.bin" && len(f.files[o.id]) == 20_000_000
	}
	if !kept {
		t.Fatal("старий файл втрачено")
	}
	// обрив посеред передачі: з’єднання живе, обрубка на Switch немає
	u, _ := exec.Command("/bin/sh", "-c", "mount | sed -n 's|^\\(http[^ ]*\\) on .*"+t.Name()+".*|\\1|p'").Output()
	exec.Command("/usr/bin/curl", "-s", "-m", "1", "--limit-rate", "2M", "-T", src0(t), strings.TrimSpace(string(u))+"1.%20SD%20Card/cut.bin").Run()
	time.Sleep(500 * time.Millisecond)
	f.mu.Lock()
	for _, o := range f.objs {
		if o.name == "cut.bin" {
			t.Error("обрубок лишився")
		}
	}
	f.mu.Unlock()
	// різні назви не зливаються, показуємо їх так, як назвав користувач
	for i, n := range []string{"тест.txt", "test.txt", "Тёст.txt"} {
		ok(os.WriteFile(d+"/"+n, []byte{byte(i)}, 0o644))
	}
	for i, n := range []string{"тест.txt", "test.txt", "Тёст.txt"} {
		same(t, d+"/"+n, []byte{byte(i)})
	}
	// NSP на встановлення: порожнього файлу Switch не бачить
	f.log = nil
	src := t.TempDir() + "/game.nsp"
	ok(os.WriteFile(src, body(1, 0, 5_000_000), 0o644))
	out, err := exec.Command("/bin/cp", src, dir+"/5. SD Card install/").CombinedOutput()
	if err != nil {
		t.Fatal(string(out))
	}
	if len(f.log) != 1 || len(f.files[f.last]) != 5_000_000 {
		t.Fatal("встановлення:", f.log)
	}
	// надсилання повз Finder: папка з файлом, наявне пропускаємо
	in := t.TempDir() + "/Моя гра"
	ok(os.MkdirAll(in+"/data", 0o755))
	ok(os.WriteFile(in+"/data/1.bin", body(2, 0, 3_000_000), 0o644))
	ok(os.WriteFile(in+"/.DS_Store", []byte("x"), 0o644))
	for i, want := range []string{fmt.Sprintf(T("Надіслано файлів: %d"), 1), fmt.Sprintf(T("Надіслано файлів: %d")+T(", уже були: %d"), 0, 1)} {
		j, _ := json.Marshal(sendJob{To: d, Files: []string{in}})
		a.cmds <- "send " + string(j)
		for k := 0; k < 100; k++ {
			a.mu.Lock()
			s := a.text
			a.mu.Unlock()
			if s == want {
				break
			}
			if k == 99 {
				t.Fatal(i, s)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	same(t, d+"/Моя гра/data/1.bin", body(2, 0, 3_000_000))
	ok(os.RemoveAll(d))
	if _, err := os.Stat(d); err == nil {
		t.Fatal("папка лишилась")
	}
	for _, o := range f.objs {
		if strings.ContainsFunc(o.name, func(c rune) bool { return c > 127 }) && o.id >= 1000 {
			t.Fatal("DBI зіпсує назву:", o.name)
		}
		if isJunk(o.name) || strings.HasSuffix(o.name, ".cdold") {
			t.Fatal("сміття на Switch:", o.name)
		}
	}
	stop()
}

func src0(t *testing.T) string {
	p := t.TempDir() + "/src"
	if err := os.WriteFile(p, body(1, 0, 10_000_000), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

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
