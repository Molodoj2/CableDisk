package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// Зміни на Switch: запис, видалення, перейменування, нові папки.

func (n *node) length() int64 {
	if n.pending {
		return 0
	}
	return n.size
}

func (n *node) mtpParent() uint32 {
	if n.id == n.store {
		return rootParent
	}
	return n.id
}

// junkRequest тримає службові файли macOS у пам’яті.
func (f *davFS) junkRequest(w http.ResponseWriter, r *http.Request, p string) bool {
	base := path.Base(p)
	if !isJunk(base) {
		return false
	}
	f.jmu.Lock()
	defer f.jmu.Unlock()
	b, ok := f.junk[p]
	switch r.Method {
	case "PUT":
		b, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return true
		}
		f.junk[p] = b
		w.WriteHeader(http.StatusCreated)
	case "LOCK":
		f.lock(w, r, p)
	case "UNLOCK":
		w.WriteHeader(http.StatusNoContent)
	case "MKCOL":
		http.Error(w, T("службова папка"), http.StatusForbidden)
	default:
		if !ok {
			http.Error(w, errNotFound.Error(), http.StatusNotFound)
			return true
		}
		n := &node{object: object{name: base, size: int64(len(b)), mod: f.born}}
		switch r.Method {
		case "DELETE", "MOVE":
			delete(f.junk, p)
			if r.Method == "MOVE" {
				if to, err := f.dest(r); err == nil && isJunk(path.Base(to)) {
					f.junk[to] = b
				}
			}
			w.WriteHeader(http.StatusNoContent)
		case "PROPFIND":
			f.propfind(w, r, n, p)
		case "PROPPATCH":
			f.proppatch(w, r, p)
		default:
			http.ServeContent(w, r, "", f.born, strings.NewReader(string(b)))
		}
	}
	return true
}

// change обробляє запити, що змінюють вміст; false = це читання.
func (f *davFS) change(w http.ResponseWriter, r *http.Request, p string) bool {
	p = strings.TrimSuffix(p, "/")
	var err error
	code := http.StatusNoContent
	switch r.Method {
	case "PUT":
		code, err = f.put(r, p)
	case "DELETE":
		err = f.delete(p)
	case "MKCOL":
		code, err = http.StatusCreated, f.mkcol(p)
	case "MOVE":
		code, err = http.StatusCreated, f.rename(r, p)
	case "LOCK":
		f.lock(w, r, p)
		return true
	case "UNLOCK":
		err = f.flush(p)
	case "PROPPATCH":
		f.proppatch(w, r, p)
		return true
	default:
		return false
	}
	if err != nil {
		f.fail(w, r, err)
	} else {
		w.WriteHeader(code)
	}
	return true
}

func (f *davFS) dest(r *http.Request) (string, error) {
	u, err := url.Parse(r.Header.Get("Destination"))
	if err != nil || !strings.HasPrefix(u.Path, f.prefix+"/") {
		return "", errors.New(T("погана адреса призначення"))
	}
	return strings.TrimSuffix(strings.TrimPrefix(u.Path, f.prefix), "/"), nil
}

// parent повертає папку, у якій можна щось міняти, та ім’я в ній.
func (f *davFS) parent(p string) (*node, []*node, string, error) {
	dir, name := path.Split(p)
	n, err := f.find(dir)
	if err != nil {
		return nil, nil, "", err
	}
	if n.root || n.readOnly || !n.folder {
		return nil, nil, "", errReadOnly
	}
	kids, err := f.children(n)
	return n, kids, norm.NFC.String(name), err
}

func (n *node) add(k *node) {
	n.mu.Lock()
	if k.id != 0 {
		low := strings.ToLower(k.onSwitch())
		delete(n.moved, low)
		delete(n.alias, low)
		if k.real != "" && k.real != k.name {
			if n.alias == nil {
				n.alias = map[string]string{}
			}
			n.alias[low] = k.name
		}
	}
	n.kids = append(append([]*node(nil), n.kids...), k)
	n.mu.Unlock()
}

func (n *node) drop(k *node) {
	n.mu.Lock()
	var out []*node
	for _, x := range n.kids {
		if x != k {
			out = append(out, x)
		}
	}
	n.kids = out
	n.mu.Unlock()
}

func (f *davFS) put(r *http.Request, p string) (int, error) {
	f.wmu.Lock()
	defer f.wmu.Unlock()
	dir, kids, name, err := f.parent(p)
	if err != nil {
		return 0, err
	}
	old := byName(kids, name)
	if old != nil && old.folder {
		return 0, errReadOnly
	}
	code := http.StatusCreated
	if old != nil {
		code = http.StatusNoContent
	}
	if r.ContentLength == 0 {
		// macOS спершу створює порожній файл, а вміст шле потім. На Switch його
		// ще не відправляємо, інакше DBI почав би встановлювати порожній NSP.
		if old != nil {
			old.pending = true
		} else {
			dir.add(&node{object: object{name: name, mod: time.Now()}, store: dir.store, pending: true, keep: time.Now().Add(10 * time.Minute)})
		}
		return code, nil
	}
	src, size := io.Reader(r.Body), r.ContentLength
	if size < 0 { // macOS шле великі файли без Content-Length, але з цим заголовком
		if n, err := strconv.ParseInt(r.Header.Get("X-Expected-Entity-Length"), 10, 64); err == nil && n > 0 {
			size = n
		}
	}
	if size < 0 { // розмір невідомий, а MTP вимагає його наперед
		t, err := os.CreateTemp("", "cabledisk")
		if err != nil {
			return 0, err
		}
		os.Remove(t.Name())
		defer t.Close()
		if size, err = io.Copy(t, r.Body); err != nil {
			return 0, err
		}
		if _, err = t.Seek(0, io.SeekStart); err != nil {
			return 0, err
		}
		src = t
	}
	return code, f.store(dir, kids, old, name, src, size)
}

// store пише файл. Стару версію спершу відсуває вбік і прибирає лише після успіху.
func (f *davFS) store(dir *node, kids []*node, old *node, name string, src io.Reader, size int64) error {
	backup := false
	real := switchName(kids, name, old)
	if old != nil && old.real != "" {
		real = old.real
	}
	if old != nil && old.id != 0 {
		if err := f.m.rename(old.id, real+".cdold"); err == nil {
			backup = true
		} else if f.m.failed() != nil {
			return err
		} else if err := f.m.remove(old.id); err != nil {
			return err
		}
	}
	id, err := f.m.create(dir.store, dir.mtpParent(), real, false, src, size)
	if err != nil {
		if f.m.failed() == nil {
			if id != 0 {
				f.m.remove(id)
			}
			if backup && f.m.rename(old.id, real) == nil {
				old.pending = false
			}
		}
		dir.stale()
		return err
	}
	if backup {
		if err := f.m.remove(old.id); err != nil {
			return err
		}
	}
	if old != nil {
		dir.drop(old)
	}
	k := &node{object: object{id: id, name: name, size: size, mod: time.Now()}, store: dir.store, real: real}
	if dir.store == 0x10005 || dir.store == 0x10006 {
		k.keep = time.Now().Add(10 * time.Minute)
	}
	dir.add(k)
	return nil
}

func (n *node) onSwitch() string {
	if n.real != "" {
		return n.real
	}
	return n.name
}

// Кирилиця -> латиниця. DBI мовчки викидає з назв усі літери, крім латинських,
// і файли з різними назвами злились би в один.
var latin = map[rune]string{'а': "a", 'б': "b", 'в': "v", 'г': "h", 'ґ': "g", 'д': "d", 'е': "e", 'є': "ie", 'ж': "zh", 'з': "z", 'и': "y", 'і': "i", 'ї': "i", 'й': "i", 'к': "k", 'л': "l", 'м': "m", 'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u", 'ф': "f", 'х': "kh", 'ц': "ts", 'ч': "ch", 'ш': "sh", 'щ': "shch", 'ь': "", 'ю': "iu", 'я': "ia", 'ы': "y", 'э': "e", 'ё': "e", 'ъ': "", '’': "'", '–': "-", '—': "-", '«': "'", '»': "'", '“': "'", '”': "'", '№': "N"}

func toLatin(s string) string {
	var b strings.Builder
	for _, c := range norm.NFC.String(s) {
		if c < 0x80 {
			b.WriteRune(c)
			continue
		}
		l := unicode.ToLower(c)
		if t, ok := latin[l]; ok {
			if l != c && t != "" {
				t = strings.ToUpper(t[:1]) + t[1:]
			}
			b.WriteString(t)
			continue
		}
		kept := false
		for _, x := range norm.NFD.String(string(c)) {
			if x < 0x80 {
				b.WriteRune(x)
				kept = true
			}
		}
		if !kept && !unicode.Is(unicode.Mn, c) {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// switchName підбирає назву для Switch, яка не збігається з сусідами.
func switchName(kids []*node, name string, self *node) string {
	base := toLatin(name)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for i, s := 2, base; ; i++ {
		taken := false
		for _, k := range kids {
			taken = taken || k != self && k.id != 0 && strings.EqualFold(k.onSwitch(), s)
		}
		if !taken {
			return s
		}
		s = fmt.Sprintf("%s %d%s", stem, i, ext)
	}
}

func (n *node) stale() {
	n.mu.Lock()
	n.read = time.Unix(1, 0)
	n.mu.Unlock()
}

// flush створює файл, який так і лишився порожнім.
func (f *davFS) flush(p string) error {
	f.wmu.Lock()
	defer f.wmu.Unlock()
	n, err := f.find(p)
	if err != nil || !n.pending {
		return nil
	}
	dir, kids, name, err := f.parent(p)
	if err != nil {
		return err
	}
	if dir.store == 0x10005 || dir.store == 0x10006 {
		return nil // Finder зараз відкриє файл знову й надішле вміст
	}
	return f.store(dir, kids, n, name, strings.NewReader(""), 0)
}

func (f *davFS) delete(p string) error {
	f.wmu.Lock()
	defer f.wmu.Unlock()
	return f.remove(p)
}

func (f *davFS) remove(p string) error {
	dir, kids, name, err := f.parent(p)
	if err != nil {
		return err
	}
	n := byName(kids, name)
	if n == nil {
		return errNotFound
	}
	if n.folder {
		// Непорожню папку не чіпаємо: Finder сам видаляє її вміст по одному.
		in, err := f.m.list(n.store, n.id)
		if err != nil {
			return err
		}
		for _, o := range in {
			if !isJunk(o.name) || o.folder {
				n.stale()
				return errors.New(T("папка не порожня"))
			}
		}
		for _, o := range in {
			if err := f.m.remove(o.id); err != nil {
				return err
			}
		}
	}
	if n.id != 0 {
		if err := f.m.remove(n.id); err != nil {
			return err
		}
	}
	dir.drop(n)
	f.jmu.Lock()
	for k := range f.junk {
		if strings.HasPrefix(k, p+"/") {
			delete(f.junk, k)
		}
	}
	f.jmu.Unlock()
	return nil
}

func (f *davFS) mkcol(p string) error {
	f.wmu.Lock()
	defer f.wmu.Unlock()
	dir, kids, name, err := f.parent(p)
	if err != nil {
		return err
	}
	if hasName(kids, name) {
		return errReadOnly
	}
	real := switchName(kids, name, nil)
	id, err := f.m.create(dir.store, dir.mtpParent(), real, true, nil, 0)
	if err != nil {
		return err
	}
	dir.add(&node{object: object{id: id, name: name, folder: true, mod: time.Now()}, store: dir.store, real: real})
	return nil
}

func (f *davFS) rename(r *http.Request, p string) error {
	to, err := f.dest(r)
	if err != nil {
		return err
	}
	f.wmu.Lock()
	defer f.wmu.Unlock()
	from, kids, name, err := f.parent(p)
	if err != nil {
		return err
	}
	n := byName(kids, name)
	if n == nil {
		return errNotFound
	}
	dir, dkids, dname, err := f.parent(to)
	if err != nil {
		return err
	}
	if isJunk(dname) || dir.store != n.store || n.folder && strings.HasPrefix(to+"/", p+"/") && to != p {
		return errReadOnly
	}
	if n.pending { // файл ще не на Switch: спершу дописуємо
		return errBusyNow
	}
	old := byName(dkids, dname)
	if old != nil && old != n {
		if r.Header.Get("Overwrite") == "F" {
			return errReadOnly
		}
		if err := f.remove(to); err != nil {
			return err
		}
	}
	was, real := n.onSwitch(), switchName(dkids, dname, n)
	if old != nil && old != n {
		real = switchName(without(dkids, old), dname, n)
	}
	if dir != from {
		// Спершу назва, потім місце: у новій папці стара назва може бути зайнята.
		if real != was {
			for _, k := range kids {
				if k != n && strings.EqualFold(k.onSwitch(), real) {
					return errReadOnly
				}
			}
			if err := f.m.rename(n.id, real); err != nil {
				return err
			}
			n.real = real
		}
		if err := f.m.move(n.id, dir.store, dir.mtpParent()); err != nil {
			if real != was && f.m.rename(n.id, was) == nil {
				n.real = was
			}
			from.stale()
			return err
		}
		from.drop(n)
		from.mu.Lock()
		if from.moved == nil {
			from.moved = map[string]bool{}
		}
		from.moved[strings.ToLower(real)] = true
		from.mu.Unlock()
	} else {
		if real != was {
			if err := f.m.rename(n.id, real); err != nil {
				dir.stale()
				return err
			}
		}
		dir.drop(n)
	}
	n.name, n.real = dname, real
	dir.add(n)
	return nil
}

func without(kids []*node, x *node) []*node {
	var out []*node
	for _, k := range kids {
		if k != x {
			out = append(out, k)
		}
	}
	return out
}

func (f *davFS) lock(w http.ResponseWriter, r *http.Request, p string) {
	io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
	if n, err := f.find(p); err == nil && n.readOnly && !n.folder {
		http.Error(w, errReadOnly.Error(), http.StatusForbidden)
		return
	}
	b := make([]byte, 16)
	rand.Read(b)
	t := "opaquelocktoken:" + hex.EncodeToString(b)
	if h := r.Header.Get("If"); strings.Contains(h, "opaquelocktoken:") { // продовження
		t = h[strings.Index(h, "opaquelocktoken:"):]
		t = t[:strings.IndexAny(t+">", ">")]
	}
	w.Header().Set("Lock-Token", "<"+t+">")
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	fmt.Fprintf(w, xml.Header+`<D:prop xmlns:D="DAV:"><D:lockdiscovery><D:activelock><D:locktype><D:write/></D:locktype><D:lockscope><D:exclusive/></D:lockscope><D:depth>0</D:depth><D:timeout>Second-600</D:timeout><D:locktoken><D:href>%s</D:href></D:locktoken></D:activelock></D:lockdiscovery></D:prop>`, t)
}

func (f *davFS) proppatch(w http.ResponseWriter, r *http.Request, p string) {
	io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
	w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
	w.WriteHeader(http.StatusMultiStatus)
	fmt.Fprint(w, xml.Header+`<D:multistatus xmlns:D="DAV:"><D:response><D:href>`)
	xml.EscapeText(w, []byte((&url.URL{Path: f.prefix + p}).EscapedPath()))
	fmt.Fprint(w, `</D:href><D:propstat><D:prop/><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response></D:multistatus>`)
}
