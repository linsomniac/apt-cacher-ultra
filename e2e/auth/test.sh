#!/bin/bash
# e2e/auth in-container test: real apt clients against repositories that
# want credentials, through apt-cacher-ultra's TLS-MITM proxy, with nginx as
# the https upstream, in one container ([[upstream_auth]], phase 1:
# client_auth = "upstream"). e2e/auth/run.sh builds the image per client
# image and runs this as its CMD; e2e/auth/README.md says what each
# scenario proves and how it is seen to fail.
#
# Unlike e2e/flat, a failed scenario does not end the run: each prints
# `PASS <name>` or `FAIL <name>: <reason>` (with the daemon's and nginx's
# log tails), and the next one runs. Only the control comes first and
# gates the rest: if direct apt does not see the fixtures as described,
# every scenario through the daemon is NOT RUN. The exit status is 0 only
# when every check passed.
#
# E2E_IMAGE names the client image in messages.
set -euo pipefail

E2E_IMAGE="${E2E_IMAGE:-unknown image}"
DAEMON_LOG=/var/log/acu-e2e/daemon.log
NGINX_LOG=/var/log/acu-e2e/nginx-access.log
CONFIG=/etc/acu-e2e/config.toml
KEY=/etc/acu-e2e/keys/acu-e2e.gpg
CACHE_DIR=/var/cache/acu-e2e
# The daemon's generated MITM CA, copied where apt's https method (which
# runs as _apt) can read it. Proxied clients trust it alone
# (Acquire::https::CAInfo), so a request that bypassed the daemon would
# fail apt's certificate check instead of reaching nginx.
MITM_CA=/etc/acu-e2e/mitm-ca.crt
PROXY=http://127.0.0.1:3142
ADMIN=http://127.0.0.1:6789
REASON_FILE=/run/acu-e2e/reason
# Every curl has a time limit: a hung endpoint cannot stall the run.
CURL=(curl --max-time 10)

# The credentials. build-fixtures.sh writes nginx's htpasswd for
# bearer:s3cret; WRONG is a password nginx refuses, unique enough that a
# grep for it finds nothing by chance.
USER_NAME=bearer
SECRET=s3cret
WRONG=wr0ng-pa55word
AUTH_GOOD="machine pool-only.test login $USER_NAME password $SECRET"
AUTH_WRONG="machine pool-only.test login $USER_NAME password $WRONG"
AUTH_ALL="machine all.test login $USER_NAME password $SECRET"
# The Authorization values apt sends for them, as nginx logs them.
B64_GOOD=$(printf '%s:%s' "$USER_NAME" "$SECRET" | base64)
B64_WRONG=$(printf '%s:%s' "$USER_NAME" "$WRONG" | base64)

# The repositories (build-fixtures.sh) and their one package each.
SRC_POOL="deb [signed-by=$KEY] https://pool-only.test/ acu main"
SRC_ALL="deb [signed-by=$KEY] https://all.test/ acu main"
PKG_POOL=acu-pool-only
PKG_ALL=acu-all
DEB_POOL=/pool/main/a/acu-pool-only/acu-pool-only_1.0_amd64.deb
DEB_ALL=/pool/main/a/acu-all/acu-all_1.0_amd64.deb
INRELEASE=/dists/acu/InRelease

SCENARIO=setup
SCENARIO_MARK=0
NGINX_MARK=0
# nginx's access-log line count after the control: the daemon's requests
# start there (pool-only-cached counts the .deb's GETs from it).
NGINX_BASE=0
DAEMON_PID=""
APT_RUNS=0
APT_LOG=""
APT_RC=0
RESULTS=()
FAILED=0
NOT_RUN=0

say() {
    printf '[e2e-auth %s %4ds] %s\n' "$E2E_IMAGE" "$SECONDS" "$*"
}

# fail REASON: ends the running scenario (each runs in a subshell, see
# run_scenario) with REASON, after the logs a reader needs.
fail() {
    printf '%s\n' "$*" > "$REASON_FILE"
    say "FAIL in scenario '$SCENARIO': $*"
    show_logs
    exit 1
}

# show_logs: whether the daemon runs, the daemon log's tail without the
# admin_request lines of the harness's status reads, nginx's access-log
# tail and the last apt output.
show_logs() {
    if [[ -z $DAEMON_PID ]]; then
        echo "=== daemon: not started"
    elif kill -0 "$DAEMON_PID" 2> /dev/null; then
        echo "=== daemon pid $DAEMON_PID: running"
    else
        echo "=== daemon pid $DAEMON_PID: gone"
    fi
    echo "=== daemon log tail ($DAEMON_LOG; admin_request lines left out)"
    grep -v ' msg=admin_request ' "$DAEMON_LOG" 2> /dev/null | tail -n 60 || true
    echo "=== nginx access log tail ($NGINX_LOG)"
    tail -n 30 "$NGINX_LOG" 2> /dev/null || true
    if [[ -n $APT_LOG && -f $APT_LOG ]]; then
        echo "=== the last apt output ($APT_LOG, exit status $APT_RC)"
        sed 's/^/    | /' "$APT_LOG"
    fi
}

# poll_quietly SECONDS COMMAND...: runs COMMAND once a second until it
# succeeds; returns 1 after SECONDS.
poll_quietly() {
    local limit=$1 start=$SECONDS
    shift
    until "$@"; do
        ((SECONDS - start < limit)) || return 1
        sleep 1
    done
}

poll() {
    local limit=$1 what=$2
    shift 2
    poll_quietly "$limit" "$@" || fail "timed out after ${limit}s waiting for $what"
}

# harness_mark FIELDS: a harness line in the daemon's log, with the time.
harness_mark() {
    echo "level=INFO msg=e2e_harness $* unixtime=$(date +%s)" >> "$DAEMON_LOG"
}

log_mark() {
    wc -l < "$DAEMON_LOG" 2> /dev/null || echo 0
}

nginx_mark() {
    wc -l < "$NGINX_LOG" 2> /dev/null || echo 0
}

# re TEXT: TEXT as an extended regex that matches it literally.
re() {
    printf '%s' "$1" | sed -e 's/[][\.*^$+?(){}|]/\\&/g'
}

# kv KEY VALUE: the regex of one key=value field of a text log line.
kv() {
    printf '(^| )%s=%s( |$)' "$1" "$(re "$2")"
}

# log_lines MARK REGEX...: the daemon log's lines after line MARK that
# match every REGEX.
log_lines() {
    local out r
    out="$(tail -n +"$(($1 + 1))" "$DAEMON_LOG")"
    shift
    for r in "$@"; do
        out="$(grep -E -- "$r" <<< "$out" || true)"
    done
    [[ -n $out ]] && printf '%s\n' "$out"
    return 0
}

log_count() {
    log_lines "$@" | grep -c . || true
}

# request_lines HOST PATH: the scenario's request lines for HOST's PATH.
request_lines() {
    log_lines "$SCENARIO_MARK" "$(kv msg request)" "$(kv canonical_host "$1")" "$(kv path "$2")"
}

# request_line_is HOST PATH KEY=VALUE...: the scenario has exactly one
# request line for HOST's PATH, and it has every field given. The line is
# written when the response is done, which apt may see a moment earlier:
# 5 s is generous.
request_line_is() {
    local host=$1 path=$2 line f
    shift 2
    poll_quietly 5 request_line_logged "$host" "$path" ||
        fail "no request line for $host$path in the scenario"
    line=$(request_lines "$host" "$path")
    (($(grep -c . <<< "$line") == 1)) ||
        fail "want one request line for $host$path in the scenario, got: $line"
    for f in "$@"; do
        grep -Eq -- "$(kv "${f%%=*}" "${f#*=}")" <<< "$line" ||
            fail "the request line for $host$path lacks $f: $line"
    done
    say "daemon: $(sed -E 's/ client_addr=[^ ]+//' <<< "$line")"
}

request_line_logged() {
    [[ -n $(request_lines "$1" "$2") ]]
}

# nginx_lines MARK HOST METHOD PATH [STATUS [AUTH]]: nginx's access-log
# lines after line MARK for METHOD PATH on HOST, with STATUS and the
# Authorization header AUTH ("-" for none) when given. The log format is
# nginx.conf's: $host "$request" $status "$http_authorization" "$http_user_agent".
nginx_lines() {
    local mark=$1 host=$2 method=$3 path=$4 status=${5:-[0-9]+} auth=${6:-}
    local r
    r="^$(re "$host") \"$method $(re "$path") HTTP/1\\.1\" $status "
    [[ -n $auth ]] && r+="\"$(re "$auth")\""
    tail -n +"$((mark + 1))" "$NGINX_LOG" | grep -E -- "$r" || true
}

nginx_count() {
    nginx_lines "$@" | grep -c . || true
}

# --- processes -------------------------------------------------------------

start_nginx() {
    nginx -c /etc/acu-e2e/nginx.conf
    # Through the system trust store, which holds the fixtures' CA
    # (Dockerfile): the daemon's and the direct clients' trust.
    poll 10 "nginx on :443" "${CURL[@]}" -fsS -o /dev/null https://pool-only.test/dists/acu/InRelease
}

write_config() {
    mkdir -p "$CACHE_DIR"
    # The upstream is on loopback: deny_target_ranges = [] lets the daemon
    # dial it, and each rule's host must pass allowed_host_regex or the
    # daemon refuses to start. Adoption on, with the fixtures' key, as an
    # ESM cache would run: pool-only.test's open dists/ is adopted,
    # all.test's never is (the cache has no credential of its own). Debug
    # level, so secret-not-logged reads every line the daemon writes.
    cat > "$CONFIG" << EOF
[cache]
dir = "$CACHE_DIR"
listen = "127.0.0.1:3142"

[upstream]
allowed_host_regex = ['^(pool-only|all)\.test\$']
deny_target_ranges = []

[adoption]
enabled = true
keyring_dirs = ["/etc/acu-e2e/keys"]

[tls_mitm]
enabled = true

[[upstream_auth]]
host = "pool-only.test"
client_auth = "upstream"

[[upstream_auth]]
host = "all.test"
client_auth = "upstream"

[log]
level = "debug"
format = "text"
EOF
}

# start_daemon: starts the daemon, waits for both listeners and its MITM
# CA, and copies the CA where apt can read it. 30 s is generous: both
# listeners open within a second or two.
start_daemon() {
    say "starting the daemon"
    /usr/local/bin/apt-cacher-ultra -config "$CONFIG" >> "$DAEMON_LOG" 2>&1 &
    DAEMON_PID=$!
    poll 30 "the daemon's admin listener" "${CURL[@]}" -fs -o /dev/null "$ADMIN/healthz"
    poll 30 "the daemon's proxy listener" bash -c '(echo > /dev/tcp/127.0.0.1/3142) 2> /dev/null'
    poll 30 "the daemon's MITM CA" test -s "$CACHE_DIR/ca/ca.crt"
    install -m 644 "$CACHE_DIR/ca/ca.crt" "$MITM_CA"
}

# --- apt clients -----------------------------------------------------------

# client NAME MODE SOURCE-LINE [AUTH-LINE]: a fresh apt client, its own
# sources, lists, archives and auth.conf.d under /clients/NAME (dpkg's
# database is shared, so installs purge what they install). MODE is proxy
# (through the daemon's MITM proxy, trusting its CA only) or direct (no
# proxy, the system trust store, which holds the fixtures' CA). AUTH-LINE,
# when given, is the client's auth.conf.d entry, root-owned and 0600 as
# Ubuntu Pro writes its own; apt opens it before dropping privileges.
client() {
    local name=$1 mode=$2 src=$3 auth=${4:-} c=/clients/$1
    rm -rf "$c"
    mkdir -p "$c/lists/partial" "$c/cache/archives/partial" "$c/sources.list.d" "$c/auth.conf.d"
    printf '%s\n' "$src" > "$c/sources.list"
    if [[ -n $auth ]]; then
        printf '%s\n' "$auth" > "$c/auth.conf.d/90e2e"
        chmod 600 "$c/auth.conf.d/90e2e"
    fi
    {
        echo "Dir::Etc::SourceList \"$c/sources.list\";"
        echo "Dir::Etc::SourceParts \"$c/sources.list.d\";"
        echo "Dir::Etc::netrc \"$c/auth.conf\";"
        echo "Dir::Etc::netrcparts \"$c/auth.conf.d\";"
        echo "Dir::State::Lists \"$c/lists\";"
        echo "Dir::Cache \"$c/cache\";"
        case $mode in
            proxy)
                echo "Acquire::https::Proxy \"$PROXY\";"
                echo "Acquire::https::CAInfo \"$MITM_CA\";"
                ;;
            direct)
                echo 'Acquire::https::Proxy "DIRECT";'
                ;;
            *)
                fail "client $name: unknown mode $mode"
                ;;
        esac
    } > "$c/apt.conf"
}

# aptrun NAME WHAT COMMAND...: COMMAND under client NAME's configuration;
# its output in APT_LOG, its exit status in APT_RC.
aptrun() {
    local name=$1 what=$2
    shift 2
    APT_RUNS=$((APT_RUNS + 1))
    APT_LOG=/clients/$name/$what.$APT_RUNS.log
    APT_RC=0
    APT_CONFIG=/clients/$name/apt.conf "$@" > "$APT_LOG" 2>&1 || APT_RC=$?
}

# apt_error_lines FILE: apt's error and warning lines (E:, Err:, W: on apt
# 2.x; Error:, Warning: on 3.x).
apt_error_lines() {
    grep -E '^(E|Err|W|Error|Warning):' "$1" || true
}

# has_401 FILE: apt's output reports a 401.
has_401() {
    grep -Eq '(^|[^0-9])401([^0-9]|$)' "$1"
}

# update_ok NAME: apt-get update succeeds, without an error or warning.
update_ok() {
    aptrun "$1" update apt-get update
    ((APT_RC == 0)) || fail "apt-get update on client $1 exited $APT_RC"
    [[ -z $(apt_error_lines "$APT_LOG") ]] ||
        fail "apt-get update on client $1 printed errors: $(apt_error_lines "$APT_LOG")"
}

# update_401 NAME: apt-get update fails, and its output reports a 401.
update_401() {
    aptrun "$1" update apt-get update
    ((APT_RC != 0)) || fail "apt-get update on client $1 succeeded, want it to fail with 401"
    has_401 "$APT_LOG" || fail "apt-get update on client $1 failed without a 401 in its output"
}

# install_ok NAME PACKAGE: installs PACKAGE 1.0 on client NAME, checks the
# installed file, then purges it.
install_ok() {
    local name=$1 pkg=$2
    aptrun "$name" install apt-get install -y --no-install-recommends "$pkg"
    ((APT_RC == 0)) || fail "apt-get install $pkg on client $name exited $APT_RC"
    [[ -z $(apt_error_lines "$APT_LOG") ]] ||
        fail "apt-get install $pkg on client $name printed errors: $(apt_error_lines "$APT_LOG")"
    [[ $(cat "/usr/share/acu-e2e/$pkg" 2> /dev/null) == "$pkg 1.0" ]] ||
        fail "client $name installed '$(cat "/usr/share/acu-e2e/$pkg" 2> /dev/null)', want '$pkg 1.0'"
    dpkg --purge "$pkg" > /dev/null
}

# install_401 NAME PACKAGE: apt-get install fails, its output reports a
# 401, and nothing was installed.
install_401() {
    local name=$1 pkg=$2
    aptrun "$name" install apt-get install -y --no-install-recommends "$pkg"
    ((APT_RC != 0)) || fail "apt-get install $pkg on client $name succeeded, want it to fail with 401"
    has_401 "$APT_LOG" || fail "apt-get install $pkg on client $name failed without a 401 in its output"
    [[ ! -e /usr/share/acu-e2e/$pkg ]] || fail "client $name installed $pkg after all"
}

# --- scenarios -------------------------------------------------------------

# run_scenario NAME FUNCTION DESCRIPTION: runs FUNCTION in a subshell under
# set -e, so a failed check (fail) or an unexpected command failure ends
# that scenario only, and records PASS or FAIL. Marks in the daemon's and
# nginx's logs date the scenario's lines.
run_scenario() {
    local name=$1 fn=$2 rc reason
    SCENARIO=$name
    harness_mark "scenario=$name"
    SCENARIO_MARK=$(log_mark)
    NGINX_MARK=$(nginx_mark)
    : > "$REASON_FILE"
    # A failed scenario may leave a package installed (an install that
    # should have been refused): the next one starts without it, or its
    # apt would answer "already the newest version" and fail or pass on that.
    dpkg --purge "$PKG_POOL" "$PKG_ALL" > /dev/null 2>&1
    say "=== scenario $name: $3"
    set +e
    (
        set -e
        "$fn"
    )
    rc=$?
    set -e
    if ((rc == 0)); then
        RESULTS+=("PASS $name")
        echo "PASS $name"
        return 0
    fi
    reason=$(cat "$REASON_FILE")
    if [[ -z $reason ]]; then
        reason="unexpected exit $rc outside a check (logs below)"
        show_logs
    fi
    FAILED=$((FAILED + 1))
    RESULTS+=("FAIL $name")
    echo "FAIL $name: $reason"
    return 1
}

not_run() {
    NOT_RUN=$((NOT_RUN + 1))
    RESULTS+=("NOT-RUN $1")
    echo "NOT-RUN $1: the control failed"
}

# The control: direct apt (no proxy, no daemon) sees the fixtures as
# README.md describes them. Without it a scenario through the daemon could
# pass for the wrong reason (an upstream that wants no credentials, an apt
# that sends none).
#
# AIDEV-NOTE: the control gates everything (a failed control leaves every
# other scenario NOT-RUN, which fails the image), and NGINX_BASE is taken
# after it, so pool-only-cached's "exactly one GET" counts the daemon's
# GETs only. A scenario added before the controls, or a direct-apt run
# added after NGINX_BASE, breaks that count. A scenario showing the daemon
# doing the wrong thing is a finding to report, never something to make
# the harness work around.
control_pool_only() {
    client c-good direct "$SRC_POOL" "$AUTH_GOOD"
    update_ok c-good
    install_ok c-good "$PKG_POOL"
    # apt sent the credentials itself, on the .deb only nginx guards.
    (($(nginx_count "$NGINX_MARK" pool-only.test GET "$DEB_POOL" 200 "Basic $B64_GOOD") == 1)) ||
        fail "nginx did not log one authorized GET of $DEB_POOL from direct apt"
    client c-none direct "$SRC_POOL"
    update_ok c-none
    install_401 c-none "$PKG_POOL"
    client c-wrong direct "$SRC_POOL" "$AUTH_WRONG"
    update_ok c-wrong
    install_401 c-wrong "$PKG_POOL"
    (($(nginx_count "$NGINX_MARK" pool-only.test GET "$DEB_POOL" 401 "Basic $B64_WRONG") >= 1)) ||
        fail "nginx did not log the wrong password's refused GET of $DEB_POOL"
}

control_all() {
    client c-all direct "$SRC_ALL" "$AUTH_ALL"
    update_ok c-all
    install_ok c-all "$PKG_ALL"
    client c-all-none direct "$SRC_ALL"
    update_401 c-all-none
    (($(nginx_count "$NGINX_MARK" all.test GET "$INRELEASE" 401 -) >= 1)) ||
        fail "nginx did not log a refused GET of all.test's $INRELEASE without credentials"
}

# 1. An authorized client installs through the MITM proxy; the cache asked
# upstream with the client's own header, then downloaded with it.
pool_only_authorized() {
    client a1 proxy "$SRC_POOL" "$AUTH_GOOD"
    update_ok a1
    install_ok a1 "$PKG_POOL"
    request_line_is pool-only.test "$DEB_POOL" auth_check=allowed outcome=miss status=200 mitm=true
    (($(nginx_count "$NGINX_MARK" pool-only.test HEAD "$DEB_POOL" 200 "Basic $B64_GOOD") == 1)) ||
        fail "nginx did not log one HEAD (the check) of $DEB_POOL with the client's header"
    (($(nginx_count "$NGINX_MARK" pool-only.test GET "$DEB_POOL" 200 "Basic $B64_GOOD") == 1)) ||
        fail "nginx did not log one GET (the download) of $DEB_POOL with the client's header"
}

# 2. A second authorized client is served from the cache, after its own
# check.
pool_only_cached() {
    client a2 proxy "$SRC_POOL" "$AUTH_GOOD"
    update_ok a2
    install_ok a2 "$PKG_POOL"
    request_line_is pool-only.test "$DEB_POOL" auth_check=allowed outcome=hit status=200 mitm=true
    (($(nginx_count "$NGINX_MARK" pool-only.test HEAD "$DEB_POOL" 200 "Basic $B64_GOOD") == 1)) ||
        fail "nginx did not log this client's check (one HEAD of $DEB_POOL with its header)"
    local gets
    gets=$(nginx_count "$NGINX_BASE" pool-only.test GET "$DEB_POOL")
    ((gets == 1)) ||
        fail "nginx logged $gets GETs of $DEB_POOL from the daemon, want exactly 1: $(nginx_lines "$NGINX_BASE" pool-only.test GET "$DEB_POOL")"
}

# 3. Without credentials: dists/ is open, the cached .deb is not served.
pool_only_no_credentials() {
    client n1 proxy "$SRC_POOL"
    update_ok n1
    install_401 n1 "$PKG_POOL"
    request_line_is pool-only.test "$DEB_POOL" auth_check=denied outcome=auth_denied status=401 mitm=true
    (($(nginx_count "$NGINX_MARK" pool-only.test HEAD "$DEB_POOL" 401 -) == 1)) ||
        fail "nginx did not log one HEAD of $DEB_POOL without a header, refused"
    (($(nginx_count "$NGINX_MARK" pool-only.test GET "$DEB_POOL") == 0)) ||
        fail "nginx logged a GET of $DEB_POOL for a client upstream refused"
}

# 4. A wrong password is refused, though the .deb is cached.
pool_only_wrong_credentials() {
    client w1 proxy "$SRC_POOL" "$AUTH_WRONG"
    update_ok w1
    install_401 w1 "$PKG_POOL"
    request_line_is pool-only.test "$DEB_POOL" auth_check=denied outcome=auth_denied status=401 mitm=true
    (($(nginx_count "$NGINX_MARK" pool-only.test HEAD "$DEB_POOL" 401 "Basic $B64_WRONG") == 1)) ||
        fail "nginx did not log one HEAD of $DEB_POOL with the wrong password, refused"
}

# 5. Everything wants credentials and the cache has none of its own: two
# runs of one client succeed; the second run's InRelease is a conditional
# download with the client's header that upstream answers 304.
all_authorized() {
    client b1 proxy "$SRC_ALL" "$AUTH_ALL"
    update_ok b1
    install_ok b1 "$PKG_ALL"
    aptrun b1 clean apt-get clean
    ((APT_RC == 0)) || fail "apt-get clean on client b1 exited $APT_RC"
    SCENARIO_MARK=$(log_mark)
    update_ok b1
    install_ok b1 "$PKG_ALL"
    request_line_is all.test "$INRELEASE" auth_check=allowed upstream_status=304 mitm=true
    request_line_is all.test "$DEB_ALL" auth_check=allowed mitm=true
}

# 6. Without credentials apt cannot even update.
all_no_credentials() {
    client n2 proxy "$SRC_ALL"
    update_401 n2
    request_line_is all.test "$INRELEASE" auth_check=denied outcome=auth_denied status=401 mitm=true
}

# count_in NEEDLE FILE...: how many lines of FILEs hold NEEDLE, literally.
count_in() {
    local needle=$1
    shift
    cat "$@" | grep -cF -- "$needle" || true
}

# 7. No credential in anything the daemon wrote or serves: its whole log
# (debug level) and the admin listener's status JSON, status page and
# metrics. The base64 needles drop their padding, so a value logged
# without it is found too.
secret_not_logged() {
    local d=/run/acu-e2e/admin needle n
    mkdir -p "$d"
    "${CURL[@]}" -fsS -o "$d/status.json" "$ADMIN/?format=json" || fail "the status JSON did not answer"
    "${CURL[@]}" -fsS -o "$d/status.html" "$ADMIN/" || fail "the status page did not answer"
    "${CURL[@]}" -fsS -o "$d/metrics.txt" "$ADMIN/metrics" || fail "/metrics did not answer"
    # Not vacuous: the files read hold what this run did.
    jq -e '[.upstream_auth[] | .host] == ["pool-only.test", "all.test"]' "$d/status.json" > /dev/null ||
        fail "the status JSON does not list the two rules: $(jq -c '.upstream_auth' "$d/status.json")"
    (($(log_count 0 "$(kv auth_check allowed)") > 0)) || fail "the daemon log has no auth_check=allowed line"
    for needle in "$SECRET" "${B64_GOOD%%=*}" "$WRONG" "${B64_WRONG%%=*}"; do
        n=$(count_in "$needle" "$DAEMON_LOG" "$d/status.json" "$d/status.html" "$d/metrics.txt")
        ((n == 0)) || fail "'$needle' is in $n line(s) of the daemon's log or admin output: $(grep -F -- "$needle" "$DAEMON_LOG" "$d"/* | head -n 5)"
    done
    # The search can find them: nginx logged every header it got, and the
    # clients' auth.conf.d hold the passwords.
    for needle in "${B64_GOOD%%=*}" "${B64_WRONG%%=*}"; do
        (($(count_in "$needle" "$NGINX_LOG") > 0)) || fail "count_in does not find $needle in nginx's log"
    done
    (($(count_in "$SECRET" /clients/a1/auth.conf.d/90e2e) > 0)) || fail "count_in does not find the secret in a1's auth.conf.d"
    (($(count_in "$WRONG" /clients/w1/auth.conf.d/90e2e) > 0)) || fail "count_in does not find the wrong password in w1's auth.conf.d"
    say "no credential in $(wc -l < "$DAEMON_LOG") daemon log lines or the admin output"
}

# daemon-health: the daemon ran every scenario without a crash or a panic.
daemon_health() {
    kill -0 "$DAEMON_PID" 2> /dev/null || fail "the daemon is not running"
    "${CURL[@]}" -fsS -o /dev/null "$ADMIN/healthz" || fail "the daemon does not answer its healthz"
    local bad
    bad=$(log_lines 0 '(^| )msg=("[^"]*panic|[a-z_]*panicked( |$))|^(panic|fatal error): ')
    [[ -z $bad ]] || fail "panics in the daemon log: $bad"
}

summary() {
    local verdict=PASS
    ((FAILED == 0 && NOT_RUN == 0)) || verdict=FAIL
    say "summary: $verdict ($((${#RESULTS[@]} - FAILED - NOT_RUN)) passed, $FAILED failed, $NOT_RUN not run): ${RESULTS[*]}"
    [[ $verdict == PASS ]]
}

# Ctrl-C on docker run, or docker stop: end the run (bash as PID 1 would
# ignore these signals without a handler).
trap 'say "interrupted by a signal"; exit 130' INT TERM

setup() {
    say "apt $(apt-get --version | head -n 1 | cut -d' ' -f2)"
    echo '127.0.0.1 pool-only.test all.test' >> /etc/hosts
    mkdir -p /run/acu-e2e /var/log/acu-e2e /etc/acu-e2e/keys /clients
    : > "$DAEMON_LOG"
    cp /fixtures/keys/acu-e2e.gpg "$KEY"
    # The waits are not vacuous: a condition that never holds times out.
    ! poll_quietly 0 false || { say "poll_quietly returned success for a condition that never held"; exit 1; }
    start_nginx
}

setup
control_ok=1
run_scenario control-pool-only control_pool_only "direct apt: pool/ wants credentials, dists/ does not" || control_ok=0
run_scenario control-all control_all "direct apt: everything wants credentials" || control_ok=0
NGINX_BASE=$(nginx_mark)
scenarios=(
    "pool-only-authorized pool_only_authorized an authorized client installs through the proxy"
    "pool-only-cached pool_only_cached a second authorized client is served from the cache"
    "pool-only-no-credentials pool_only_no_credentials no auth.conf: update works, install gets 401"
    "pool-only-wrong-credentials pool_only_wrong_credentials a wrong password: install gets 401"
    "all-authorized all_authorized everything wants credentials: two runs, the second InRelease 304"
    "all-no-credentials all_no_credentials everything wants credentials: update gets 401"
    "secret-not-logged secret_not_logged no credential in the daemon's log or admin output"
    "daemon-health daemon_health the daemon ran everything without a crash or panic"
)
if ((control_ok)); then
    write_config
    start_daemon
fi
for s in "${scenarios[@]}"; do
    read -r name fn desc <<< "$s"
    if ((control_ok)); then
        run_scenario "$name" "$fn" "$desc" || true
    else
        not_run "$name"
    fi
done
summary
