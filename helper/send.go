package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// Надсилання файлів напряму кабелем, повз диск у Finder: Finder не копіює на
// WebDAV файли понад 4 ГБ, а macOS ще й спершу зберігає їх копію на Mac.

type sendJob struct {
	To    string   `json:"to"`
	Files []string `json:"files"`
}

type sendItem struct {
	src, dst string
	size     int64
	folder   bool
}

// counted рахує надіслане й обриває читання, коли програму закривають.
type counted struct {
	r    io.Reader
	n    *atomic.Int64
	quit *atomic.Bool
}

func (c counted) Read(b []byte) (int, error) {
	if c.quit.Load() {
		return 0, errors.New(T("скасовано"))
	}
	n, err := c.r.Read(b)
	c.n.Add(int64(n))
	return n, err
}

func (a *app) send(arg string, f *davFS, quit *atomic.Bool) {
	defer a.sending.Store(false)
	var j sendJob
	if err := json.Unmarshal([]byte(arg), &j); err != nil {
		log.Printf(T("Switch: надсилання: %v"), err)
		return
	}
	rel, err := filepath.Rel(a.dir, j.To)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		a.note(T("Обери папку всередині диска Switch"))
		return
	}
	awake := exec.Command("/usr/bin/caffeinate", "-i")
	if awake.Start() == nil {
		defer func() { awake.Process.Kill(); awake.Wait() }()
	}
	var list []sendItem
	var total int64
	for _, src := range j.Files {
		base := filepath.Dir(src)
		err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if isJunk(d.Name()) || !d.IsDir() && !d.Type().IsRegular() {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			i, err := d.Info()
			if err != nil {
				return err
			}
			r, _ := filepath.Rel(base, p)
			it := sendItem{src: p, dst: "/" + path.Join(rel, r), folder: d.IsDir()}
			if !it.folder {
				it.size = i.Size()
				total += it.size
			}
			list = append(list, it)
			return nil
		})
		if err != nil {
			log.Printf(T("Switch: надсилання: %v"), err)
			a.note(T("Не вдалося прочитати файли, деталі в журналі"))
			return
		}
	}
	var sent atomic.Int64
	done := make(chan struct{})
	defer close(done)
	go func() {
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if s := sent.Load(); total > 0 && a.sending.Load() {
					a.note(fmt.Sprintf(T("Надсилаю на Switch: %d%%"), min(s*100/total, 99)))
				}
			}
		}
	}()
	a.note(T("Надсилаю на Switch: 0%"))
	ok, skipped := 0, 0
	for _, it := range list {
		if quit.Load() {
			return
		}
		var err error
		if it.folder {
			if _, e := f.find(it.dst); e == errNotFound {
				err = f.mkcol(it.dst)
			} else {
				err = e
			}
		} else {
			var added bool
			added, err = f.sendFile(it, &sent, quit)
			if added {
				ok++
			} else if err == nil {
				skipped++
				sent.Add(it.size)
			}
		}
		if err != nil {
			log.Printf(T("Switch: надсилання %s: %v"), it.dst, err)
			a.sending.Store(false)
			a.note(T("Не надіслано «") + path.Base(it.dst) + T("»: ") + err.Error())
			return
		}
	}
	a.sending.Store(false)
	s := fmt.Sprintf(T("Надіслано файлів: %d"), ok)
	if skipped > 0 {
		s += fmt.Sprintf(T(", уже були: %d"), skipped)
	}
	log.Printf("Switch: %s", s)
	a.note(s)
}

// sendFile пише один файл; наявний на Switch не чіпає (false, nil).
func (f *davFS) sendFile(it sendItem, sent *atomic.Int64, quit *atomic.Bool) (bool, error) {
	f.wmu.Lock()
	defer f.wmu.Unlock()
	dir, kids, name, err := f.parent(it.dst)
	if err != nil {
		return false, err
	}
	if hasName(kids, name) {
		return false, nil
	}
	r, err := os.Open(it.src)
	if err != nil {
		return false, err
	}
	defer r.Close()
	err = f.store(dir, kids, nil, name, counted{r, sent, quit}, it.size)
	return err == nil, err
}
