package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Клієнт adb: говорить із сервером adb напряму, без запуску команди adb щоразу.

var adbAddr = "127.0.0.1:5037"

type adbError string

func (e adbError) Error() string { return string(e) }

func adbDial(service string) (net.Conn, error) {
	c, err := net.DialTimeout("tcp", adbAddr, 3*time.Second)
	if err != nil {
		return nil, err
	}
	if err := adbAsk(c, service); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func adbAsk(c net.Conn, service string) error {
	c.SetDeadline(time.Now().Add(15 * time.Second))
	defer c.SetDeadline(time.Time{})
	if _, err := fmt.Fprintf(c, "%04x%s", len(service), service); err != nil {
		return err
	}
	st := make([]byte, 4)
	if _, err := io.ReadFull(c, st); err != nil {
		return err
	}
	switch string(st) {
	case "OKAY":
		return nil
	case "FAIL":
		s, err := adbString(c)
		if err != nil {
			return err
		}
		return adbError(s)
	}
	return fmt.Errorf(T("adb: неочікувана відповідь %q"), st)
}

func adbString(r io.Reader) (string, error) {
	h := make([]byte, 4)
	if _, err := io.ReadFull(r, h); err != nil {
		return "", err
	}
	n, err := strconv.ParseUint(string(h), 16, 16)
	if err != nil {
		return "", err
	}
	b := make([]byte, n)
	_, err = io.ReadFull(r, b)
	return string(b), err
}

func adbStart(bin string) error {
	out, err := exec.Command(bin, "start-server").CombinedOutput()
	if err != nil {
		return fmt.Errorf("adb start-server: %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// phone = один під’єднаний телефон.
type phone struct {
	serial string
	v2     bool // ls_v2: розміри понад 4 ГБ
}

func newPhone(serial string) (*phone, error) {
	c, err := adbDial("host-serial:" + serial + ":features")
	if err != nil {
		return nil, err
	}
	defer c.Close()
	s, err := adbString(c)
	if err != nil {
		return nil, err
	}
	p := &phone{serial: serial}
	for _, f := range strings.Split(s, ",") {
		p.v2 = p.v2 || f == "ls_v2"
	}
	return p, nil
}

func (p *phone) open(service string) (net.Conn, error) {
	c, err := adbDial("host:transport:" + p.serial)
	if err != nil {
		return nil, err
	}
	if err := adbAsk(c, service); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// sh виконує команду на телефоні й перевіряє код завершення.
func (p *phone) sh(cmd string) (string, error) {
	c, err := p.open("exec:{ " + cmd + "; } 2>&1; echo \"@RC=$?\"")
	if err != nil {
		return "", err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Minute))
	b, err := io.ReadAll(c)
	if err != nil {
		return "", err
	}
	s := strings.ReplaceAll(string(b), "\r\n", "\n")
	i := strings.LastIndex(s, "@RC=")
	if i < 0 {
		return "", errors.New(T("зв’язок з телефоном обірвався"))
	}
	out, rc := s[:i], strings.TrimSpace(s[i+4:])
	if rc != "0" {
		return out, adbError(fmt.Sprintf(T("код %s: %s"), rc, strings.TrimSpace(out)))
	}
	return out, nil
}

type entry struct {
	name   string
	folder bool
	size   int64
	mod    time.Time
}

func (p *phone) sync(id, arg string) (net.Conn, error) {
	c, err := p.open("sync:")
	if err != nil {
		return nil, err
	}
	b := binary.LittleEndian.AppendUint32([]byte(id), uint32(len(arg)))
	if _, err := c.Write(append(b, arg...)); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (p *phone) list(dir string) ([]entry, error) {
	id, n := "LIST", 16
	if p.v2 {
		id, n = "LIS2", 72
	}
	c, err := p.sync(id, dir+"/")
	if err != nil {
		return nil, err
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(time.Minute))
	r := bufio.NewReader(c)
	var out []entry
	big := false
	for {
		h := make([]byte, 4+n)
		if _, err := io.ReadFull(r, h); err != nil {
			return nil, err
		}
		if string(h[:4]) == "DONE" {
			break
		}
		if t := string(h[:4]); t != "DENT" && t != "DNT2" {
			return nil, fmt.Errorf(T("adb: неочікувана відповідь %q"), h[:4])
		}
		u32 := func(i int) uint32 { return binary.LittleEndian.Uint32(h[4+i:]) }
		mode, size, mod, bad := u32(0), int64(u32(4)), int64(u32(8)), false
		if p.v2 {
			bad = u32(0) != 0
			mode, size = u32(20), int64(binary.LittleEndian.Uint64(h[4+36:]))
			mod = int64(binary.LittleEndian.Uint64(h[4+52:]))
		}
		name := make([]byte, u32(n-4))
		if _, err := io.ReadFull(r, name); err != nil {
			return nil, err
		}
		s := string(name)
		kind := mode & 0o170000
		if bad || s == "." || s == ".." || !utf8.ValidString(s) || kind != 0o040000 && kind != 0o100000 {
			continue
		}
		e := entry{name: s, folder: kind == 0o040000, mod: time.Unix(mod, 0)}
		if !e.folder {
			e.size, big = size, true
		}
		out = append(out, e)
	}
	if !p.v2 && big {
		p.fixBig(dir, out)
	}
	return out, nil
}

// fixBig: старий Android повідомляє лише молодші 32 біти розміру.
func (p *phone) fixBig(dir string, l []entry) {
	s, err := p.sh("find " + quote(dir+"/") + " -maxdepth 1 -type f -size +4194303k -exec stat -c '%s %n' {} \\;")
	if err != nil {
		return
	}
	for _, line := range strings.Split(s, "\n") {
		size, name, ok := strings.Cut(line, " ")
		n, err := strconv.ParseInt(size, 10, 64)
		if !ok || err != nil {
			continue
		}
		name = name[strings.LastIndex(name, "/")+1:]
		for i := range l {
			if l[i].name == name {
				l[i].size = n
			}
		}
	}
}

// read віддає файл, починаючи з байта off.
func (p *phone) read(path string, off int64) (io.ReadCloser, error) {
	const bs = 65536
	cmd := "exec:cat " + quote(path) + " 2>/dev/null"
	if off > 0 {
		cmd = fmt.Sprintf("exec:dd if=%s bs=%d skip=%d 2>/dev/null", quote(path), bs, off/bs)
	}
	c, err := p.open(cmd)
	if err != nil {
		return nil, err
	}
	if _, err := io.CopyN(io.Discard, c, off%bs); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

// write кладе файл під тимчасовою назвою, а тоді ставить на місце: якщо
// передача обірветься, стара версія лишиться цілою. want < 0 = розмір невідомий.
func (p *phone) write(path string, r io.Reader, want int64) error {
	i := strings.LastIndex(path, "/")
	tmp := fmt.Sprintf("%s/.cabledisk-%x.tmp", path[:i], time.Now().UnixNano())
	n, err := p.push(tmp, r)
	if err == nil && want >= 0 && n != want {
		err = fmt.Errorf(T("файл обірвався: %d байтів із %d"), n, want)
	}
	if err == nil {
		_, err = p.sh("mv -f " + quote(tmp) + " " + quote(path))
	}
	if err != nil {
		p.sh("rm -f " + quote(tmp))
	}
	return err
}

func (p *phone) push(path string, r io.Reader) (int64, error) {
	c, err := p.sync("SEND", path+",33188")
	if err != nil {
		return 0, err
	}
	defer c.Close()
	b := make([]byte, 8+65536)
	var sent int64
	for {
		n, err := io.ReadFull(r, b[8:])
		if n > 0 {
			copy(b, "DATA")
			binary.LittleEndian.PutUint32(b[4:], uint32(n))
			c.SetWriteDeadline(time.Now().Add(2 * time.Minute))
			if _, werr := c.Write(b[:8+n]); werr != nil {
				if s := syncStatus(c); s != nil { // телефон пояснив, чому відмовив
					return sent, s
				}
				return sent, werr
			}
			sent += int64(n)
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
		if err != nil {
			return sent, err
		}
	}
	if b, ok := r.(*bodyReader); ok && b.err != nil && b.err != io.EOF {
		return sent, b.err
	}
	copy(b, "DONE")
	binary.LittleEndian.PutUint32(b[4:], uint32(time.Now().Unix()))
	if _, err := c.Write(b[:8]); err != nil {
		return sent, err
	}
	return sent, syncStatus(c)
}

// bodyReader запам’ятовує справжню помилку читання: io.ReadFull ховає її,
// коли обрив трапляється посеред блоку.
type bodyReader struct {
	r   io.Reader
	err error
}

func (b *bodyReader) Read(p []byte) (int, error) {
	n, err := b.r.Read(p)
	if err != nil {
		b.err = err
	}
	return n, err
}

func syncStatus(c net.Conn) error {
	c.SetReadDeadline(time.Now().Add(5 * time.Minute))
	h := make([]byte, 8)
	if _, err := io.ReadFull(c, h); err != nil {
		return err
	}
	if string(h[:4]) == "OKAY" {
		return nil
	}
	m := make([]byte, min(binary.LittleEndian.Uint32(h[4:]), 4096))
	io.ReadFull(c, m)
	return adbError(strings.TrimSpace(string(m)))
}
