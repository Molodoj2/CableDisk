package main

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// SwitchDisk: модуль CableDisk для Nintendo Switch (DBI → MTP Responder).
// Запускає його menu.js; команди приходять у stdin, стан іде в switch.json.
// Коли stdin закривається (CableDisk завершено), диск виймається.

type app struct {
	stateFile, dir string
	mu             sync.Mutex
	last, text     string
	fs             *davFS
	sending        atomic.Bool
	cmds           chan string
	open           func() (pipe, error)
}

func (a *app) state(s string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s == a.last {
		return
	}
	a.last, a.text = s, ""
	a.write()
	log.Printf("Switch: %s", s)
}

// note показує рядок у меню: поступ або підсумок надсилання.
func (a *app) note(s string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.last == "ready" && s != a.text {
		a.text = s
		a.write()
	}
}

func (a *app) write() {
	b, _ := json.Marshal(map[string]any{"state": a.last, "note": a.text, "sending": a.sending.Load()})
	tmp := a.stateFile + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		os.Rename(tmp, a.stateFile)
	}
}

func mounted(dir string) bool {
	out, _ := exec.Command("/sbin/mount").Output()
	return strings.Contains(string(out), " on "+dir+" (")
}

func unmount(dir string) {
	if mounted(dir) {
		if exec.Command("/sbin/umount", dir).Run() != nil {
			exec.Command("/sbin/umount", "-f", dir).Run()
		}
	}
	os.Remove(dir) // лише якщо порожня
}

func (a *app) mount(m *mtp) (func(), error) {
	key := make([]byte, 16)
	rand.Read(key)
	prefix := "/" + hex.EncodeToString(key)
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	fs := newDav(m, prefix)
	fs.warn = a.note
	a.fs = fs
	srv := &http.Server{Handler: fs}
	go srv.Serve(l)
	done, warmed := make(chan struct{}), make(chan struct{})
	stop := func() { close(done); unmount(a.dir); srv.Close(); <-warmed }
	go func() { defer close(warmed); fs.warm(done) }()
	if err := os.MkdirAll(a.dir, 0o755); err != nil {
		stop()
		return nil, err
	}
	c := exec.Command("/sbin/mount_webdav", "-S", "-v", "Switch", "http://"+l.Addr().String()+prefix+"/", a.dir)
	if out, err := c.CombinedOutput(); err != nil {
		stop()
		return nil, errors.New("mount_webdav: " + err.Error() + " " + strings.TrimSpace(string(out)))
	}
	return stop, nil
}

var noOpen = os.Getenv("CABLEDISK_NO_OPEN") != ""

func (a *app) show() {
	if noOpen {
		return
	}
	exec.Command("/usr/bin/open", a.dir).Run()
}

// session живе, доки Switch під’єднано. false = програму завершують.
func (a *app) session(p pipe) bool {
	a.state("connecting")
	m, err := openMTP(p)
	if err != nil {
		log.Printf("Switch: %v", err)
		p.Close()
		a.state("error")
		return a.idle(3 * time.Second)
	}
	defer m.close()
	log.Printf(T("Switch: %s, читання шматками: %v, понад 4 ГБ: %v"), m.model, m.ops[opGetPartial], m.ops[opGetPartial64])
	stop, err := a.mount(m)
	if err != nil {
		log.Printf("Switch: %v", err)
		a.state("error")
		return a.idle(3 * time.Second)
	}
	defer func() {
		if stop != nil {
			stop()
		}
	}()
	quit, sent := new(atomic.Bool), make(chan struct{}, 1)
	sent <- struct{}{}
	defer func() { quit.Store(true); <-sent }() // спершу дочекатися надсилання
	a.state("ready")
	a.show()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	for {
		select {
		case c, ok := <-a.cmds:
			if !ok {
				return false
			}
			if arg, ok := strings.CutPrefix(c, "send "); ok {
				if stop != nil && a.sending.CompareAndSwap(false, true) {
					<-sent
					go func(f *davFS) { a.send(arg, f, quit); sent <- struct{}{} }(a.fs)
				}
				continue
			}
			switch c {
			case "eject":
				if m.busy.Load() || a.sending.Load() {
					log.Print(T("Switch: іде копіювання, диск не вийнято"))
					continue
				}
				if stop != nil {
					stop()
					stop = nil
				}
				a.state("ejected")
			case "open":
				if stop == nil {
					if stop, err = a.mount(m); err != nil {
						log.Printf("Switch: %v", err)
						stop = nil
						continue
					}
					a.state("ready")
				}
				a.show()
			}
		case <-t.C:
			if !p.present() || m.failed() != nil {
				if err := m.failed(); err != nil {
					log.Printf(T("Switch: з’єднання втрачено: %v"), err)
				}
				return true
			}
			if stop != nil && !a.sending.Load() && !mounted(a.dir) { // вийняли з Finder
				stop()
				stop = nil
				a.state("ejected")
			}
		}
	}
}

func (a *app) idle(d time.Duration) bool {
	select {
	case c, ok := <-a.cmds:
		if ok && c == "free" {
			exec.Command("/usr/bin/osascript", "-e", `tell application id "com.google.android.mtpviewer" to quit`).Run()
			time.Sleep(time.Second)
		}
		return ok
	case <-time.After(d):
		return true
	}
}

func (a *app) loop() {
	unmount(a.dir)
	a.state("none")
	for {
		p, err := a.open()
		if err == nil {
			if !a.session(p) {
				break
			}
			continue
		}
		switch err {
		case errNone:
			a.state("none")
		case errWait:
			a.state("waiting")
		case errBusy:
			a.state("busy")
		default:
			log.Printf("Switch: %v", err)
			a.state("error")
		}
		if !a.idle(time.Second) {
			break
		}
	}
	a.state("none")
}

func main() {
	if len(os.Args) != 2 {
		log.Fatal(T("потрібен шлях до switch.json"))
	}
	home, _ := os.UserHomeDir()
	if f, err := os.OpenFile(filepath.Join(home, "Library/Logs/CableDisk.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		log.SetOutput(f)
	}
	if err := usbInit(); err != nil {
		log.Fatal(err)
	}
	a := &app{stateFile: os.Args[1], dir: filepath.Join(home, "Phones/Switch"), cmds: make(chan string)}
	a.open = func() (pipe, error) {
		p, err := usbOpen()
		if err != nil {
			return nil, err
		}
		return p, nil
	}
	lines := make(chan string)
	go func() {
		s := bufio.NewScanner(os.Stdin)
		s.Buffer(nil, 16<<20)
		for s.Scan() {
			lines <- strings.TrimSpace(s.Text())
		}
		close(lines)
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	signal.Ignore(syscall.SIGPIPE)
	go func() {
		defer close(a.cmds)
		for {
			select {
			case l, ok := <-lines:
				if !ok {
					return
				}
				a.cmds <- l
			case <-sig:
				return
			}
		}
	}()
	a.loop()
}
