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
	"Switch зайнятий копіюванням":                      "Switch is busy copying",
	"тут лише читання":                                 "this place is read-only",
	"не підтримується":                                 "not supported",
	"це папка":                                         "this is a folder",
	"службова папка":                                   "system folder",
	"погана адреса призначення":                        "bad destination",
	"Switch: %s, читання шматками: %v, понад 4 ГБ: %v": "Switch: %s, partial reads: %v, over 4 GB: %v",
	"Switch: іде копіювання, диск не вийнято":          "Switch: copying, disk not ejected",
	"Switch: з’єднання втрачено: %v":                   "Switch: connection lost: %v",
	"потрібен шлях до switch.json":                     "path to switch.json is required",
	"Switch відповів кодом 0x%04X":                     "Switch replied with code 0x%04X",
	"сеанс закрито":                                    "session closed",
	"обірвана відповідь MTP":                           "truncated MTP reply",
	"невідомий контейнер MTP %d":                       "unknown MTP container %d",
	"файл обірвався під час копіювання: %w":            "file was cut off while copying: %w",
	"файл обірвався під час копіювання":                "file was cut off while copying",
	"зайві дані у відповіді MTP":                       "extra data in MTP reply",
	"Сховище %X":                                       "Storage %X",
	"Switch цього не підтримує":                        "Switch does not support this",
	"Switch не повернув номер файлу":                   "Switch did not return a file number",
	"Switch: надсилання: %v":                           "Switch: sending: %v",
	"Обери папку всередині диска Switch":               "Choose a folder inside the Switch disk",
	"Надсилаю на Switch: %d%%":                         "Sending to Switch: %d%%",
	"Надсилаю на Switch: 0%":                           "Sending to Switch: 0%",
	"Switch: надсилання %s: %v":                        "Switch: sending %s: %v",
	"Switch не під’єднано":                             "Switch is not connected",
	"Switch під’єднано, але MTP не запущено":           "Switch is connected but MTP is not running",
	"Switch зайнятий іншою програмою":                  "Switch is used by another app",
	"немає такого файлу":                               "no such file",
	"від’ємна позиція":                                 "negative position",
	"Не записано «":                                    "Not saved: “",
	"»: ":                                              "”: ",
	"папка не порожня":                                 "folder is not empty",
	"скасовано":                                        "cancelled",
	"Не вдалося прочитати файли, деталі в журналі":     "Could not read the files, see the log",
	"Не надіслано «":                                   "Not sent: “",
	"Надіслано файлів: %d":                             "Files sent: %d",
	", уже були: %d":                                   ", already there: %d",
}
