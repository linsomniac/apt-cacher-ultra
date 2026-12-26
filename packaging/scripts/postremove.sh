#!/bin/sh
set -e

if [ -d /run/systemd/system ]; then
    systemctl daemon-reload >/dev/null 2>&1 || :
fi

# On purge, intentionally preserve both /var/cache/apt-cacher-ultra (so cached
# content and keys survive reinstall) and the apt-cacher-ultra system account.
# Following standard Debian policy for preserved service data, deleting the
# system user while its files remain on disk risks UID reuse by another package
# (granting access to preserved MITM CA/ACME private keys and cache state) and
# breaks subsequent reinstalls with mismatched ownership inside the cache dir.
