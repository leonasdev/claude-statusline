#!/bin/bash
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
BIN="$DIR/statusline"
# Git Bash / MSYS / Cygwin on Windows: the binary needs the .exe suffix for
# CreateProcess to launch it. $OSTYPE is a bash builtin ("msys" under Git
# Bash, "cygwin" under Cygwin), so this costs no fork per tick unlike uname.
case "$OSTYPE" in
    msys* | cygwin*) BIN="$BIN.exe" ;;
esac
SENTINEL="$DIR/.dump-stdin"
DUMP="$DIR/cc-stdin.json"
# Rebuild when any source (incl. platform_*.go) or go.mod is newer than the binary.
for f in "$DIR"/*.go "$DIR/go.mod"; do
    if [ -f "$f" ] && [ "$f" -nt "$BIN" ]; then
        (cd "$DIR" && go build -o "$BIN" . 2>"$DIR/build.log")
        break
    fi
done
if [ -e "$SENTINEL" ]; then
    rm -f "$SENTINEL"
    exec tee "$DUMP" | "$BIN"
else
    exec "$BIN"
fi
