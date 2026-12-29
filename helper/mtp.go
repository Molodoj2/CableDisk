package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf16"
)

// Клієнт MTP: читання, запис, видалення, перейменування.

const (
	opDeviceInfo    = 0x1001
	opOpenSession   = 0x1002
	opCloseSession  = 0x1003
	opStorageIDs    = 0x1004
	opStorageInfo   = 0x1005
	opObjectHandles = 0x1007
	opObjectInfo    = 0x1008
	opGetObject     = 0x1009
	opDelete        = 0x100B
	opSendInfo      = 0x100C
	opSendObject    = 0x100D
	opMove          = 0x1019
	opGetPartial    = 0x101B
	opGetPropValue  = 0x9803
	opSetPropValue  = 0x9804
	opSendPropList  = 0x9808
	opGetPartial64  = 0x95C1

	propSize  = 0xDC04
	propName  = 0xDC07
	respOK    = 0x2001
	respOpen  = 0x201E
	unknown32 = 0xFFFFFFFF
	bufSize   = 512 * 1024
)

type pipe interface {
	io.Reader // одне читання = одна USB-передача
	io.Writer
	Close()
	packet() int
	present() bool
	slow(bool) // довге очікування: Switch записує або встановлює
}

type respError uint16

func (e respError) Error() string {
	return fmt.Sprintf(T("Switch відповів кодом 0x%04X"), uint16(e))
}

type mtp struct {
	mu    sync.Mutex
	p     pipe
	tid   uint32
	buf   []byte
	ops   map[uint16]bool
	model string
	dmu   sync.Mutex
	dead  error       // після збою USB сеанс більше не використовується
	busy  atomic.Bool // триває передача файлу на Switch
}

type object struct {
	id     uint32
	name   string
	size   int64
	folder bool
	mod    time.Time
}

type storage struct {
	id         uint32
	name       string
	size, free int64
	readOnly   bool
}

func openMTP(p pipe) (*mtp, error) {
	m := &mtp{p: p, buf: make([]byte, bufSize), ops: map[uint16]bool{}}
	info, err := m.get(opDeviceInfo)
	if err != nil {
		return nil, err
	}
	d := &dec{b: info}
	d.u16()
	d.u32()
	d.u16()
	d.str()
	d.u16()
	for n := d.u32(); n > 0 && d.err == nil; n-- {
		m.ops[d.u16()] = true
	}
	for i := 0; i < 4; i++ { // події, властивості, формати
		d.skip(2 * int(d.u32()))
	}
	d.str()
	m.model = d.str()
	m.mu.Lock()
	m.tid = 0
	m.mu.Unlock()
	if _, err := m.get(opOpenSession, 1); err != nil && err != respError(respOpen) {
		return nil, err
	}
	return m, nil
}

func (m *mtp) close() {
	if m.failed() == nil {
		m.get(opCloseSession)
	}
	m.kill(errors.New(T("сеанс закрито")))
	m.mu.Lock() // чекаємо, доки закінчиться остання команда
	defer m.mu.Unlock()
	m.p.Close()
}

func (m *mtp) failed() error {
	m.dmu.Lock()
	defer m.dmu.Unlock()
	return m.dead
}

func (m *mtp) kill(err error) {
	m.dmu.Lock()
	m.dead = err
	m.dmu.Unlock()
}

// run виконує одну команду; дані відповіді йдуть у w.
func (m *mtp) run(w io.Writer, code uint16, args ...uint32) error {
	return m.runSized(w, -1, code, args...)
}

// runSized потрібен файлам понад 4 ГБ: їхня довжина не влазить у заголовок MTP,
// тож кінець визначаємо за розміром файлу або коротким пакетом.
func (m *mtp) runSized(w io.Writer, want int64, code uint16, args ...uint32) error {
	_, err := m.do(w, want, nil, 0, code, args...)
	return err
}

// send виконує команду, яка передає size байтів на Switch.
func (m *mtp) send(r io.Reader, size int64, code uint16, args ...uint32) ([]uint32, error) {
	return m.do(io.Discard, -1, r, size, code, args...)
}

func (m *mtp) do(w io.Writer, want int64, src io.Reader, size int64, code uint16, args ...uint32) ([]uint32, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.exec(w, want, src, size, code, args...)
}

// exec = do, коли m.mu уже взято: так дві команди запису йдуть підряд.
func (m *mtp) exec(w io.Writer, want int64, src io.Reader, size int64, code uint16, args ...uint32) (params []uint32, err error) {
	if err := m.failed(); err != nil {
		return nil, err
	}
	defer func() {
		var re respError
		if err != nil && err != errSource && !errors.As(err, &re) {
			m.kill(err)
		}
	}()
	id := m.tid
	m.tid++
	req := binary.LittleEndian.AppendUint32(nil, uint32(12+4*len(args)))
	req = binary.LittleEndian.AppendUint16(req, 1)
	req = binary.LittleEndian.AppendUint16(req, code)
	req = binary.LittleEndian.AppendUint32(req, id)
	for _, a := range args {
		req = binary.LittleEndian.AppendUint32(req, a)
	}
	if _, err := m.p.Write(req); err != nil {
		return nil, err
	}
	if src != nil {
		m.p.slow(true)
		defer m.p.slow(false)
		var cut bool
		if cut, err = m.push(src, size, code, id); err != nil {
			return nil, err
		}
		if cut {
			defer func() {
				if err == nil {
					params, err = nil, errSource
				}
			}()
		}
	}
	for {
		n, err := m.p.Read(m.buf)
		if err != nil {
			return nil, err
		}
		if n == 0 { // порожній пакет після даних
			continue
		}
		if n < 12 {
			return nil, errors.New(T("обірвана відповідь MTP"))
		}
		h := m.buf[:n]
		size, typ, rc := binary.LittleEndian.Uint32(h), binary.LittleEndian.Uint16(h[4:]), binary.LittleEndian.Uint16(h[6:])
		if binary.LittleEndian.Uint32(h[8:]) != id {
			continue // хвіст попереднього сеансу
		}
		switch typ {
		case 3:
			if rc != respOK {
				return nil, respError(rc)
			}
			for p := h[12:min(int(size), n)]; len(p) >= 4; p = p[4:] {
				params = append(params, binary.LittleEndian.Uint32(p))
			}
			return params, nil
		case 2:
			left, open := int64(size)-12, false
			if size == unknown32 {
				left, open = want, want < 0
			}
			if err := m.data(w, h[12:], left, open, n); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf(T("невідомий контейнер MTP %d"), typ)
		}
	}
}

// push передає дані на Switch одним потоком: заголовок і файл.
func (m *mtp) push(src io.Reader, size int64, code uint16, id uint32) (cut bool, err error) {
	total := uint32(unknown32)
	if size+12 < unknown32 {
		total = uint32(size + 12)
	}
	b := binary.LittleEndian.AppendUint32(m.buf[:0], total)
	b = binary.LittleEndian.AppendUint16(b, 2)
	b = binary.LittleEndian.AppendUint16(b, code)
	b = binary.LittleEndian.AppendUint32(b, id)
	have := len(b)
	for left := size; ; {
		n := int(min(left, int64(bufSize-have)))
		if _, err := io.ReadFull(src, m.buf[have:have+n]); err != nil {
			if left > padMax {
				return true, fmt.Errorf(T("файл обірвався під час копіювання: %w"), err)
			}
			// Недописану команду DBI не пробачає, тож добиваємо нулями,
			// а сам файл потім видаляємо.
			cut, src = true, zeros{}
			clear(m.buf[have : have+n])
		}
		left -= int64(n)
		if _, err := m.p.Write(m.buf[:have+n]); err != nil {
			return cut, err
		}
		have = 0
		if left == 0 {
			break
		}
	}
	if (size+12)%int64(m.p.packet()) == 0 {
		_, err := m.p.Write(nil)
		return cut, err
	}
	return cut, nil
}

const padMax = 512 << 20

var errSource = errors.New(T("файл обірвався під час копіювання"))

type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }

func (m *mtp) data(w io.Writer, first []byte, left int64, open bool, n int) error {
	var werr error
	b := first
	for {
		if !open && int64(len(b)) > left {
			return errors.New(T("зайві дані у відповіді MTP"))
		}
		if werr == nil {
			_, werr = w.Write(b) // при помилці дочитуємо, щоб не збити сеанс
		}
		left -= int64(len(b))
		if open && n%m.p.packet() != 0 || !open && left == 0 {
			if werr != nil {
				return respError(0)
			}
			return nil
		}
		var err error
		if n, err = m.p.Read(m.buf); err != nil {
			return err
		}
		if n == 0 {
			if open {
				return nil
			}
			return io.ErrUnexpectedEOF
		}
		b = m.buf[:n]
	}
}

type sink struct{ b []byte }

func (s *sink) Write(p []byte) (int, error) { s.b = append(s.b, p...); return len(p), nil }

func (m *mtp) get(code uint16, args ...uint32) ([]byte, error) {
	var s sink
	err := m.run(&s, code, args...)
	return s.b, err
}

func (m *mtp) storages() ([]storage, error) {
	b, err := m.get(opStorageIDs)
	if err != nil {
		return nil, err
	}
	d := &dec{b: b}
	var out []storage
	for n := d.u32(); n > 0 && d.err == nil; n-- {
		id := d.u32()
		b, err := m.get(opStorageInfo, id)
		if err != nil {
			var re respError
			if errors.As(err, &re) {
				continue
			}
			return nil, err
		}
		i := &dec{b: b}
		i.skip(4)
		ro := i.u16() != 0
		s := storage{id: id, readOnly: ro, size: int64(i.u64()), free: int64(i.u64())}
		i.u32()
		if s.name = i.str(); s.name == "" {
			s.name = i.str()
		}
		if s.name == "" {
			s.name = fmt.Sprintf(T("Сховище %X"), id)
		}
		out = append(out, s)
	}
	return out, d.err
}

// list повертає вміст папки; parent 0xFFFFFFFF означає корінь сховища.
func (m *mtp) list(store, parent uint32) ([]object, error) {
	b, err := m.get(opObjectHandles, store, 0, parent)
	if err != nil {
		return nil, err
	}
	d := &dec{b: b}
	var out []object
	for n := d.u32(); n > 0 && d.err == nil; n-- {
		id := d.u32()
		b, err := m.get(opObjectInfo, id)
		if err != nil {
			var re respError
			if errors.As(err, &re) {
				continue
			}
			return nil, err
		}
		i := &dec{b: b}
		i.u32()
		format := i.u16()
		i.u16()
		size := i.u32()
		i.skip(2 + 4*6) // формат мініатюри та шість полів розмірів
		i.u32()         // батьківська папка
		assoc := i.u16()
		i.skip(8)
		o := object{id: id, name: i.str(), size: int64(size)}
		i.str()
		o.mod = mtpTime(i.str())
		o.folder = format == 0x3001 || assoc == 1
		if o.folder {
			o.size = 0
		} else if size == unknown32 {
			if v, err := m.get(opGetPropValue, id, propSize); err == nil && len(v) >= 8 {
				o.size = int64(binary.LittleEndian.Uint64(v))
			}
		}
		out = append(out, o)
	}
	return out, d.err
}

// partial читає шматок файлу; false означає, що Switch так не вміє.
func (m *mtp) canPartial(size int64) bool {
	return m.ops[opGetPartial64] || m.ops[opGetPartial] && size < unknown32
}

func (m *mtp) partial(id uint32, off int64, n int) ([]byte, error) {
	if m.ops[opGetPartial64] {
		return m.get(opGetPartial64, id, uint32(off), uint32(off>>32), uint32(n))
	}
	return m.get(opGetPartial, id, uint32(off), uint32(n))
}

func mtpTime(s string) time.Time {
	if len(s) >= 15 {
		if t, err := time.ParseInLocation("20060102T150405", s[:15], time.Local); err == nil {
			return t
		}
	}
	return time.Time{}
}

type dec struct {
	b   []byte
	err error
}

func (d *dec) take(n int) []byte {
	if n < 0 || n > len(d.b) {
		d.err = io.ErrUnexpectedEOF
		d.b = nil
		return make([]byte, 8)
	}
	r := d.b[:n]
	d.b = d.b[n:]
	return r
}
func (d *dec) skip(n int)  { d.take(n) }
func (d *dec) u8() uint8   { return d.take(1)[0] }
func (d *dec) u16() uint16 { return binary.LittleEndian.Uint16(d.take(2)) }
func (d *dec) u32() uint32 { return binary.LittleEndian.Uint32(d.take(4)) }
func (d *dec) u64() uint64 { return binary.LittleEndian.Uint64(d.take(8)) }
func (d *dec) str() string {
	n := int(d.u8())
	if n == 0 || d.err != nil {
		return ""
	}
	u := make([]uint16, n)
	for i := range u {
		u[i] = d.u16()
	}
	for len(u) > 0 && u[len(u)-1] == 0 {
		u = u[:len(u)-1]
	}
	return string(utf16.Decode(u))
}

func mtpString(b []byte, s string) []byte {
	if s == "" {
		return append(b, 0)
	}
	u := append(utf16.Encode([]rune(s)), 0)
	b = append(b, byte(len(u)))
	for _, c := range u {
		b = binary.LittleEndian.AppendUint16(b, c)
	}
	return b
}

func bufRead(b []byte) (io.Reader, int64) { return bytes.NewReader(b), int64(len(b)) }

var errNoSupport = errors.New(T("Switch цього не підтримує"))

// create створює файл або папку й повертає номер нового об’єкта.
func (m *mtp) create(store, parent uint32, name string, folder bool, src io.Reader, size int64) (uint32, error) {
	if len(utf16.Encode([]rune(name))) > 254 {
		return 0, errNoSupport
	}
	if size > 16<<20 {
		m.busy.Store(true)
		defer m.busy.Store(false)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	send := func(r io.Reader, size int64, code uint16, args ...uint32) ([]uint32, error) {
		return m.exec(io.Discard, -1, r, size, code, args...)
	}
	format := uint32(0x3000)
	if folder {
		format, size = 0x3001, 0
	}
	var p []uint32
	var err error
	if size >= unknown32 {
		if !m.ops[opSendPropList] {
			return 0, errNoSupport
		}
		b := binary.LittleEndian.AppendUint32(nil, 1)
		b = binary.LittleEndian.AppendUint32(b, 0)
		b = binary.LittleEndian.AppendUint16(b, propName)
		b = binary.LittleEndian.AppendUint16(b, 0xFFFF)
		b = mtpString(b, name)
		r, n := bufRead(b)
		p, err = send(r, n, opSendPropList, store, parent, format, uint32(size>>32), uint32(size))
	} else {
		b := binary.LittleEndian.AppendUint32(nil, store)
		b = binary.LittleEndian.AppendUint16(b, uint16(format))
		b = binary.LittleEndian.AppendUint16(b, 0)
		b = binary.LittleEndian.AppendUint32(b, uint32(size))
		b = append(b, make([]byte, 26)...)
		b = binary.LittleEndian.AppendUint32(b, parent)
		assoc := uint16(0)
		if folder {
			assoc = 1
		}
		b = binary.LittleEndian.AppendUint16(b, assoc)
		b = append(b, make([]byte, 8)...)
		b = mtpString(b, name)
		now := time.Now().Format("20060102T150405")
		b = mtpString(mtpString(b, now), now)
		b = append(b, 0)
		r, n := bufRead(b)
		p, err = send(r, n, opSendInfo, store, parent)
	}
	if err != nil {
		return 0, err
	}
	if len(p) < 3 {
		return 0, errors.New(T("Switch не повернув номер файлу"))
	}
	if !folder {
		if _, err := send(src, size, opSendObject); err != nil {
			return p[2], err
		}
	}
	return p[2], nil
}

func (m *mtp) remove(id uint32) error { return m.run(io.Discard, opDelete, id, 0) }

func (m *mtp) rename(id uint32, name string) error {
	if !m.ops[opSetPropValue] {
		return errNoSupport
	}
	r, n := bufRead(mtpString(nil, name))
	_, err := m.send(r, n, opSetPropValue, id, propName)
	return err
}

func (m *mtp) move(id, store, parent uint32) error {
	if !m.ops[opMove] {
		return errNoSupport
	}
	return m.run(io.Discard, opMove, id, store, parent)
}
