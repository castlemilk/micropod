#!/usr/bin/env bash
# Both Mac jobs use the same pinned Go. A miss leaves setup-go in charge.
set -euo pipefail
want="${1:?expected Go version}"
[[ "$want" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || { echo "found=false" >> "$GITHUB_OUTPUT"; exit 0; }

# Check the installed binary, without letting it download another toolchain.
export GOTOOLCHAIN=local
for go in \
    "$HOME/go/pkg/mod/golang.org/toolchain@v0.0.1-go${want}.darwin-arm64/bin/go" \
    "$HOME/.local/share/mise/installs/go/${want}/bin/go" \
    "/opt/homebrew/opt/go/libexec/bin/go" \
    "$(command -v go || true)"; do
    [[ "$go" = /* && -x "$go" ]] || continue
    version="$("$go" env GOVERSION 2>/dev/null)" || continue
    [[ "$version" = "go$want" ]] || continue
    root="$("$go" env GOROOT 2>/dev/null)" || continue
    [[ "$root" = /* && -x "$root/bin/go" && -x "$root/bin/gofmt" ]] || continue
    # A partial install can still print the correct version. Verify that the
    # selected tree resolves its standard library before putting it on PATH.
    [[ "$("$root/bin/go" env GOVERSION 2>/dev/null)" = "go$want" ]] || continue
    GOPROXY=off "$root/bin/go" list -deps std >/dev/null 2>&1 || continue
    printf '%s\n' "$root/bin" >> "$GITHUB_PATH"
    echo "GOTOOLCHAIN=local" >> "$GITHUB_ENV"
    echo "found=true" >> "$GITHUB_OUTPUT"
    echo "Reusing preinstalled Go $want at $root/bin"
    exit 0
done
echo "found=false" >> "$GITHUB_OUTPUT"
