package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/unicode/norm"
)

// WebDAV-диск телефону: у корені пам’ять телефону й картки, далі файли.

const cacheFor = 5 * time.Second

var (
	errNotFound = errors.New(T("немає такого файлу"))
	errDenied   = errors.New(T("тут не можна"))
	errExists   = errors.New(T("така назва вже є"))
	errNotEmpty = errors.New(T("папка не порожня"))
	cardName    = regexp.MustCompile(`^[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}$`)
)

type listing struct {
	at time.Time
	l  []entry
}

type davFS struct {
	p      *phone
	prefix string
	born   time.Time
	wmu    sync.Mutex
	mu     sync.Mutex
	gen    int                // змінюється з кожним записом: застарілий список не зберігаємо
	dirs   map[string]listing // шлях на телефоні -> вміст
	junk   map[string][]byte  // .DS_Store і ._*: лише в пам’яті, на телефон не йдуть
	scan   chan string
	warn   func(string) // показати помилку запису в меню: Finder про неї мовчить
}

func newDav(p *phone, prefix string) *davFS {
	return &davFS{p: p, prefix: prefix, born: time.Now(), dirs: map[string]listing{}, junk: map[string][]byte{}, scan: make(chan string, 1000)}
}

// node = те, на що вказує адреса. real порожній лише для кореня.
type node struct {
	entry
	real   string
	volume bool // сама пам’ять телефону чи картка: її не можна видалити
}

func isJunk(s string) bool {
	switch s {
	case ".DS_Store", ".Trashes", ".fseventsd", ".Spotlight-V100", ".TemporaryItems", ".localized", ".apdisk":
		return true
	}
	return strings.HasPrefix(s, "._")
}

// Порожні позначки кореня: без індексації й без мініатюр, інакше macOS
// почала б викачувати з телефону всі фото.
func isMark(p string) bool {
	switch p {
	case "/.metadata_never_index", "/.metadata_direct_scope_only", "/.ql_disablethumbnails":
		return true
	}
	return false
}

func hidden(s string) bool {
	return isJunk(s) || strings.HasPrefix(s, ".cabledisk-") && strings.HasSuffix(s, ".tmp")
}

func (f *davFS) volumes() ([]node, error) {
	out := []node{{entry{name: T("Пам’ять телефону"), folder: true, mod: f.born}, "/sdcard", true}}
	l, err := f.list("/storage")
	if err != nil {
		return nil, err
	}
	for _, e := range l {
		if e.folder && cardName.MatchString(e.name) {
			out = append(out, node{entry{name: T("Картка ") + e.name, folder: true, mod: f.born}, "/storage/" + e.name, true})
		}
	}
	return out, nil
}

func (f *davFS) list(real string) ([]entry, error) {
	f.mu.Lock()
	c, ok := f.dirs[real]
	gen := f.gen
	f.mu.Unlock()
	if ok && time.Since(c.at) < cacheFor {
		return c.l, nil
	}
	at := time.Now()
	l, err := f.p.list(real)
	if err != nil {
		return nil, err
	}
	var out []entry
	for _, e := range l {
		if !hidden(e.name) {
			out = append(out, e)
		}
	}
	f.mu.Lock()
	if len(f.dirs) > 2000 {
		f.dirs = map[string]listing{}
	}
	if gen == f.gen {
		f.dirs[real] = listing{at, out}
	}
	f.mu.Unlock()
	return out, nil
}

func (f *davFS) forget(real string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gen++
	for k := range f.dirs {
		if k == path.Dir(real) || k == real || strings.HasPrefix(k, real+"/") {
			delete(f.dirs, k)
		}
	}
}

func (f *davFS) kids(n node) ([]node, error) {
	if n.real == "" {
		return f.volumes()
	}
	l, err := f.list(n.real)
	if err != nil {
		return nil, err
	}
	out := make([]node, len(l))
	for i, e := range l {
		out[i] = node{entry: e, real: n.real + "/" + e.name}
	}
	return out, nil
}

func (f *davFS) find(p string) (node, error) {
	n := node{entry: entry{folder: true, mod: f.born}}
	for _, part := range strings.Split(strings.Trim(p, "/"), "/") {
		if part == "" {
			continue
		}
		if !n.folder || part == "." || part == ".." {
			return n, errNotFound
		}
		kids, err := f.kids(n)
		if err != nil {
			return n, err
		}
		k, ok := byName(kids, part)
		if !ok {
			return n, errNotFound
		}
		n = k
	}
	return n, nil
}

func byName(kids []node, name string) (node, bool) {
	for _, k := range kids {
		if k.name == name {
			return k, true
		}
	}
	name = norm.NFC.String(name)
	for _, k := range kids {
		if norm.NFC.String(k.name) == name {
			return k, true
		}
	}
	return node{}, false
}

// place = де має бути файл: папка, назва й те, що там уже лежить.
type place struct {
	real string
	old  node
	has  bool
}

func (f *davFS) place(p string) (place, error) {
	dir, name := path.Split(strings.TrimSuffix(p, "/"))
	d, err := f.find(dir)
	if err != nil {
		return place{}, err
	}
	if d.real == "" || !d.folder || name == "" || name == "." || name == ".." || strings.ContainsRune(name, 0) {
		return place{}, errDenied
	}
	kids, err := f.kids(d)
	if err != nil {
		return place{}, err
	}
	if o, ok := byName(kids, name); ok {
		return place{o.real, o, true}, nil
	}
	return place{real: d.real + "/" + norm.NFC.String(name)}, nil
}

func (f *davFS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != f.prefix && !strings.HasPrefix(r.URL.Path, f.prefix+"/") {
		http.NotFound(w, r)
		return
	}
	p := strings.TrimPrefix(r.URL.Path, f.prefix)
	if len(p) > 1 {
		p = strings.TrimSuffix(p, "/")
	}
	if p == "" {
		p = "/"
	}
	code, err := 0, error(nil)
	switch {
	case r.Method == "OPTIONS":
		w.Header().Set("DAV", "1, 2")
		w.Header().Set("Allow", "OPTIONS, GET, HEAD, PROPFIND, PROPPATCH, PUT, DELETE, MKCOL, COPY, MOVE, LOCK, UNLOCK")
		return
	case r.Method == "LOCK":
		f.lock(w, r)
		return
	case r.Method == "UNLOCK":
		code = http.StatusNoContent
	case r.Method == "PROPPATCH":
		f.proppatch(w, r, p)
		return
	case isMark(p):
		if r.Method != "GET" && r.Method != "HEAD" && r.Method != "PROPFIND" {
			code = http.StatusNoContent
			break
		}
		n := node{entry: entry{name: path.Base(p), mod: f.born}}
		if r.Method == "PROPFIND" {
			err = f.propfind(w, r, n, p)
		} else {
			http.ServeContent(w, r, "", f.born, strings.NewReader(""))
		}
	case isJunk(path.Base(p)):
		code, err = f.junkFile(w, r, p)
	default:
		code, err = f.serve(w, r, p)
	}
	if err != nil {
		f.fail(w, r, p, err)
	} else if code != 0 {
		w.WriteHeader(code)
	}
}

func (f *davFS) fail(w http.ResponseWriter, r *http.Request, p string, err error) {
	code := http.StatusServiceUnavailable
	var ae adbError
	switch {
	case err == errNotFound:
		code = http.StatusNotFound
	case err == errDenied, err == errNotEmpty:
		code = http.StatusForbidden
	case err == errExists:
		code = http.StatusPreconditionFailed
	case errors.As(err, &ae):
		code = http.StatusForbidden
		if strings.Contains(string(ae), "No space left") {
			code = http.StatusInsufficientStorage
		}
	}
	if err != errNotFound {
		log.Printf("%s %s: %v", r.Method, p, err)
	}
	if r.Method == "PUT" && f.warn != nil {
		why := err.Error()
		if code == http.StatusInsufficientStorage {
			why = T("на телефоні мало місця")
		}
		f.warn(T("Не записано «") + path.Base(p) + T("»: ") + why)
	}
	http.Error(w, err.Error(), code)
}

func (f *davFS) serve(w http.ResponseWriter, r *http.Request, p string) (int, error) {
	switch r.Method {
	case "GET", "HEAD", "PROPFIND":
		n, err := f.find(p)
		if err != nil {
			return 0, err
		}
		if r.Method == "PROPFIND" {
			return 0, f.propfind(w, r, n, p)
		}
		return 0, f.get(w, r, n)
	case "PUT":
		size := r.ContentLength
		if size < 0 { // великі файли macOS шле частинами, а розмір пише сюди
			if n, err := strconv.ParseInt(r.Header.Get("X-Expected-Entity-Length"), 10, 64); err == nil && n > 0 {
				size = n
			}
		}
		return f.put(p, r.Body, size)
	case "MKCOL":
		return http.StatusCreated, f.mkdir(p)
	case "DELETE":
		return http.StatusNoContent, f.remove(p)
	case "MOVE", "COPY":
		u, err := url.Parse(r.Header.Get("Destination"))
		if err != nil || !strings.HasPrefix(u.Path, f.prefix+"/") {
			return 0, errDenied
		}
		return http.StatusCreated, f.transfer(p, strings.TrimPrefix(u.Path, f.prefix), r.Method == "COPY", r.Header.Get("Overwrite") != "F")
	}
	return http.StatusMethodNotAllowed, nil
}

func etag(n node) string { return fmt.Sprintf(`"%x-%x"`, n.size, n.mod.Unix()) }

func (f *davFS) get(w http.ResponseWriter, r *http.Request, n node) error {
	if n.folder {
		return errDenied
	}
	t := mime.TypeByExtension(path.Ext(n.name))
	if t == "" {
		t = "application/octet-stream"
	}
	w.Header().Set("Content-Type", t)
	w.Header().Set("Etag", etag(n))
	s := &seeker{p: f.p, n: n}
	defer s.Close()
	http.ServeContent(w, r, "", n.mod, s)
	if s.err != nil {
		log.Printf(T("читання %s: %v"), n.name, s.err)
		panic(http.ErrAbortHandler) // не видавати обрізаний файл за цілий
	}
	return nil
}

// seeker відкриває файл на телефоні з потрібного місця, коли починають читати.
type seeker struct {
	p        *phone
	n        node
	off, pos int64
	c        io.ReadCloser
	err      error
}

func (s *seeker) Close() {
	if s.c != nil {
		s.c.Close()
		s.c = nil
	}
}

func (s *seeker) Seek(o int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		o += s.off
	case io.SeekEnd:
		o += s.n.size
	}
	if o < 0 {
		return 0, errors.New(T("від’ємна позиція"))
	}
	s.off = o
	return o, nil
}

func (s *seeker) Read(b []byte) (int, error) {
	if s.off >= s.n.size {
		return 0, io.EOF
	}
	if s.c == nil || s.pos != s.off {
		s.Close()
		c, err := s.p.read(s.n.real, s.off)
		if err != nil {
			s.err = err
			return 0, err
		}
		s.c, s.pos = c, s.off
	}
	n, err := s.c.Read(b[:min(int64(len(b)), s.n.size-s.off)])
	s.off += int64(n)
	s.pos = s.off
	if n > 0 {
		return n, nil
	}
	if err == io.EOF {
		err = fmt.Errorf(T("прийшло %d байтів із %d"), s.off, s.n.size)
	}
	s.err = err
	return 0, err
}

func (f *davFS) put(p string, body io.Reader, size int64) (int, error) {
	to, err := f.place(p)
	if err != nil {
		return 0, err
	}
	code := http.StatusCreated
	if to.has {
		if to.old.folder {
			return 0, errDenied
		}
		code = http.StatusNoContent
	}
	defer f.forget(to.real)
	if size == 0 {
		_, err = f.p.sh(": > " + quote(to.real))
	} else {
		err = f.p.write(to.real, &bodyReader{r: body}, size)
	}
	if err == nil && size != 0 {
		f.rescan(to.real)
	}
	return code, err
}

func (f *davFS) mkdir(p string) error {
	f.wmu.Lock()
	defer f.wmu.Unlock()
	to, err := f.place(p)
	if err != nil {
		return err
	}
	if to.has {
		return errDenied
	}
	defer f.forget(to.real)
	_, err = f.p.sh("mkdir " + quote(to.real))
	return err
}

func (f *davFS) remove(p string) error {
	f.wmu.Lock()
	defer f.wmu.Unlock()
	n, err := f.find(p)
	if err != nil {
		return err
	}
	if n.real == "" || n.volume {
		return errDenied
	}
	return f.drop(n)
}

// drop видаляє файл або порожню папку. Вміст папки Finder видаляє сам, по
// одному файлу, тож непорожня папка тут означає, що щось пішло не так.
func (f *davFS) drop(n node) error {
	cmd := "rm -f "
	if n.folder {
		cmd = "rm -rf "
		l, err := f.p.list(n.real)
		if err != nil {
			return err
		}
		for _, e := range l {
			if e.folder || !hidden(e.name) {
				f.forget(n.real)
				return errNotEmpty
			}
		}
	}
	defer f.forget(n.real)
	if _, err := f.p.sh(cmd + quote(n.real)); err != nil {
		return err
	}
	if !n.folder {
		f.rescan(n.real)
	}
	return nil
}

func (f *davFS) transfer(p, dst string, dup, overwrite bool) error {
	f.wmu.Lock()
	defer f.wmu.Unlock()
	n, err := f.find(p)
	if err != nil {
		return err
	}
	to, err := f.place(dst)
	if err != nil {
		return err
	}
	base := path.Base(strings.TrimSuffix(dst, "/"))
	if n.real == "" || n.volume || hidden(base) || strings.HasPrefix(to.real+"/", n.real+"/") && to.real != n.real {
		return errDenied
	}
	if to.has && to.old.real != n.real {
		if !overwrite {
			return errExists
		}
		if to.old.folder {
			if err := f.drop(to.old); err != nil {
				return err
			}
		}
	}
	if to.real == n.real { // та сама назва, інший запис літер
		to.real = path.Dir(n.real) + "/" + norm.NFC.String(base)
		if to.real == n.real || dup {
			return nil
		}
	}
	defer f.forget(n.real)
	defer f.forget(to.real)
	a, b := quote(n.real), quote(to.real)
	cmd := "mv -f " + a + " " + b
	if dup {
		cmd = "cp -r " + a + " " + b
	} else if strings.EqualFold(n.real, to.real) {
		// Картка не розрізняє великі й малі літери: перейменовуємо через проміжну назву.
		t := quote(fmt.Sprintf("%s/cabledisk-%x", path.Dir(n.real), time.Now().UnixNano()))
		cmd = "mv " + a + " " + t + " && { mv " + t + " " + b + " || { mv " + t + " " + a + "; false; }; }"
	}
	if _, err := f.p.sh(cmd); err != nil {
		return err
	}
	if !n.folder {
		f.rescan(n.real)
		f.rescan(to.real)
	}
	return nil
}

// rescan просить Android оновити галерею й музику.
func (f *davFS) rescan(real string) {
	select {
	case f.scan <- real:
	default:
	}
}

func (f *davFS) scanner(done <-chan struct{}) {
	for {
		select {
		case <-done:
			return
		case p := <-f.scan:
			f.p.sh("am broadcast -a android.intent.action.MEDIA_SCANNER_SCAN_FILE -d " + quote("file://"+(&url.URL{Path: p}).EscapedPath()) + " >/dev/null")
		}
	}
}

func (f *davFS) junkFile(w http.ResponseWriter, r *http.Request, p string) (int, error) {
	f.mu.Lock()
	b, ok := f.junk[p]
	f.mu.Unlock()
	set := func(k string, v []byte) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if v == nil {
			delete(f.junk, k)
		} else {
			f.junk[k] = v
		}
	}
	if r.Method == "PUT" {
		b, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err == nil {
			set(p, append([]byte{}, b...))
		}
		return http.StatusCreated, err
	}
	if r.Method == "MKCOL" {
		return 0, errDenied
	}
	if !ok {
		return 0, errNotFound
	}
	switch r.Method {
	case "DELETE":
		set(p, nil)
		return http.StatusNoContent, nil
	case "MOVE", "COPY":
		u, err := url.Parse(r.Header.Get("Destination"))
		if err != nil || !strings.HasPrefix(u.Path, f.prefix+"/") {
			return 0, errDenied
		}
		to := strings.TrimPrefix(u.Path, f.prefix)
		if !isJunk(path.Base(to)) {
			return 0, errDenied
		}
		set(to, b)
		if r.Method == "MOVE" {
			set(p, nil)
		}
		return http.StatusCreated, nil
	case "PROPFIND":
		return 0, f.propfind(w, r, node{entry: entry{name: path.Base(p), size: int64(len(b)), mod: f.born}}, p)
	}
	http.ServeContent(w, r, "", f.born, bytes.NewReader(b))
	return 0, nil
}

func (f *davFS) href(p string) string { return (&url.URL{Path: f.prefix + p}).EscapedPath() }

func (f *davFS) propfind(w http.ResponseWriter, r *http.Request, n node, p string) error {
	io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
	var b bytes.Buffer
	b.WriteString(xml.Header + `<D:multistatus xmlns:D="DAV:">`)
	add := func(n node, p string) {
		kind := fmt.Sprintf(`<D:resourcetype/><D:getcontentlength>%d</D:getcontentlength><D:getetag>%s</D:getetag>`, n.size, xmlText(etag(n)))
		if n.folder {
			kind = `<D:resourcetype><D:collection/></D:resourcetype>`
			p = strings.TrimSuffix(p, "/") + "/"
		}
		fmt.Fprintf(&b, `<D:response><D:href>%s</D:href><D:propstat><D:prop>%s<D:getlastmodified>%s</D:getlastmodified></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`,
			xmlText(f.href(p)), kind, n.mod.UTC().Format(http.TimeFormat))
	}
	add(n, p)
	if n.folder && r.Header.Get("Depth") != "0" {
		kids, err := f.kids(n)
		if err != nil {
			return err
		}
		for _, k := range kids {
			add(k, strings.TrimSuffix(p, "/")+"/"+k.name)
		}
	}
	b.WriteString(`</D:multistatus>`)
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusMultiStatus)
	w.Write(b.Bytes())
	return nil
}

func xmlText(s string) string {
	var b bytes.Buffer
	xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (f *davFS) lock(w http.ResponseWriter, r *http.Request) {
	io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
	k := make([]byte, 16)
	rand.Read(k)
	t := "opaquelocktoken:" + hex.EncodeToString(k)
	if h := r.Header.Get("If"); strings.Contains(h, "opaquelocktoken:") { // продовження
		t = h[strings.Index(h, "opaquelocktoken:"):]
		t = t[:strings.IndexAny(t+">", ">")]
	}
	w.Header().Set("Lock-Token", "<"+t+">")
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	fmt.Fprintf(w, xml.Header+`<D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock><D:locktype><D:write/></D:locktype><D:lockscope><D:exclusive/></D:lockscope><D:depth>0</D:depth><D:timeout>Second-600</D:timeout><D:locktoken><D:href>%s</D:href></D:locktoken></D:activelock></D:lockdiscovery></D:prop>`, xmlText(t))
}

func (f *davFS) proppatch(w http.ResponseWriter, r *http.Request, p string) {
	io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusMultiStatus)
	fmt.Fprintf(w, xml.Header+`<D:multistatus xmlns:D="DAV:"><D:response><D:href>%s</D:href><D:propstat><D:prop/><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`, xmlText(f.href(p)))
}
