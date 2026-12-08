#!/usr/bin/env bash
# shellcheck disable=SC2016  # the sed expressions hold test.sh's own text, $ included
# e2e/auth mutants: a maintainer tool, not part of `make e2e-auth`. It
# shows that each check of e2e/auth/test.sh can fail: it runs mutated
# copies of test.sh (and of nginx.conf) in an image `make e2e-auth`
# already built, mounted over the originals, and each mutant must turn the
# scenario it names to FAIL. A mutant that leaves it passing SURVIVED, and
# the tool then exits 1.
#
#   E2E_AUTH_IMAGES=ubuntu:24.04 make e2e-auth   # build the image first
#   bash e2e/auth/mutants.sh                     # every mutant
#   MUTANTS='safety-false safety-mkdir' bash e2e/auth/mutants.sh
#
#   E2E_AUTH_NAME   image name prefix, as run.sh's (default acu-e2e-auth)
#   MUTANT_IMAGE    the client image whose built image is used (default
#                   ubuntu:24.04)
#   MUTANTS         the mutants to run, whitespace-separated (default all)
#   TEST_SH         the test.sh to mutate (default e2e/auth/test.sh; an
#                   older copy shows what a mutant did before a fix)
#
# Each mutant is a sed expression; one that changes nothing is reported
# and counts as a failure of this tool, so a test.sh edit that moves a
# mutant's target is noticed. Each run takes about 10 seconds.
set -euo pipefail
trap 'echo "[e2e-auth mutants] interrupted"; exit 130' INT
trap 'echo "[e2e-auth mutants] terminated"; exit 143' TERM
cd "$(dirname "$0")/../.."

name="${E2E_AUTH_NAME:-acu-e2e-auth}"
client="${MUTANT_IMAGE:-ubuntu:24.04}"
img="$name:${client/:/-}"
test_sh="${TEST_SH:-e2e/auth/test.sh}"
IFS=$' \t\n' read -r -d '' -a wanted < <(printf '%s\0' "${MUTANTS:-}") || true
if ! docker image inspect "$img" > /dev/null 2>&1; then
    echo "[e2e-auth mutants] no image $img: run E2E_AUTH_IMAGES=$client make e2e-auth first"
    exit 2
fi
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
# The mounted files must be readable inside the container.
chmod 755 "$work"

killed=0
bad=()

# mutant NAME SCENARIO TEST-SED [NGINX-SED]: runs the mutant NAME and
# checks that SCENARIO printed FAIL.
mutant() {
    local mname=$1 scenario=$2 texpr=$3 nexpr=${4:-} w
    if ((${#wanted[@]} > 0)); then
        local hit=0
        for w in "${wanted[@]}"; do
            if [[ $w == "$mname" ]]; then hit=1; fi
        done
        ((hit)) || return 0
    fi
    local t="$work/$mname.test.sh" n="$work/$mname.nginx.conf" out="$work/$mname.out"
    sed -e "$texpr" "$test_sh" > "$t"
    if [[ -n $nexpr ]]; then
        sed -e "$nexpr" e2e/auth/nginx.conf > "$n"
    else
        cp e2e/auth/nginx.conf "$n"
    fi
    if cmp -s "$t" "$test_sh" && cmp -s "$n" e2e/auth/nginx.conf; then
        echo "MUTANT $mname: its sed changed nothing (test.sh moved on?)"
        bad+=("$mname:no-op")
        return 0
    fi
    chmod 644 "$t" "$n"
    docker rm -f "$name-mut-$mname" > /dev/null 2>&1 || true
    docker run --rm --init --name "$name-mut-$mname" -e E2E_IMAGE="mutant-$mname" \
        -v "$t:/usr/local/lib/acu-e2e/test.sh:ro" -v "$n:/etc/acu-e2e/nginx.conf:ro" \
        "$img" > "$out" 2>&1 || true
    if grep -q "^FAIL $scenario: " "$out"; then
        killed=$((killed + 1))
        echo "MUTANT $mname: KILLED, $(grep "^FAIL $scenario: " "$out" | cut -c1-240)"
    else
        bad+=("$mname:survived")
        echo "MUTANT $mname: SURVIVED, $scenario did not fail; the run's results:"
        grep -E '^(PASS|FAIL|NOT-RUN) |\] summary: ' "$out" | sed 's/^/    /' || true
    fi
}
# The safety net: a command that fails outside a check ends its scenario.
mutant safety-false pool-only-cached \
    's|^pool_only_cached() {$|&\n    false|'
mutant safety-mkdir all-no-credentials \
    's|^all_no_credentials() {$|&\n    mkdir /proc/acu-e2e-impossible/dir|'
# ... and inside a helper: client's chmod of a file that is not there.
mutant safety-helper control-pool-only \
    's|chmod 600 "\$c/auth.conf.d/90e2e"|chmod 600 "$c/auth.conf.d/90e2e-missing"|'

# The control: an upstream that wants no credentials at all.
mutant nginx-no-auth control-pool-only \
    's|^USER_NAME=bearer$|USER_NAME=bearer|' '/auth_basic/d'
# has_401 reads apt's 401 line, not any 401.
mutant has401-wrong-text control-pool-only \
    's|401 +Unauthorized|401 +Forbidden|'

# The scenarios' premises.
mutant no-creds-has-creds pool-only-no-credentials \
    's|client n1 proxy "\$SRC_POOL"$|client n1 proxy "$SRC_POOL" "$AUTH_GOOD"|'
mutant wrong-creds-is-right pool-only-wrong-credentials \
    's|client w1 proxy "\$SRC_POOL" "\$AUTH_WRONG"|client w1 proxy "$SRC_POOL" "$AUTH_GOOD"|'
mutant all-none-has-creds all-no-credentials \
    's|client n2 proxy "\$SRC_ALL"$|client n2 proxy "$SRC_ALL" "$AUTH_ALL"|'

# The scenarios' evidence, each expected wrongly.
mutant authorized-expects-hit pool-only-authorized \
    '/^pool_only_authorized() {$/,/^}$/ s|auth_check=allowed outcome=miss status=200 mitm=true|auth_check=allowed outcome=hit status=200 mitm=true|'
mutant authorized-head-no-header pool-only-authorized \
    '/^pool_only_authorized() {$/,/^}$/ s|HEAD "\$DEB_POOL" 200 "Basic \$B64_GOOD")|HEAD "$DEB_POOL" 200 -)|'
mutant cached-expects-miss pool-only-cached \
    's|auth_check=allowed outcome=hit status=200|auth_check=allowed outcome=miss status=200|'
mutant cached-expects-a-get pool-only-cached \
    '/^pool_only_cached() {$/,/^}$/ s|GET "\$DEB_POOL") == 0))|GET "$DEB_POOL") == 1))|'
mutant cached-expects-two-gets pool-only-cached \
    's|((gets == 1))|((gets == 2))|'
mutant no-creds-expects-a-get pool-only-no-credentials \
    '/^pool_only_no_credentials() {$/,/^}$/ s|GET "\$DEB_POOL") == 0))|GET "$DEB_POOL") == 1))|'
mutant wrong-creds-expects-200 pool-only-wrong-credentials \
    's|HEAD "\$DEB_POOL" 401 "Basic \$B64_WRONG")|HEAD "$DEB_POOL" 200 "Basic $B64_WRONG")|'
mutant all-expects-200 all-authorized \
    's|upstream_status=304 mitm=true|upstream_status=200 mitm=true|'
mutant all-nginx-expects-200 all-authorized \
    's|GET "\$INRELEASE" 304 "Basic \$B64_GOOD")|GET "$INRELEASE" 200 "Basic $B64_GOOD")|'
mutant all-none-head-with-header all-no-credentials \
    '/^all_no_credentials() {$/,/^}$/ s|HEAD "\$INRELEASE" 401 -)|HEAD "$INRELEASE" 401 "Basic $B64_GOOD")|'
# nginx_served's regex matches the lines it is meant to (pool-only.test
# served plenty since line 0).
mutant all-none-served-regex all-no-credentials \
    's|\[\[ -z \$(nginx_served "\$NGINX_MARK" all.test) \]\]|[[ -z $(nginx_served 0 pool-only.test) ]]|'
mutant leak-secret secret-not-logged \
    's|^secret_not_logged() {$|&\n    harness_mark "leak=$SECRET"|'
mutant leak-b64 secret-not-logged \
    's|^secret_not_logged() {$|&\n    harness_mark "leak=Basic $B64_GOOD"|'
mutant leak-wrong secret-not-logged \
    's|^secret_not_logged() {$|&\n    harness_mark "leak=$WRONG"|'

# credentials_file (scenarios credentials-only, apt-parity, both-switches,
# credentials-reload). The premise: the cache's own credentials are wrong.
mutant co-wrong-credentials credentials-only \
    '/^credentials_only() {$/,/^}$/ s|restart_daemon credentials "\$AUTH_ALL"|restart_daemon credentials "$AUTH_WRONG_ALL"|'
mutant co-expects-other-header credentials-only \
    '/^credentials_only() {$/,/^}$/ s|GET "\$DEB_ALL" 200 "Basic \$B64_GOOD") == 1))|GET "$DEB_ALL" 200 "Basic $B64_WRONG") == 1))|'
mutant co-expects-a-head credentials-only \
    '/^credentials_only() {$/,/^}$/ s|HEAD) == 0))|HEAD) == 1))|'
mutant co-expects-unauthenticated credentials-only \
    '/^credentials_only() {$/,/^}$/ s|all.test -) == 0))|all.test -) == 1))|'
mutant co-expects-client-header credentials-only \
    '/^credentials_only() {$/,/^}$/ s|"Basic \$B64_WRONG") == 0))|"Basic $B64_WRONG") == 1))|'
mutant parity-expects-wrong-header apt-parity \
    's|\[\[ \$want == "Basic \$B64_GOOD" \]\]|[[ $want == "Basic $B64_WRONG" ]]|'
mutant parity-daemon-differs apt-parity \
    's|\[\[ \$daemon == "\$direct" \]\]|[[ $daemon != "$direct" ]]|'
mutant parity-odd-not-in-file apt-parity \
    's|restart_daemon credentials "\$AUTH_ODD_ALL"|restart_daemon credentials "$AUTH_ALL"|'
mutant both-head-expects-cache-header both-switches \
    's|HEAD "\$DEB_ALL" 200 "Basic \$B64_OTHER") == 1))|HEAD "$DEB_ALL" 200 "Basic $B64_GOOD") == 1))|'
mutant both-get-expects-client-header both-switches \
    '/^both_switches() {$/,/^}$/ s|GET "\$DEB_ALL" 200 "Basic \$B64_GOOD") == 1))|GET "$DEB_ALL" 200 "Basic $B64_OTHER") == 1))|'
mutant both-not-checked both-switches \
    's|restart_daemon both "\$AUTH_ALL"|restart_daemon credentials "$AUTH_ALL"|'
mutant both-refused-has-creds both-switches \
    's|client z2 proxy "\$SRC_ALL"$|client z2 proxy "$SRC_ALL" "$AUTH_OTHER_ALL"|'
mutant reload-never-wrong credentials-reload \
    's|write_credentials "\$AUTH_WRONG_ALL"|write_credentials "$AUTH_ALL"|'
mutant reload-no-wait credentials-reload \
    's|^    sleep 2$|    sleep 0|'
mutant reload-expects-three-events credentials-reload \
    's|upstream_auth_credentials_reloaded)") == 2))|upstream_auth_credentials_reloaded)") == 3))|'
mutant leak-odd secret-not-logged \
    's|^secret_not_logged() {$|&\n    harness_mark "leak=$ODD_PASS"|'
mutant leak-odd-b64 secret-not-logged \
    's|^secret_not_logged() {$|&\n    harness_mark "leak=Basic $B64_ODD"|'
mutant status-expects-no-credentials secret-not-logged \
    's|\.credentials == true and|.credentials == false and|'

# Fix round 1: one mutant per check the credentials scenarios added, each
# scoped to its function and breaking the thing the check looks at (a
# configuration, a fixture, a client's setup), or, where nothing else can
# be broken, inverting the expectation. Each run shows that check failing.
mutant co-check-on credentials-only \
    '/^credentials_only() {$/,/^}$/ { s|restart_daemon credentials "\$AUTH_ALL"|restart_daemon both "$AUTH_ALL"|; s|client k1 proxy "\$SRC_ALL"$|client k1 proxy "$SRC_ALL" "$AUTH_ALL"| }'
mutant co-inrelease-expects-wrong credentials-only \
    '/^credentials_only() {$/,/^}$/ s|GET "\$INRELEASE" 200 "Basic \$B64_GOOD") >= 1))|GET "$INRELEASE" 200 "Basic $B64_WRONG") >= 1))|'
mutant co-k2-update-refused credentials-only \
    '/^credentials_only() {$/,/^}$/ s|update_ok k2|update_401 k2|'
mutant co-k2-install-refused credentials-only \
    '/^credentials_only() {$/,/^}$/ s|install_ok k2|install_401 k2|'
# The second HEAD check only (the first, a line above, is the one co-expects-a-head breaks).
mutant co-second-head-expected credentials-only \
    '/^credentials_only() {$/,/^}$/ { /HEAD) == 0))/ { N; /after the second client/ s/== 0/== 1/ } }'
mutant co-cache-crashed credentials-only \
    's|^credentials_only() {$|&\n    kill -9 "$(daemon_pid)"; sleep 2|'
mutant parity-no-header-file apt-parity \
    '/^apt_parity() {$/,/^}$/ s|\[\[ -s \$S8_HEADER \]\]|[[ ! -s $S8_HEADER ]]|'
mutant parity-direct-differs apt-parity \
    '/^apt_parity() {$/,/^}$/ s|client d1 direct "\$SRC_ALL" "\$AUTH_ALL"|client d1 direct "$SRC_ALL" "$AUTH_OTHER_ALL"|'
mutant parity-odd-direct-differs apt-parity \
    '/^apt_parity() {$/,/^}$/ s|client d2 direct "\$SRC_ALL" "\$AUTH_ODD_ALL"|client d2 direct "$SRC_ALL" "$AUTH_ALL"|'
mutant both-download-expects-miss-wrong both-switches \
    '/^both_switches() {$/,/^}$/ s|auth_check=allowed outcome=miss|auth_check=allowed outcome=hit|'
mutant both-download-has-client-header both-switches \
    '/^both_switches() {$/,/^}$/ s|GET "\$DEB_ALL" 200 "Basic \$B64_OTHER") == 0))|GET "$DEB_ALL" 200 "Basic $B64_OTHER") == 1))|'
mutant both-refused-line-expects-allowed both-switches \
    '/^both_switches() {$/,/^}$/ s|auth_check=denied|auth_check=allowed|'
mutant both-refused-head-has-header both-switches \
    '/^both_switches() {$/,/^}$/ s|HEAD "\$INRELEASE" 401 -)|HEAD "$INRELEASE" 401 "Basic $B64_GOOD")|'
mutant both-check-expects-cache-creds both-switches \
    '/^both_switches() {$/,/^}$/ s|HEAD "Basic \$B64_GOOD") == 0))|HEAD "Basic $B64_GOOD") == 1))|'
mutant both-refused-client-has-lists both-switches \
    '/^both_switches() {$/,/^}$/ s|\[\[ -z \$(find|[[ -n $(find|'
mutant reload-expects-200 credentials-reload \
    '/^credentials_reload() {$/,/^}$/ s|401 "Basic \$B64_WRONG") >= 1))|200 "Basic $B64_WRONG") >= 1))|'
mutant reload-expects-two-events-first credentials-reload \
    '/^credentials_reload() {$/,/^}$/ s|reloaded)") == 1))|reloaded)") == 2))|'
mutant reload-restore-is-wrong credentials-reload \
    '/^credentials_reload() {$/,/^}$/ s|write_credentials "\$AUTH_ALL"$|write_credentials "$AUTH_WRONG_ALL"|'
mutant reload-final-get-expects-wrong credentials-reload \
    '/^credentials_reload() {$/,/^}$/ s|GET "\$DEB_ALL" 200 "Basic \$B64_GOOD") == 1))|GET "$DEB_ALL" 200 "Basic $B64_WRONG") == 1))|'
mutant reload-pid-changes credentials-reload \
    '/^credentials_reload() {$/,/^}$/ s|^    \[\[ \$(daemon_pid) == "\$pid" \]\]|    echo 1 > "$PIDFILE"\n&|'
mutant reload-daemon-dies credentials-reload \
    '/^credentials_reload() {$/,/^}$/ s|^    daemon_alive "\$pid"|    kill -9 "$pid"; sleep 2\n&|'
mutant leak-other secret-not-logged \
    's|^secret_not_logged() {$|&\n    harness_mark "leak=$OTHER_PASS"|'
mutant leak-other-b64 secret-not-logged \
    's|^secret_not_logged() {$|&\n    harness_mark "leak=Basic $B64_OTHER"|'
# The captures of the earlier daemons are searched, and must show a check.
mutant leak-in-capture secret-not-logged \
    's|^secret_not_logged() {$|&\n    echo "x $SECRET" >> "$CAPTURES/injected.txt"|'
mutant capture-has-no-allowed-check secret-not-logged \
    's|result="allowed"|result="nonesuch"|'

# redirect-before-auth. The premises: the second client has no credentials,
# and nginx redirects /moved/ (without the rewrite it answers 404).
mutant redirect-none-has-creds redirect-before-auth \
    's|proxied_get /run/acu-e2e/moved-none.out "\$url")|proxied_get /run/acu-e2e/moved-none.out "$url" "$USER_NAME:$SECRET")|'
mutant redirect-nginx-no-redirect redirect-before-auth \
    's|^USER_NAME=bearer$|USER_NAME=bearer|' '/rewrite \^\/moved/d'
# The evidence, each expected wrongly.
mutant redirect-allowed-expects-hit redirect-before-auth \
    '/^redirect_before_auth() {$/,/^}$/ s|auth_check=allowed outcome=miss status=200|auth_check=allowed outcome=hit status=200|'
mutant redirect-check-moved-no-header redirect-before-auth \
    '/^redirect_before_auth() {$/,/^}$/ s|HEAD "\$moved" 302 "Basic \$B64_GOOD")|HEAD "$moved" 302 -)|'
mutant redirect-refused-expects-a-moved-get redirect-before-auth \
    '/^redirect_before_auth() {$/,/^}$/ s|GET "\$moved") == 0))|GET "$moved") == 1))|'
mutant redirect-check-target-no-header redirect-before-auth \
    '/^redirect_before_auth() {$/,/^}$/ s|HEAD "\$DEB_POOL" 200 "Basic \$B64_GOOD")|HEAD "$DEB_POOL" 200 -)|'
mutant redirect-refused-expects-allowed redirect-before-auth \
    '/^redirect_before_auth() {$/,/^}$/ s|auth_check=denied outcome=auth_denied status=401|auth_check=allowed outcome=hit status=200|'
mutant redirect-refused-moved-has-header redirect-before-auth \
    '/^redirect_before_auth() {$/,/^}$/ s|HEAD "\$moved" 302 -)|HEAD "$moved" 302 "Basic $B64_GOOD")|'
mutant redirect-refused-target-expects-200 redirect-before-auth \
    '/^redirect_before_auth() {$/,/^}$/ s|HEAD "\$DEB_POOL" 401 -)|HEAD "$DEB_POOL" 200 -)|'
mutant redirect-refused-expects-a-get redirect-before-auth \
    '/^redirect_before_auth() {$/,/^}$/ s|GET "\$DEB_POOL") == 0))|GET "$DEB_POOL") == 1))|'

echo
if ((${#bad[@]} > 0)); then
    echo "[e2e-auth mutants] $killed killed; NOT killed: ${bad[*]}"
    exit 1
fi
echo "[e2e-auth mutants] all $killed mutants killed"
