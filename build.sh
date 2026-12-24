#!/bin/bash
# Сборка TS3340.app. Нужен Go; на Mac подпись делает codesign, на Linux — rcodesign.
set -e
cd "$(dirname "$0")"
A=dist/TS3340.app; rm -rf dist; mkdir -p $A/Contents/MacOS $A/Contents/Resources
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build ${TAGS:+-tags $TAGS} -trimpath -ldflags="-s -w" -o $A/Contents/MacOS/TS3340 .
cp assets/Info.plist $A/Contents/; cp assets/icon.icns $A/Contents/Resources/
if command -v codesign >/dev/null; then codesign --force -s - $A; else "${RCODESIGN:-rcodesign}" sign $A; fi
