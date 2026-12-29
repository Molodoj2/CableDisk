package main

import (
	"os"
	"os/exec"
	"regexp"
)

// Мова програми: українська, якщо вона перша в налаштуваннях Mac, інакше англійська.
// CableDisk передає її меню та SwitchDisk через CABLEDISK_LANG.
var lang = findLang()

func findLang() string {
	if l := os.Getenv("CABLEDISK_LANG"); l != "" {
		return l
	}
	out, _ := exec.Command("/usr/bin/defaults", "read", "-g", "AppleLanguages").Output()
	if regexp.MustCompile(`^[(\s"]*uk\b`).Match(out) {
		return "uk"
	}
	return "en"
}

// T перекладає напис мовою програми.
func T(uk string) string {
	if en, ok := english[uk]; ok && lang != "uk" {
		return en
	}
	return uk
}

var english = map[string]string{
	"adb: неочікувана відповідь %q": "adb: unexpected reply %q",
	"зв’язок з телефоном обірвався": "lost connection to the phone",
	"код %s: %s": "code %s: %s",
	"файл обірвався: %d байтів із %d": "file was cut off: %d of %d bytes",
	"немає такого файлу":              "no such file",
	"тут не можна":                    "not allowed here",
	"така назва вже є":                "that name already exists",
	"папка не порожня":                "folder is not empty",
	"Пам’ять телефону":                "Phone storage",
	"Картка ":                         "Card ",
	"на телефоні мало місця":          "not enough space on the phone",
	"Не записано «":                   "Not saved: “",
	"»: ":                             "”: ",
	"читання %s: %v":                  "reading %s: %v",
	"від’ємна позиція":                "negative position",
	"прийшло %d байтів із %d":         "got %d of %d bytes",
	"%s підключено":                   "%s connected",
	"%s відключено":                   "%s disconnected",
	"Диск зайнятий: закрий файли з телефону":                         "Disk is busy: close files from the phone",
	"Не працює компонент Android, деталі в журналі":                  "Android component is not working, see the log",
	"Спершу перетягни CableDisk у теку «Програми» і запусти звідти.": "First drag CableDisk to the Applications folder and open it from there.",
	"меню: %v":       "menu: %v",
	"скасовано":      "cancelled",
	"надсилання: %v": "sending: %v",
	"Не вдалося прочитати файли, деталі в журналі": "Could not read the files, see the log",
	"Надсилаю: %d%%":       "Sending: %d%%",
	"Надсилаю: 0%":         "Sending: 0%",
	"надсилання %s: %v":    "sending %s: %v",
	"Не надіслано «":       "Not sent: “",
	"Надіслано файлів: %d": "Files sent: %d",
	", уже були: %d":       ", already there: %d",
	"Обери папку в пам’яті телефону або на картці": "Choose a folder in the phone storage or on the card",
	"Завантажую компонент Android від Google…":     "Downloading the Android component from Google…",
	"завантаження adb: %w":                         "downloading adb: %w",
	"підпис adb: %s":                               "adb signature: %s",
	"автозапуск: %v":                               "open at login: %v",
	"Зрозуміло":                                    "OK",
}
