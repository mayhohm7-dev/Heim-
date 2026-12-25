#!/bin/sh
# Baut Programm und Zusatzsoftware nach dist/.  Aufruf: ./bauen.sh v1.0.7
set -e
V=${1:?Version fehlt, zum Beispiel v1.0.7}
cd "$(dirname "$0")"
rm -rf dist && mkdir -p dist/addon/rc.d
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w -X main.version=$V" -o dist/heim-linux-arm64 .
(cd dist && sha256sum heim-linux-arm64 >heim-linux-arm64.sha256)
cp dist/heim-linux-arm64 dist/addon/heim.bin
cp addon/start.sh addon/lighttpd.conf addon/update_script dist/addon/
cp addon/heim dist/addon/rc.d/heim
echo "$V" >dist/addon/VERSION
chmod 755 dist/addon/update_script dist/addon/start.sh dist/addon/rc.d/heim dist/addon/heim.bin
(cd dist/addon && sha256sum heim.bin >heim.sha256)
tar -C dist/addon --owner=0 --group=0 -czf dist/heim-addon.tar.gz .
rm -rf dist/addon
ls -l dist
