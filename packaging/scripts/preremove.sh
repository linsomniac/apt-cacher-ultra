#!/bin/sh
set -e

# Debian prerm is invoked with $1 in {remove, upgrade, deconfigure,
# failed-upgrade}. Only stop and disable on outright remove. On upgrade
# this (the old package's) prerm stops nothing, so the daemon keeps
# running the old binary until the new package's postinst restarts it
# (try-restart: only if it is running); disabling here would leave it
# disabled afterwards. Skip host systemd calls when operating on another
# root (DPKG_ROOT), and prefer deb-systemd-invoke for stop so
# /usr/sbin/policy-rc.d is honoured.
if [ -z "${DPKG_ROOT:-}" ] && [ "$1" = "remove" ] && [ -d /run/systemd/system ]; then
    if command -v deb-systemd-invoke >/dev/null 2>&1; then
        deb-systemd-invoke stop apt-cacher-ultra.service >/dev/null || :
    else
        systemctl stop apt-cacher-ultra.service >/dev/null 2>&1 || :
    fi
    systemctl disable apt-cacher-ultra.service >/dev/null 2>&1 || :
fi
