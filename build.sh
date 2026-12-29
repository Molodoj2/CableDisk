#!/bin/bash
# Складає build/CableDisk.app повністю з цього коду.
# Треба: Mac з Apple Silicon, brew install go libusb
set -e
cd "$(dirname "$0")"
A=build/CableDisk.app/Contents
rm -rf build; mkdir -p $A/MacOS $A/Resources
export MACOSX_DEPLOYMENT_TARGET=13.0
(cd phone && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o ../$A/MacOS/CableDisk .)
(cd helper && go build -trimpath -ldflags "-s -w" -o ../$A/MacOS/SwitchDisk .)
cp Info.plist $A/
cp menu.js icon.icns $A/Resources/
codesign --force -s - $A/MacOS/SwitchDisk
codesign --force -s - build/CableDisk.app
codesign --verify --deep --strict build/CableDisk.app
echo "готово: build/CableDisk.app"
