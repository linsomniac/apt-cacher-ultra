#!/bin/bash
# build-fixtures.sh builds the e2e/auth upstream under $1 (default
# /fixtures): two signed dists/ repositories with one package each, the
# TLS certificates nginx serves them with, and nginx's password file. It
# runs in the Dockerfile's `fixtures` stage.
#
# Layout produced:
#   keys/acu-e2e.gpg, keys/fingerprint   the throwaway signing key
#   tls/ca.crt                           the throwaway test CA (its key is
#                                        not kept)
#   tls/server.crt, tls/server.key       nginx's certificate for both names
#   htpasswd                             bearer:s3cret, other:0ther-pa55 and
#                                        odd:a%41:b+c (apr1)
#   www/pool-only.test/, www/all.test/   the repositories, `deb
#                                        https://<host>/ acu main`
#
# The package of www/<host> is acu-pool-only or acu-all, version 1.0; it
# installs one file, /usr/share/acu-e2e/<name>, that holds "<name> 1.0".
#
# AIDEV-NOTE: as in e2e/flat (ruling R-H2-1), the signing key and the CA
# are generated here, at image build time, and never leave the image; no
# key is committed. Nothing carries a Valid-Until, the key never expires
# and the certificates last ten years, so a cached fixtures layer stays
# valid; `docker build --no-cache-filter fixtures …` regenerates them.
# The passwords are test.sh's too (SECRET, OTHER_PASS, ODD_PASS): change both together.
set -euo pipefail

OUT="${1:-/fixtures}"
WORK="$(mktemp -d)"
cleanup() {
    GNUPGHOME="$WORK/gnupg" gpgconf --kill gpg-agent 2> /dev/null || true
    rm -rf "$WORK"
}
trap cleanup EXIT

export GNUPGHOME="$WORK/gnupg"
mkdir -m 700 "$GNUPGHOME"
gpg --batch --quiet --pinentry-mode loopback --passphrase '' \
    --quick-generate-key 'apt-cacher-ultra e2e-auth throwaway key <e2e-auth@example.invalid>' \
    rsa3072 sign 0
FPR="$(gpg --list-keys --with-colons | awk -F: '/^fpr:/ {print $10; exit}')"
mkdir -p "$OUT/keys"
gpg --batch --yes --output "$OUT/keys/acu-e2e.gpg" --export "$FPR"
printf '%s\n' "$FPR" > "$OUT/keys/fingerprint"

# mkdeb NAME VERSION ARCH OUT: a one-file binary package.
mkdeb() {
    local name=$1 ver=$2 arch=$3 out=$4
    local d="$WORK/deb/$name-$ver"
    mkdir -p "$d/DEBIAN" "$d/usr/share/acu-e2e" "$(dirname "$out")"
    printf '%s %s\n' "$name" "$ver" > "$d/usr/share/acu-e2e/$name"
    cat > "$d/DEBIAN/control" << EOF
Package: $name
Version: $ver
Architecture: $arch
Maintainer: apt-cacher-ultra e2e <noreply@example.invalid>
Section: misc
Priority: optional
Description: e2e/auth fixture package
 Installs /usr/share/acu-e2e/$name, which holds its version.
EOF
    dpkg-deb --root-owner-group --build "$d" "$out" > /dev/null
}

# build_repo HOST PACKAGE: a signed dists/ repository at the host root,
# `deb https://HOST/ acu main`, inline (InRelease only).
build_repo() {
    local d="$OUT/www/$1" pkg=$2
    mkdeb "$pkg" 1.0 amd64 "$d/pool/main/a/$pkg/${pkg}_1.0_amd64.deb"
    mkdir -p "$d/dists/acu/main/binary-amd64"
    (cd "$d" && apt-ftparchive packages pool/main > dists/acu/main/binary-amd64/Packages)
    gzip -9nk "$d/dists/acu/main/binary-amd64/Packages"
    (cd "$d/dists/acu" && apt-ftparchive \
        -o APT::FTPArchive::Release::Origin=acu-e2e \
        -o APT::FTPArchive::Release::Label=acu-e2e \
        -o APT::FTPArchive::Release::Suite=acu \
        -o APT::FTPArchive::Release::Codename=acu \
        -o APT::FTPArchive::Release::Components=main \
        -o APT::FTPArchive::Release::Architectures=amd64 \
        release . > "$WORK/Release")
    gpg --batch --quiet --yes --default-key "$FPR" --clearsign \
        --output "$d/dists/acu/InRelease" "$WORK/Release"
}

build_repo pool-only.test acu-pool-only
build_repo all.test acu-all

# The test CA and nginx's certificate for both names. The daemon (through
# the system trust store) and the direct-apt control trust the CA.
mkdir -p "$OUT/tls"
openssl req -x509 -new -nodes -newkey rsa:2048 -days 3650 \
    -keyout "$WORK/ca.key" -out "$OUT/tls/ca.crt" \
    -subj '/CN=apt-cacher-ultra e2e-auth throwaway upstream CA' \
    -addext 'basicConstraints=critical,CA:TRUE' \
    -addext 'keyUsage=critical,keyCertSign,cRLSign' 2> /dev/null
openssl req -new -nodes -newkey rsa:2048 \
    -keyout "$OUT/tls/server.key" -out "$WORK/server.csr" \
    -subj '/CN=pool-only.test' 2> /dev/null
cat > "$WORK/server.ext" << 'EOF'
basicConstraints = CA:FALSE
keyUsage = critical, digitalSignature, keyEncipherment
extendedKeyUsage = serverAuth
subjectAltName = DNS:pool-only.test, DNS:all.test
EOF
openssl x509 -req -days 3650 -in "$WORK/server.csr" \
    -CA "$OUT/tls/ca.crt" -CAkey "$WORK/ca.key" -set_serial 1 \
    -extfile "$WORK/server.ext" -out "$OUT/tls/server.crt" 2> /dev/null

# bearer is the user of every scenario; `other` is a second valid client, so
# a scenario can tell the client's header from the cache's own; `odd` has a
# password with %, : and + in it (apt-parity: the cache must write the same
# header apt does).
{
    printf 'bearer:%s\n' "$(openssl passwd -apr1 s3cret)"
    printf 'other:%s\n' "$(openssl passwd -apr1 0ther-pa55)"
    printf 'odd:%s\n' "$(openssl passwd -apr1 'a%41:b+c')"
} > "$OUT/htpasswd"

# Shape self-checks: a scenario relying on these would pass for the wrong
# reason without them.
for h in pool-only.test all.test; do
    if ! grep -q '^Filename: pool/main/' "$OUT/www/$h/dists/acu/main/binary-amd64/Packages"; then
        echo "build-fixtures: $h's Packages names no pool/main file" >&2
        exit 1
    fi
    if ! grep -q '^-----BEGIN PGP SIGNATURE-----$' "$OUT/www/$h/dists/acu/InRelease"; then
        echo "build-fixtures: $h's InRelease is not signed" >&2
        exit 1
    fi
done
openssl verify -CAfile "$OUT/tls/ca.crt" "$OUT/tls/server.crt" > /dev/null

chmod -R a+rX "$OUT"
echo "build-fixtures: key $FPR"
