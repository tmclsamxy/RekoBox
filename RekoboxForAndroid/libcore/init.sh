#!/bin/bash

set -e

if [ -z "$GOPATH" ]; then
    GOPATH=$(go env GOPATH)
fi

# Install gomobile
if [ ! -x "$GOPATH/bin/gomobile-matsuri" ] || [ ! -x "$GOPATH/bin/gobind-matsuri" ]; then
    tools=$(mktemp -d)
    trap 'rm -rf "$tools"' EXIT
    git clone https://github.com/MatsuriDayo/gomobile.git "$tools"
    git -C "$tools" checkout --detach 17d6af34f6bd6d7e1e428e0c652c8b54a46bda4f
    mkdir -p "$GOPATH/bin"
    for tool in gomobile gobind; do
        go -C "$tools" build -o "$GOPATH/bin/$tool-matsuri" "./cmd/$tool"
    done
fi
