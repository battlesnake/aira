#!/bin/bash

set -xe

INSTALL_INTEL="${AIRA_INSTALL_INTEL:-auto}"
for arg in "$@"; do
    case "$arg" in
        --with-intel) INSTALL_INTEL="1" ;;
        --no-intel) INSTALL_INTEL="0" ;;
        *)
            echo "usage: $0 [--with-intel|--no-intel]" >&2
            exit 2
            ;;
    esac
done

mkdir -p ~/.local/bin

go build -o bin/ ./cmd/aira/...

install bin/aira ~/.local/bin/aira

if [ "$INSTALL_INTEL" = "1" ]; then
    cargo build --release --manifest-path rust/aira-intel/Cargo.toml --bin aira-intel
    install rust/aira-intel/target/release/aira-intel ~/.local/bin/aira-intel
elif [ "$INSTALL_INTEL" = "auto" ]; then
    if [ -x rust/aira-intel/target/release/aira-intel ]; then
        install rust/aira-intel/target/release/aira-intel ~/.local/bin/aira-intel
    elif [ -x bin/aira-intel ]; then
        install bin/aira-intel ~/.local/bin/aira-intel
    fi
fi

~/.local/bin/aira install
