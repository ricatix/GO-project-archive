#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
mkdir -p dist
for os in darwin linux; do
  for arch in amd64 arm64; do
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -o "dist/project-archive-$os-$arch" ./cmd/project-archive
  done
done
