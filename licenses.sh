#!/bin/sh
# Copies the licence of every third-party package the build uses, for the images to carry next to what they ship.
#   licenses.sh go <dir> <packages…>    the Go modules those packages are built from
#   licenses.sh npm <dir>               the npm packages installed here, without the ones only development needs
set -eu
kind=$1; out=$2; shift 2
mkdir -p "$out"

# copy <package> <its directory>
copy() {
  found=
  for f in "$2"/[Ll][Ii][Cc][Ee][Nn][CcSs][Ee]* "$2"/COPYING* "$2"/NOTICE*; do
    [ -f "$f" ] || continue
    mkdir -p "$out/$1"; cp "$f" "$out/$1/"; found=1
  done
  [ -n "$found" ] || echo "$1" >> "$out/without-a-licence-file.txt"
}

case $kind in
go)
  go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' "$@" | sort -u | while read -r name dir; do copy "$name" "$dir"; done
  cp "$(go env GOROOT)/LICENSE" "$out/go-LICENSE"
  ;;
npm)
  npm ls --all --omit=dev --parseable 2>/dev/null | grep /node_modules/ | sort -u | while read -r dir; do
    [ -L "$dir" ] || copy "${dir##*/node_modules/}" "$dir"
  done
  ;;
esac
