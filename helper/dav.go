package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/unicode/norm"
)

// WebDAV: корінь = сховища Switch, далі папки й файли.

const (
	rootParent = 0xFFFFFFFF
	chunk      = 1 << 20
)

type node struct {
	object
	store      uint32
	free, used int64
	root       bool
	mu         sync.Mutex
	kids       []*node
	read       time.Time
	readOnly   bool
	real       string            // назва на Switch, якщо відрізняється від показаної
	alias      map[string]string // справжня назва (малими) -> показана, до перепідключення
	moved      map[string]bool   // DBI і далі показує переміщене на старому місці
	pending    bool              // порожній файл, якого на Switch ще немає (id = 0) або старий вміст ще не замінено
	keep       time.Time         // щойно надісланий на встановлення: DBI не показує його у списку
}

// скільки вірити прочитаному вмісту папки
var cacheFor = 30 * time.Second

type davFS struct {
	warn   func(string) // показати помилку запису в меню: Finder про неї мовчить
	m      *mtp
	prefix string
	root   *node
	born   time.Time
	wmu    sync.Mutex // одна зміна за раз
	jmu    sync.Mutex
	junk   map[string][]byte // .DS_Store і ._*: живуть у пам’яті, на Switch не йдуть
}

func newDav(m *mtp, prefix string) *davFS {
	return &davFS{m: m, prefix: prefix, born: time.Now(), junk: map[string][]byte{}, root: &node{object: object{folder: true}, root: true}}
}

func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '/' || r < 32 {
			return '_'
		}
		return r
	}, strings.TrimSpace(s))
	// Finder показує двокрапку як «/»
	s = strings.ReplaceAll(strings.ReplaceAll(s, ": ", " - "), ":", "-")
	if s == "" || s == "." || s == ".." {
		return "_"
	}
	return norm.NFC.String(s)
}

func (n *node) known() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return !n.read.IsZero()
}

func (f *davFS) children(n *node) ([]*node, error) {
	for i := 0; i < 80 && f.m.busy.Load() && !n.known(); i++ {
		time.Sleep(100 * time.Millisecond)
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if f.m.busy.Load() { // іде копіювання: відповідаємо з пам’яті, щоб Finder не чекав
		if n.read.IsZero() {
			return nil, errBusyNow
		}
		return n.kids, nil
	}
	if !n.read.IsZero() && time.Since(n.read) < cacheFor {
		return n.kids, nil
	}
	old := map[uint32]*node{}
	for _, k := range n.kids {
		old[k.id] = k
	}
	var kids []*node
	if n.root {
		st, err := f.m.storages()
		if err != nil {
			return nil, err
		}
		for _, s := range st {
			kids = append(kids, &node{object: object{id: s.id, name: strings.Replace(s.name, ": ", ". ", 1), folder: true}, store: s.id, readOnly: s.readOnly || s.id == savesStore, free: s.free, used: s.size - s.free})
		}
	} else {
		parent := n.id
		if n.id == n.store {
			parent = rootParent
		}
		obs, err := f.m.list(n.store, parent)
		if err != nil {
			return nil, err
		}
		at := map[string]int{}
		for _, o := range obs {
			low := strings.ToLower(o.name)
			if isJunk(o.name) || n.moved[low] {
				continue
			}
			k := &node{object: o, store: n.store, readOnly: n.readOnly, real: o.name}
			if n.store == sdStore { // тут двох однакових назв не буває, це повтори DBI
				if i, ok := at[low]; ok {
					if old[kids[i].id] == nil {
						kids[i] = k
					}
					continue
				}
				at[low] = len(kids)
			}
			if s := n.alias[low]; s != "" {
				k.name = s
			}
			kids = append(kids, k)
		}
	}
	for _, k := range n.kids {
		if time.Now().Before(k.keep) && !hasName(kids, k.name) {
			kids = append(kids, k)
		}
	}
	seen := map[string]bool{}
	for i, k := range kids {
		k.name = cleanName(k.name)
		if seen[strings.ToLower(k.name)] {
			ext := path.Ext(k.name)
			k.name = fmt.Sprintf("%s (%X)%s", strings.TrimSuffix(k.name, ext), k.id, ext)
		}
		seen[strings.ToLower(k.name)] = true
		if o := old[k.id]; k.id != 0 && o != nil && o.name == k.name && o.size == k.size && o.folder == k.folder {
			kids[i] = o
		}
	}
	n.kids, n.read = kids, time.Now()
	return kids, nil
}

var (
	errNotFound = errors.New(T("немає такого файлу"))
	errBusyNow  = errors.New(T("Switch зайнятий копіюванням"))
	errReadOnly = errors.New(T("тут лише читання"))
)

// Сейви лишаємо тільки для читання: після повторного підключення DBI плутає,
// чиї вони, і запис міг би зіпсувати збереження іншої гри.
const (
	sdStore    = 0x10001
	savesStore = 0x10007
)

func isJunk(s string) bool {
	switch s {
	case ".DS_Store", ".Trashes", ".fseventsd", ".Spotlight-V100", ".TemporaryItems", ".localized", ".metadata_never_index", ".apdisk":
		return true
	}
	return strings.HasPrefix(s, "._")
}

func hasName(kids []*node, name string) bool { return byName(kids, name) != nil }

func byName(kids []*node, name string) *node {
	for _, k := range kids {
		if k.name == name {
			return k
		}
	}
	for _, k := range kids {
		if strings.EqualFold(k.name, name) {
			return k
		}
	}
	return nil
}

func (f *davFS) find(p string) (*node, error) {
	n := f.root
	for _, part := range strings.Split(strings.Trim(p, "/"), "/") {
		if part == "" {
			continue
		}
		// службові файли macOS на Switch не існують, не турбуємо його
		if isJunk(part) || !n.folder {
			return nil, errNotFound
		}
		kids, err := f.children(n)
		if err != nil {
			return nil, err
		}
		hit := byName(kids, norm.NFC.String(part))
		if hit == nil {
			return nil, errNotFound
		}
		n = hit
	}
	return n, nil
}

func (f *davFS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != f.prefix && !strings.HasPrefix(r.URL.Path, f.prefix+"/") {
		http.NotFound(w, r)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, f.prefix)
	switch r.Method {
	case "OPTIONS":
		w.Header().Set("DAV", "1, 2")
		w.Header().Set("Allow", "OPTIONS, GET, HEAD, PROPFIND, PROPPATCH, PUT, DELETE, MKCOL, MOVE, LOCK, UNLOCK")
		return
	case "GET", "HEAD", "PROPFIND", "PROPPATCH", "PUT", "DELETE", "MKCOL", "MOVE", "LOCK", "UNLOCK":
	default:
		http.Error(w, T("не підтримується"), http.StatusMethodNotAllowed)
		return
	}
	if f.junkRequest(w, r, p) || f.change(w, r, p) {
		return
	}
	n, err := f.find(p)
	if err != nil {
		f.fail(w, r, err)
		return
	}
	if r.Method == "PROPFIND" {
		f.propfind(w, r, n, p)
		return
	}
	if n.folder {
		http.Error(w, T("це папка"), http.StatusMethodNotAllowed)
		return
	}
	f.file(w, r, n)
}

func (f *davFS) fail(w http.ResponseWriter, r *http.Request, err error) {
	code := http.StatusServiceUnavailable
	var re respError
	switch {
	case err == errNotFound:
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	case err == errReadOnly, err == errNoSupport:
		code = http.StatusForbidden
	case errors.As(err, &re):
		code = http.StatusForbidden
		if re == 0x200C {
			code = http.StatusInsufficientStorage
		}
	}
	log.Printf("Switch: %s %s: %v", r.Method, r.URL.Path, err)
	if r.Method == "PUT" && f.warn != nil {
		f.warn(T("Не записано «") + path.Base(r.URL.Path) + T("»: ") + err.Error())
	}
	http.Error(w, err.Error(), code)
}

func (f *davFS) file(w http.ResponseWriter, r *http.Request, n *node) {
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("ETag", fmt.Sprintf(`"%x-%x-%x"`, n.id, n.size, f.born.Unix()))
	if n.pending {
		http.ServeContent(w, r, "", f.mtime(n), strings.NewReader(""))
		return
	}
	if f.m.busy.Load() {
		f.fail(w, r, errBusyNow)
		return
	}
	if f.m.canPartial(n.size) {
		http.ServeContent(w, r, "", f.mtime(n), &partReader{f: f, n: n})
		return
	}
	// Файл понад 4 ГБ без читання шматками: лише цілим і по порядку.
	w.Header().Set("Content-Length", fmt.Sprint(n.size))
	if r.Method == "HEAD" {
		return
	}
	if err := f.m.runSized(w, n.size, opGetObject, n.id); err != nil {
		log.Printf("Switch: %s: %v", n.name, err)
	}
}

type partReader struct {
	f   *davFS
	n   *node
	off int64
	buf []byte
}

func (p *partReader) Seek(o int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		o += p.off
	case io.SeekEnd:
		o += p.n.size
	}
	if o < 0 {
		return 0, errors.New(T("від’ємна позиція"))
	}
	if o != p.off {
		p.off, p.buf = o, nil
	}
	return o, nil
}

func (p *partReader) Read(b []byte) (int, error) {
	if len(p.buf) == 0 {
		left := p.n.size - p.off
		if left <= 0 {
			return 0, io.EOF
		}
		d, err := p.f.m.partial(p.n.id, p.off, int(min(left, chunk)))
		if err != nil {
			log.Printf("Switch: %s: %v", p.n.name, err)
			return 0, err
		}
		if len(d) == 0 {
			return 0, io.ErrUnexpectedEOF
		}
		p.buf = d
	}
	c := copy(b, p.buf)
	p.buf = p.buf[c:]
	p.off += int64(c)
	return c, nil
}

func (f *davFS) mtime(n *node) time.Time {
	if n.mod.IsZero() {
		return f.born
	}
	return n.mod
}

func (f *davFS) propfind(w http.ResponseWriter, r *http.Request, n *node, p string) {
	io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
	var b bytes.Buffer
	b.WriteString(xml.Header + `<D:multistatus xmlns:D="DAV:">`)
	p = strings.TrimSuffix(p, "/")
	if n.root {
		f.children(n) // щоб показати вільне місце
	}
	f.entry(&b, n, p)
	if n.folder && r.Header.Get("Depth") != "0" {
		kids, err := f.children(n)
		if err != nil {
			f.fail(w, r, err)
			return
		}
		for _, k := range kids {
			f.entry(&b, k, p+"/"+k.name)
		}
	}
	b.WriteString(`</D:multistatus>`)
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusMultiStatus)
	w.Write(b.Bytes())
}

func (f *davFS) entry(b *bytes.Buffer, n *node, p string) {
	href := (&url.URL{Path: f.prefix + p}).EscapedPath()
	if n.folder {
		href += "/"
	}
	b.WriteString("<D:response><D:href>")
	xml.EscapeText(b, []byte(href))
	b.WriteString("</D:href><D:propstat><D:prop>")
	if n.folder {
		b.WriteString("<D:resourcetype><D:collection/></D:resourcetype>")
	} else {
		fmt.Fprintf(b, `<D:resourcetype/><D:getcontentlength>%d</D:getcontentlength>`, n.length())
	}
	if n.root {
		n.mu.Lock()
		var free, used int64
		for _, k := range n.kids {
			if k.free > free {
				free, used = k.free, k.used
			}
		}
		n.mu.Unlock()
		fmt.Fprintf(b, "<D:quota-available-bytes>%d</D:quota-available-bytes><D:quota-used-bytes>%d</D:quota-used-bytes>", free, used)
	}
	fmt.Fprintf(b, "<D:getlastmodified>%s</D:getlastmodified>", f.mtime(n).UTC().Format(http.TimeFormat))
	b.WriteString("</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>")
}

// warm наперед читає верхні рівні папок, щоб вони відкривалися й тоді,
// коли Switch зайнятий копіюванням.
func (f *davFS) warm(done <-chan struct{}) {
	end := time.Now().Add(20 * time.Second)
	level := []*node{f.root}
	for depth := 0; depth < 4; depth++ {
		var next []*node
		for _, n := range level {
			select {
			case <-done:
				return
			default:
			}
			if time.Now().After(end) || f.m.failed() != nil {
				return
			}
			kids, err := f.children(n)
			if err != nil {
				continue
			}
			for _, k := range kids {
				if k.folder {
					next = append(next, k)
				}
			}
		}
		level = next
	}
}
