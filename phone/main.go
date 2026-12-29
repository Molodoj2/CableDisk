package main

import (
	"bufio"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// CableDisk: показує Android-телефони у Finder як диски.
// Меню малює menu.js (osascript): стан бере зі state.json, команди пише в stdout.
// Switch обслуговує окремий модуль SwitchDisk, його запускає меню.

const (
	version = "1.3"
	agentID = "local.cabledisk.app"
)

type mount struct {
	fs   *davFS
	srv  *http.Server
	done chan struct{}
}

type device struct {
	Serial  string `json:"serial"`
	Name    string `json:"name"`
	State   string `json:"state"`
	Note    string `json:"note"`
	Sending bool   `json:"sending"`

	m    *mount
	busy bool // саме монтуємо або виймаємо
	gone bool
}

type app struct {
	root, support string // ~/Phones і теку програми в Application Support
	quiet         bool   // не відкривати Finder (для тестів)

	mu     sync.Mutex
	devs   map[string]*device
	status string
	login  bool
	last   string
}

// save пише стан для меню. Викликати під a.mu.
func (a *app) save() {
	l := []*device{}
	for _, d := range a.devs {
		l = append(l, d)
	}
	sort.Slice(l, func(i, j int) bool { return l[i].Serial < l[j].Serial })
	b, _ := json.Marshal(map[string]any{"phones": l, "status": a.status, "login": a.login})
	if string(b) == a.last {
		return
	}
	a.last = string(b)
	p := filepath.Join(a.support, "state.json")
	if os.WriteFile(p+".tmp", b, 0o600) == nil {
		os.Rename(p+".tmp", p)
	}
}

func (a *app) setStatus(s string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.status = s
	a.save()
}

func mounts() string {
	out, _ := exec.Command("/sbin/mount").Output()
	return string(out)
}

func isMounted(dir string) bool { return strings.Contains(mounts(), " on "+dir+" (") }

func unmount(dir string, force bool) error {
	if !isMounted(dir) {
		os.Remove(dir)
		return nil
	}
	args := []string{dir}
	if force {
		args = []string{"-f", dir}
	}
	out, err := exec.Command("/sbin/umount", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v %s", err, strings.TrimSpace(string(out)))
	}
	os.Remove(dir) // лише якщо порожня
	return nil
}

// sweep знімає диски, що лишилися після аварійного завершення.
func (a *app) sweep() {
	for _, line := range strings.Split(mounts(), "\n") {
		_, s, ok := strings.Cut(line, " on "+a.root+"/")
		name, opts, ok2 := strings.Cut(s, " (")
		if ok && ok2 && name != "Switch" && strings.HasPrefix(opts, "webdav") {
			unmount(filepath.Join(a.root, name), true)
		}
	}
}

func (a *app) mount(p *phone, dir, name string) (*mount, error) {
	key := make([]byte, 16)
	rand.Read(key)
	prefix := "/" + hex.EncodeToString(key)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	m := &mount{fs: newDav(p, prefix), done: make(chan struct{})}
	m.srv = &http.Server{Handler: m.fs, ErrorLog: log.New(io.Discard, "", 0)}
	go m.srv.Serve(l)
	go m.fs.scanner(m.done)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		m.stop()
		return nil, err
	}
	out, err := exec.Command("/sbin/mount_webdav", "-S", "-v", name, "http://"+l.Addr().String()+prefix+"/", dir).CombinedOutput()
	if err != nil {
		m.stop()
		os.Remove(dir)
		return nil, fmt.Errorf("mount_webdav: %v %s", err, strings.TrimSpace(string(out)))
	}
	return m, nil
}

func (m *mount) stop() {
	close(m.done)
	m.srv.Close()
}

func (a *app) name(p *phone) string {
	s, _ := p.sh("getprop ro.product.model")
	s = strings.Map(func(r rune) rune {
		if r < ' ' || strings.ContainsRune(`/:\()`, r) {
			return ' '
		}
		return r
	}, s)
	s = strings.Trim(strings.Join(strings.Fields(s), " "), ". ")
	if s == "" {
		s = "Android"
	}
	return s
}

// connect монтує телефон; викликати без a.mu.
func (a *app) connect(d *device) {
	p, err := newPhone(d.Serial)
	if err == nil {
		// Після перезавантаження пам’ять зашифрована, доки екран не розблокують.
		if _, e := p.sh("ls /sdcard/Android"); e != nil {
			var ae adbError
			if errors.As(e, &ae) {
				a.finish(d, nil, "locked")
				return
			}
			err = e
		}
	}
	var m *mount
	if err == nil {
		name := a.name(p)
		a.mu.Lock()
		if name == "Switch" {
			name = "Switch (Android)"
		}
		for _, o := range a.devs {
			if o != d && o.Name == name {
				name += " " + d.Serial
				break
			}
		}
		d.Name = name
		a.mu.Unlock()
		dir := filepath.Join(a.root, name)
		if isMounted(dir) {
			unmount(dir, true)
		}
		m, err = a.mount(p, dir, name)
	}
	if err != nil {
		log.Printf("%s: %v", d.Serial, err)
		a.finish(d, nil, "error")
		return
	}
	log.Printf(T("%s підключено"), d.Name)
	a.finish(d, m, "ready")
	a.show(d.Name)
}

func (a *app) show(name string) {
	if !a.quiet {
		exec.Command("/usr/bin/open", filepath.Join(a.root, name)).Run()
	}
}

func (a *app) finish(d *device, m *mount, state string) {
	a.mu.Lock()
	d.busy = false
	d.m, d.State, d.Note = m, state, ""
	if m != nil {
		m.fs.warn = func(s string) {
			a.mu.Lock()
			defer a.mu.Unlock()
			if d.m == m {
				d.Note = s
				a.save()
			}
		}
	}
	gone := d.gone
	a.save()
	a.mu.Unlock()
	if gone {
		a.disconnect(d)
	}
}

func (a *app) disconnect(d *device) {
	a.mu.Lock()
	m := d.m
	d.m = nil
	a.mu.Unlock()
	if m == nil {
		return
	}
	m.stop()
	if err := unmount(filepath.Join(a.root, d.Name), true); err != nil {
		log.Printf("%s: %v", d.Name, err)
	}
	log.Printf(T("%s відключено"), d.Name)
}

func (a *app) eject(d *device) {
	err := unmount(filepath.Join(a.root, d.Name), false)
	a.mu.Lock()
	defer a.mu.Unlock()
	d.busy = false
	if err != nil {
		log.Printf("%s: %v", d.Name, err)
		d.Note = T("Диск зайнятий: закрий файли з телефону")
	} else {
		if d.m != nil {
			d.m.stop()
			d.m = nil
		}
		d.State, d.Note = "ejected", ""
	}
	a.save()
}

// update отримує повний список пристроїв від adb: номер -> стан.
func (a *app) update(now map[string]string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for s, d := range a.devs {
		if now[s] == "" || now[s] != "device" && d.m != nil {
			delete(a.devs, s)
			d.gone = true
			if !d.busy {
				go a.disconnect(d)
			}
		}
	}
	for s, st := range now {
		d := a.devs[s]
		if d == nil {
			d = &device{Serial: s, Name: s}
			a.devs[s] = d
		}
		switch {
		case st != "device":
			d.State = st
		case d.m == nil && !d.busy && d.State != "ejected" && d.State != "error" && d.State != "locked":
			d.State, d.busy = "connecting", true
			go a.connect(d)
		}
	}
	a.save()
}

// check: чи не розблокували телефон і чи не вийняли диск із Finder.
func (a *app) check() {
	list := ""
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, d := range a.devs {
		if d.busy {
			continue
		}
		if d.State == "locked" {
			d.busy = true
			go a.connect(d)
		}
		if d.State == "ready" && !d.Sending && d.m != nil {
			if list == "" {
				list = mounts()
			}
			if list != "" && !strings.Contains(list, " on "+filepath.Join(a.root, d.Name)+" (") {
				d.m.stop()
				d.m, d.State = nil, "ejected"
				a.save()
			}
		}
	}
}

func (a *app) command(c string) {
	verb, arg, _ := strings.Cut(c, " ")
	switch verb {
	case "send":
		a.send(arg)
	case "open", "eject":
		a.mu.Lock()
		d := a.devs[arg]
		if d == nil || d.busy {
			a.mu.Unlock()
			return
		}
		switch {
		case verb == "open" && d.m != nil:
			go a.show(d.Name)
		case verb == "open":
			d.State, d.busy = "connecting", true
			a.save()
			go a.connect(d)
		case d.m != nil && !d.Sending:
			d.busy = true
			go a.eject(d)
		}
		a.mu.Unlock()
	case "login":
		a.toggleLogin()
	case "help":
		go help()
	case "log":
		exec.Command("/usr/bin/open", logPath()).Run()
	}
}

// track стежить за під’єднаними телефонами, доки живий сервер adb.
func (a *app) track() error {
	c, err := adbDial("host:track-devices")
	if err != nil {
		return err
	}
	defer c.Close()
	for {
		s, err := adbString(c)
		if err != nil {
			return err
		}
		now := map[string]string{}
		for _, line := range strings.Split(s, "\n") {
			if serial, st, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok {
				now[serial] = st
			}
		}
		a.update(now)
	}
}

func (a *app) watch() {
	for {
		err := a.track()
		a.update(nil)
		var ne net.Error
		if errors.As(err, &ne) || errors.Is(err, io.EOF) {
			var bin string
			if bin, err = a.findADB(); err == nil {
				err = adbStart(bin)
			}
		}
		if err != nil {
			log.Printf("adb: %v", err)
			a.setStatus(T("Не працює компонент Android, деталі в журналі"))
			time.Sleep(10 * time.Second)
			continue
		}
		a.setStatus("")
		time.Sleep(time.Second)
	}
}

func (a *app) shutdown() {
	a.mu.Lock()
	var l []*device
	for _, d := range a.devs {
		d.gone = true
		l = append(l, d)
	}
	a.devs = map[string]*device{}
	a.mu.Unlock()
	var wg sync.WaitGroup
	for _, d := range l {
		wg.Go(func() { a.disconnect(d) })
	}
	wg.Wait()
}

func logPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library/Logs/CableDisk.log")
}

// menu запускає меню й читає з нього команди, доки користувач не вийде.
func (a *app) menu(bundle string) error {
	c := exec.Command("/usr/bin/osascript", "-l", "JavaScript", "-e", loader,
		filepath.Join(bundle, "Contents/Resources/menu.js"), filepath.Join(a.support, "state.json"), bundle)
	c.Stderr = log.Writer()
	c.Env = append(os.Environ(), "CABLEDISK_LANG="+lang)
	out, err := c.StdoutPipe()
	if err != nil {
		return err
	}
	in, err := c.StdinPipe() // закриється разом із нами
	if err != nil {
		return err
	}
	defer in.Close()
	if err := c.Start(); err != nil {
		return err
	}
	s := bufio.NewScanner(out)
	s.Buffer(nil, 16<<20)
	for s.Scan() {
		if s.Text() == "quit" {
			c.Process.Signal(syscall.SIGTERM)
			break
		}
		a.command(s.Text())
	}
	c.Wait()
	return nil
}

//go:embed loader.js
var loader string

func main() {
	home, err := os.UserHomeDir()
	if err != nil {
		log.Fatal(err)
	}
	if f, err := os.OpenFile(logPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		log.SetOutput(f)
	}
	exe, _ := os.Executable()
	bundle := filepath.Dir(filepath.Dir(filepath.Dir(exe)))
	if strings.Contains(exe, "/AppTranslocation/") {
		alert(T("Спершу перетягни CableDisk у теку «Програми» і запусти звідти."))
		return
	}
	a := &app{root: filepath.Join(home, "Phones"), support: filepath.Join(home, "Library/Application Support/CableDisk"), devs: map[string]*device{}}
	os.MkdirAll(a.support, 0o700)
	os.MkdirAll(a.root, 0o755)
	lock, err := os.OpenFile(filepath.Join(a.support, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		log.Fatal(err)
	}
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return // уже запущено
	}
	log.Printf("CableDisk %s", version)
	a.login = fileExists(agentPath())
	a.save()
	a.sweep()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	quit := make(chan struct{})
	go func() {
		if err := a.menu(bundle); err != nil {
			log.Printf(T("меню: %v"), err)
		}
		close(quit)
	}()
	go a.watch()
	if seen := filepath.Join(a.support, "seen"); !fileExists(seen) {
		os.WriteFile(seen, nil, 0o600)
		go help()
	}
	t := time.NewTicker(2 * time.Second)
	for {
		select {
		case <-t.C:
			a.check()
			continue
		case <-stop:
		case <-quit:
		}
		a.shutdown()
		return
	}
}
