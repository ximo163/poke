#!/bin/sh
# ±àÒë³ö dist/poke-linux-amd64 ºÍ dist/poke-linux-arm64
set -e
cd "$(dirname "$0")"
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath -ldflags "-s -w" -o "dist/poke-linux-$arch" ./cmd/poke
done
ls -l dist
