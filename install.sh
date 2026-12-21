#!/bin/bash

set -euo pipefail

REPO_DIR="$(cd "$(dirname "$0")" && pwd)"
INSTALL_INTEL="${AIRA_INSTALL_INTEL:-1}"
for arg in "$@"; do
    case "$arg" in
        --with-intel) INSTALL_INTEL="1" ;;
        --no-intel) INSTALL_INTEL="0" ;;
        -h|--help)
            echo "usage: $0 [--with-intel|--no-intel]" >&2
            exit 0
            ;;
        *)
            echo "usage: $0 [--with-intel|--no-intel]" >&2
            exit 2
            ;;
    esac
done

if [ "$INSTALL_INTEL" = "0" ]; then
    exec make -C "$REPO_DIR" install-no-intel
fi

exec make -C "$REPO_DIR" install AIRA_INSTALL_INTEL=1
