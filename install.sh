#!/bin/sh
# Installs the newest release of lgta: curl -fsSL https://raw.githubusercontent.com/Ch00k/lgta/main/install.sh | sh
set -eu

RELEASES="https://github.com/Ch00k/lgta/releases"

# The same key as in internal/update/update.go.
PUBLIC_KEY="g6mZ08jNpbviNyra2VpP5r9U+3omA0HfVypXDmyEjAw="

fail() {
    echo "Error: $1" >&2
    exit 1
}

# Checks that the list of checksums is signed by lgta's author. LibreSSL, which macOS has, and old versions of OpenSSL
# cannot do that.
check_signature() {
    case $(openssl version 2>/dev/null) in
    "OpenSSL "[3-9]*) ;;
    *)
        echo "Only the checksum is checked, not the signature, because that needs OpenSSL 3 or later."
        return
        ;;
    esac

    curl -fsSL -o "$tmp/sig" "$RELEASES/latest/download/checksums.txt.sig" || fail "the release has no signature"

    # The text before the key says in Base64 that it is an Ed25519 key.
    printf '%s\n' "-----BEGIN PUBLIC KEY-----" "MCowBQYDK2VwAyEA$PUBLIC_KEY" "-----END PUBLIC KEY-----" >"$tmp/key"

    openssl pkeyutl -verify -rawin -pubin -inkey "$tmp/key" -in "$tmp/sums" -sigfile "$tmp/sig" >/dev/null 2>&1 ||
        fail "the signature of the newest release is wrong, so it may not come from lgta's author; nothing was installed"
}

# Everything is in a function, so that nothing runs when the download of this script breaks off.
main() {
    command -v curl >/dev/null 2>&1 || fail "curl is required but not installed"

    if command -v sha256sum >/dev/null 2>&1; then
        sha256="sha256sum"
    elif command -v shasum >/dev/null 2>&1; then
        sha256="shasum -a 256"
    else
        fail "sha256sum or shasum is required but neither is installed"
    fi

    case $(uname -s) in
    Linux) os=linux ;;
    Darwin) os=darwin ;;
    *) fail "lgta does not run on $(uname -s)" ;;
    esac

    case $(uname -m) in
    x86_64 | amd64) arch=amd64 ;;
    aarch64 | arm64) arch=arm64 ;;
    *) fail "lgta does not run on $(uname -m)" ;;
    esac

    # The first directory in PATH that the user may write to, or else ~/.local/bin.
    dir=""
    for candidate in "$HOME/.local/bin" "$HOME/bin" /usr/local/bin; do
        case ":$PATH:" in
        *":$candidate:"*)
            if [ -d "$candidate" ] && [ -w "$candidate" ]; then
                dir=$candidate
                break
            fi
            ;;
        esac
    done

    if [ -z "$dir" ]; then
        dir=$HOME/.local/bin
        mkdir -p "$dir"
    fi

    # The names of the programs carry the version, and the list of checksums has the names.
    tmp=$(mktemp -d)
    trap 'rm -rf "$tmp"' EXIT

    curl -fsSL -o "$tmp/sums" "$RELEASES/latest/download/checksums.txt" || fail "there is no release to download"
    check_signature

    line=$(grep "  lgta_v[^_]*_${os}_${arch}\$" "$tmp/sums") || fail "the newest release has no lgta for $os $arch"
    sum=${line%% *}
    name=${line##* }
    version=${name#lgta_}
    version=${version%%_*}

    # The file is next to the installed one, so that mv replaces that at once, also while it runs.
    file=$(mktemp "$dir/.lgta-install.XXXXXX")
    trap 'rm -rf "$tmp" "$file"' EXIT

    echo "Downloading lgta $version."
    curl -fsSL -o "$file" "$RELEASES/download/$version/$name" || fail "the download failed; try again later"

    [ "$($sha256 "$file" | cut -d ' ' -f 1)" = "$sum" ] || fail "the download has a wrong checksum; try again later"

    chmod 755 "$file"
    mv "$file" "$dir/lgta"

    echo "Installed $dir/lgta."

    case ":$PATH:" in
    *":$dir:"*) echo "To set it up, run: lgta init" ;;
    *) echo "Add $dir to your PATH, then set lgta up with: lgta init" ;;
    esac
}

main
