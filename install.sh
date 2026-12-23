#!/bin/bash

set -euo pipefail

REPO_DIR="$(cd "$(dirname "$0")" && pwd)"
INSTALL_INTEL="${AIRA_INSTALL_INTEL:-1}"
INSTALL_BOARD_HOOKS="${AIRA_INSTALL_BOARD_HOOKS:-1}"
usage() {
    echo "usage: $0 [--with-intel|--no-intel] [--board-hooks|--no-board-hooks]" >&2
}
for arg in "$@"; do
    case "$arg" in
        --with-intel) INSTALL_INTEL="1" ;;
        --no-intel) INSTALL_INTEL="0" ;;
        --board-hooks) INSTALL_BOARD_HOOKS="1" ;;
        --no-board-hooks) INSTALL_BOARD_HOOKS="0" ;;
        -h|--help)
            usage
            exit 0
            ;;
        *)
            usage
            exit 2
            ;;
    esac
done

if [ "$INSTALL_INTEL" = "0" ]; then
    exec make -C "$REPO_DIR" install-no-intel AIRA_INSTALL_BOARD_HOOKS="$INSTALL_BOARD_HOOKS"
fi

exec make -C "$REPO_DIR" install AIRA_INSTALL_INTEL=1 AIRA_INSTALL_BOARD_HOOKS="$INSTALL_BOARD_HOOKS"
