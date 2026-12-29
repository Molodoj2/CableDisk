package main

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// findADB шукає adb, а якщо його немає, бере офіційний від Google.
func (a *app) findADB() (string, error) {
	own := filepath.Join(a.support, "platform-tools/adb")
	for _, p := range []string{own, "/opt/homebrew/bin/adb", "/usr/local/bin/adb"} {
		if fileExists(p) {
			return p, nil
		}
	}
	a.setStatus(T("Завантажую компонент Android від Google…"))
	if err := a.download(); err != nil {
		return "", fmt.Errorf(T("завантаження adb: %w"), err)
	}
	return own, nil
}

func (a *app) download() error {
	c := http.Client{Timeout: 10 * time.Minute}
	r, err := c.Get("https://dl.google.com/android/repository/platform-tools-latest-darwin.zip")
	if err != nil {
		return err
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		return errors.New(r.Status)
	}
	tmp, err := os.MkdirTemp(a.support, "adb")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	zip := filepath.Join(tmp, "adb.zip")
	f, err := os.Create(zip)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r.Body)
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if out, err := exec.Command("/usr/bin/ditto", "-x", "-k", zip, tmp).CombinedOutput(); err != nil {
		return fmt.Errorf("%v %s", err, out)
	}
	// Не довіряємо самому лише HTTPS: adb має бути підписаний Google.
	if out, err := exec.Command("/usr/bin/codesign", "--verify", "--strict", `-R=anchor apple generic and certificate leaf[subject.OU] = "EQHXZ8M8AV"`, filepath.Join(tmp, "platform-tools/adb")).CombinedOutput(); err != nil {
		return fmt.Errorf(T("підпис adb: %s"), strings.TrimSpace(string(out)))
	}
	dst := filepath.Join(a.support, "platform-tools")
	os.RemoveAll(dst)
	return os.Rename(filepath.Join(tmp, "platform-tools"), dst)
}

func agentPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library/LaunchAgents", agentID+".plist")
}

func (a *app) toggleLogin() {
	p := agentPath()
	var err error
	if fileExists(p) {
		err = os.Remove(p)
	} else {
		exe, _ := os.Executable()
		var x bytes.Buffer
		xml.EscapeText(&x, []byte(exe))
		os.MkdirAll(filepath.Dir(p), 0o755)
		err = os.WriteFile(p, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>`+agentID+`</string>
<key>ProgramArguments</key><array><string>`+x.String()+`</string></array>
<key>RunAtLoad</key><true/>
</dict></plist>
`), 0o644)
	}
	if err != nil {
		log.Printf(T("автозапуск: %v"), err)
	}
	a.mu.Lock()
	a.login = fileExists(p)
	a.save()
	a.mu.Unlock()
}

func alert(text string) {
	exec.Command("/usr/bin/osascript", "-e", "on run a", "-e", `activate`, "-e",
		`display dialog (item 1 of a) with title "CableDisk" buttons {item 2 of a} default button 1`, "-e", "end run", text, T("Зрозуміло")).Run()
}

func help() {
	if lang == "uk" {
		alert(helpUK)
	} else {
		alert(helpEN)
	}
}

const helpUK = `Телефон (один раз):

1. Налаштування → Про телефон → натисни 7 разів на «Номер збірки».
2. Налаштування → Для розробників → увімкни «Налагодження USB».
   (Xiaomi: пункти лежать у «Розширені налаштування», а замість номера збірки тисни на версію MIUI або HyperOS.)
3. Під’єднай телефон кабелем і натисни «Дозволити», поставивши галочку «Завжди дозволяти з цього комп’ютера».

Nintendo Switch: відкрий DBI і запусти MTP Responder.

Далі пристрій сам з’являтиметься у Finder. Якщо не з’явився, спробуй інший кабель: деякі вміють лише заряджати.`

const helpEN = `Phone (once):

1. Settings → About phone → tap “Build number” 7 times.
2. Settings → Developer options (sometimes under System) → turn on “USB debugging”.
   (Xiaomi: look in “Additional settings”, and tap the MIUI or HyperOS version instead of the build number.)
3. Connect the phone with a cable, tick “Always allow from this computer” and tap “Allow”.

Nintendo Switch: open DBI and start MTP Responder.

After that the device appears in Finder by itself. If it doesn’t, try another cable: some can only charge.`
