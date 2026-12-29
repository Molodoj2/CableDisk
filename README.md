# CableDisk

Plug in your Android phone or Nintendo Switch and it shows up in Finder as a regular disk. A tiny macOS menu bar app with nothing to install on the phone. The Switch connects through DBI's MTP Responder.

The app follows your Mac's language: Ukrainian if it comes first in System Settings, English otherwise.

## Features

- Read, write, rename, move and delete files on the phone, its memory card and the Switch SD card
- Send files larger than 4 GB from the menu (Finder refuses them on this kind of disk)
- An interrupted copy to the phone never damages the existing file
- Nothing is sent anywhere: the disk is served only on your Mac

## Build

Requires a Mac with Apple Silicon.

    brew install go libusb
    ./build.sh

The app appears in `build/CableDisk.app`. Drag it to Applications.

## Setup

- **Android:** enable USB debugging in Developer options, connect the cable and tap Allow. If `adb` is not installed, the app downloads the official one from Google.
- **Nintendo Switch:** open DBI and start MTP Responder.

## Code

- `phone/`: the main app and Android support (Go, adb client, local WebDAV disk)
- `helper/`: the Switch module (Go, libusb, MTP)
- `menu.js`: the menu

Tests: `cd phone && go test .` and `cd helper && CABLEDISK_NO_OPEN=1 go test .`

## Known limits

- Switch saves are read-only on purpose: DBI can mix up which game they belong to after a reconnect.
- DBI drops non-Latin letters from file names, so they are transliterated on the Switch.
- macOS occasionally fails to read a file from a WebDAV disk. Copy it again.

## License

MIT, see [LICENSE](LICENSE). The Switch module links libusb, which is licensed under LGPL-2.1.
