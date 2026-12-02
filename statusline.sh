#!/bin/bash
# Script dir via parameter expansion only (no dirname / subshell fork per
# tick). Made absolute because the build below cd's before using $DIR paths.
# C:/... counts as absolute for Git Bash on Windows.
DIR="${BASH_SOURCE[0]%/*}"
[ "$DIR" = "${BASH_SOURCE[0]}" ] && DIR=.
case "$DIR" in
    /* | [A-Za-z]:*) ;;
    *) DIR="$PWD/$DIR" ;;
esac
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
