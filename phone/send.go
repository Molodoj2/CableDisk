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

// Надсилання файлів напряму, повз диск у Finder: Finder не копіює на WebDAV
// файли понад 4 ГБ, а macOS ще й спершу зберігає їх копію на Mac.

type sendJob struct {
	To    string   `json:"to"`
	Files []string `json:"files"`
}

type counted struct {
	r    io.Reader
	n    *atomic.Int64
	quit <-chan struct{}
}

func (c counted) Read(b []byte) (int, error) {
	select {
	case <-c.quit:
		return 0, errors.New(T("скасовано"))
	default:
	}
	n, err := c.r.Read(b)
	c.n.Add(int64(n))
	return n, err
}

// send копіює файли й папки у rel (шлях на диску телефону). Наявне пропускає.
func (f *davFS) send(files []string, rel string, quit <-chan struct{}, note func(string)) {
	awake := exec.Command("/usr/bin/caffeinate", "-i")
	if awake.Start() == nil {
		defer func() { awake.Process.Kill(); awake.Wait() }()
	}
	type item struct {
		src, dst string
		size     int64
		folder   bool
	}
	var list []item
	var total int64
	for _, src := range files {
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
			it := item{src: p, dst: "/" + path.Join(rel, r), folder: d.IsDir()}
			if !it.folder {
				it.size = i.Size()
				total += it.size
			}
			list = append(list, it)
			return nil
		})
		if err != nil {
			log.Printf(T("надсилання: %v"), err)
			note(T("Не вдалося прочитати файли, деталі в журналі"))
			return
		}
	}
	var sent atomic.Int64
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if total > 0 {
					note(fmt.Sprintf(T("Надсилаю: %d%%"), min(sent.Load()*100/total, 99)))
				}
			}
		}
	}()
	note(T("Надсилаю: 0%"))
	ok, skipped := 0, 0
	result := ""
	for _, it := range list {
		_, err := f.find(it.dst)
		has := err == nil
		if err == errNotFound {
			err = nil
		}
		switch {
		case err != nil:
		case it.folder && !has:
			err = f.mkdir(it.dst)
		case it.folder:
		case has:
			skipped++
			sent.Add(it.size)
		default:
			var r *os.File
			if r, err = os.Open(it.src); err == nil {
				_, err = f.put(it.dst, counted{r, &sent, quit}, it.size)
				r.Close()
			}
			if err == nil {
				ok++
			}
		}
		if err != nil {
			log.Printf(T("надсилання %s: %v"), it.dst, err)
			result = T("Не надіслано «") + path.Base(it.dst) + T("»: ") + err.Error()
			break
		}
	}
	close(done)
	<-stopped
	if result == "" {
		result = fmt.Sprintf(T("Надіслано файлів: %d"), ok)
		if skipped > 0 {
			result += fmt.Sprintf(T(", уже були: %d"), skipped)
		}
		log.Print(result)
	}
	note(result)
}

func (a *app) send(arg string) {
	var j sendJob
	if err := json.Unmarshal([]byte(arg), &j); err != nil {
		log.Printf(T("надсилання: %v"), err)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, d := range a.devs {
		rel, err := filepath.Rel(filepath.Join(a.root, d.Name), j.To)
		if err != nil || strings.HasPrefix(rel, "..") || d.State != "ready" || d.Sending {
			continue
		}
		if rel == "." {
			d.Note = T("Обери папку в пам’яті телефону або на картці")
			a.save()
			return
		}
		d.Sending = true
		m := d.m
		note := func(s string) {
			a.mu.Lock()
			defer a.mu.Unlock()
			if d.m == m {
				d.Note = s
				a.save()
			}
		}
		go func() {
			m.fs.send(j.Files, rel, m.done, note)
			a.mu.Lock()
			d.Sending = false
			a.save()
			a.mu.Unlock()
		}()
		return
	}
}
