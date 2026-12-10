#!/bin/bash
# SPDX-License-Identifier: GPL-3.0-only
# Copyright (c) 2026 Autonomy®

# Installs the MSYS2 packages pinned in msys2-packages.lock: downloads each file,
# checks its sha256 against the lock and installs them in one pacman transaction.
# Run inside the msys2-base release the lock was made for, before install.sh.
# MSYS2_REPO_URL: package repository (default https://repo.msys2.org/msys/x86_64).

set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
LOCK="$HERE/msys2-packages.lock"
REPO="${MSYS2_REPO_URL:-https://repo.msys2.org/msys/x86_64}"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

grep -Ev '^[[:space:]]*(#|$)' "$LOCK" > "$WORK/SHA256SUMS"
if [ ! -s "$WORK/SHA256SUMS" ]; then
    echo "ERROR: $LOCK names no package" >&2
    exit 1
fi

files=()
while read -r _ file; do
    echo "Downloading $file"
    curl -fsSL --retry 3 -o "$WORK/$file" "$REPO/$file"
    files+=("$WORK/$file")
done < "$WORK/SHA256SUMS"

(cd "$WORK" && sha256sum -c --quiet SHA256SUMS)
echo "Checksums match the lock (${#files[@]} packages)"

pacman -U --noconfirm --needed "${files[@]}"
