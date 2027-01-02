#!/usr/bin/env bash
# Runs every check that needs no device; CI runs the same. Secrets in the history are checked by check-secrets.sh.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."

# What takes no time comes first.
python3 -B scripts/check_docs.py
bash -n install.sh
python3 -B -m unittest discover -s tests -p 'test_*.py' </dev/null
unformatted=$(gofmt -l cmd internal)
if [[ -n $unformatted ]]; then
  printf 'Run gofmt on:\n%s\n' "$unformatted" >&2
  exit 1
fi
go mod verify
go vet ./...

# The tests talk to a D-Bus daemon of their own.
command -v dbus-daemon >/dev/null
go test -race -count=1 ./...
