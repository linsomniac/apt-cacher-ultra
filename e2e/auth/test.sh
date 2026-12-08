#!/bin/bash
# e2e/auth in-container test: real apt clients against repositories that
# want credentials, through apt-cacher-ultra's TLS-MITM proxy, with nginx as
# the https upstream, in one container ([[upstream_auth]]: client_auth =
# "upstream", and credentials_file, the cache's own credentials). e2e/auth/run.sh builds the image per client
# image and runs this as its CMD; e2e/auth/README.md says what each
# scenario proves and how it is seen to fail.
#
# Unlike e2e/flat, a failed scenario does not end the run: each prints
# `PASS <name>` or `FAIL <name>: <reason>` (with the daemon's and nginx's
# log tails), and the next one runs. A scenario fails on a failed check
# (fail) and on any other command that fails unexpectedly (errexit is live
# in each scenario's subshell: run_scenario). Only the control comes first
# and gates the rest: if direct apt does not see the fixtures as described,
# every scenario through the daemon is NOT RUN. The exit status is 0 only
# when every check passed.
#
# E2E_IMAGE names the client image in messages.
set -euo pipefail
# A command substitution keeps errexit too, so a helper failing inside
# $(...) fails the assignment that holds it.
shopt -s inherit_errexit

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
# The daemon's pid, written by start_daemon: a scenario may restart the
# daemon (restart_daemon), and its subshell cannot hand a variable back.
PIDFILE=/run/acu-e2e/daemon.pid
# The credentials file of the all.test rule in the credentials_file modes
# (write_config); apt's auth.conf format, as the Ubuntu Pro client writes it.
CRED_FILE=/etc/acu-e2e/all.credentials
# The Authorization value the daemon sent for the .deb in credentials-only,
# written by scenario 8 and read by scenario 9.
S8_HEADER=/run/acu-e2e/credentials-only.header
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
AUTH_WRONG_ALL="machine all.test login $USER_NAME password $WRONG"
# A second valid user, so a scenario can tell the client's header from the
# cache's own; and one whose password holds %, : and + (build-fixtures.sh).
OTHER_USER=other
OTHER_PASS=0ther-pa55
ODD_USER=odd
ODD_PASS='a%41:b+c'
AUTH_OTHER_ALL="machine all.test login $OTHER_USER password $OTHER_PASS"
AUTH_ODD_ALL="machine all.test login $ODD_USER password $ODD_PASS"
# The Authorization values apt sends for them, as nginx logs them.
B64_GOOD=$(printf '%s:%s' "$USER_NAME" "$SECRET" | base64)
B64_WRONG=$(printf '%s:%s' "$USER_NAME" "$WRONG" | base64)
B64_OTHER=$(printf '%s:%s' "$OTHER_USER" "$OTHER_PASS" | base64)
B64_ODD=$(printf '%s:%s' "$ODD_USER" "$ODD_PASS" | base64)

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
BODY_RC=0
LAST_RESULT=""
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

# daemon_pid: the pid start_daemon last wrote, "" before the first start.
daemon_pid() {
    cat "$PIDFILE" 2> /dev/null || true
}

# daemon_alive PID: the process runs (a zombie, which kill -0 accepts, does
# not).
daemon_alive() {
    [[ -n $1 ]] && kill -0 "$1" 2> /dev/null && ! grep -q '^State:[[:space:]]*Z' "/proc/$1/status" 2> /dev/null
}

# show_logs: whether the daemon runs, the daemon log's tail without the
# admin_request lines of the harness's status reads, nginx's access-log
# tail and the last apt output.
show_logs() {
    local pid
    pid=$(daemon_pid)
    if [[ -z $pid ]]; then
        echo "=== daemon: not started"
    elif daemon_alive "$pid"; then
        echo "=== daemon pid $pid: running"
    else
        echo "=== daemon pid $pid: gone"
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

# nginx_served MARK HOST: nginx's access-log lines after line MARK of any
# request on HOST answered 2xx or 3xx.
nginx_served() {
    tail -n +"$(($1 + 1))" "$NGINX_LOG" | grep -E -- "^$(re "$2") \"[A-Z]+ [^\"]*\" [23][0-9][0-9] " || true
}

# nginx_host_lines MARK HOST: nginx's access-log lines after line MARK of
# any request on HOST.
nginx_host_lines() {
    tail -n +"$(($1 + 1))" "$NGINX_LOG" | grep -E -- "^$(re "$2") \"" || true
}

# nginx_method_count MARK HOST METHOD: the requests of METHOD on HOST.
nginx_method_count() {
    tail -n +"$(($1 + 1))" "$NGINX_LOG" | grep -cE -- "^$(re "$2") \"$3 " || true
}

# nginx_header_count MARK HOST AUTH: the requests on HOST that carried the
# Authorization header AUTH ("-" for none).
nginx_header_count() {
    nginx_host_lines "$1" "$2" | grep -cE -- " \"$(re "$3")\" \"[^\"]*\"$" || true
}

# nginx_method_header_count MARK HOST METHOD AUTH: the METHOD requests on
# HOST that carried the Authorization header AUTH ("-" for none).
nginx_method_header_count() {
    nginx_host_lines "$1" "$2" | grep -E -- "^$(re "$2") \"$3 " | grep -cE -- " \"$(re "$4")\" \"[^\"]*\"$" || true
}

# nginx_header MARK HOST PATH: the Authorization value of the one GET of
# PATH on HOST answered 200 after line MARK; fails the scenario when there
# is not exactly one.
nginx_header() {
    local lines
    lines=$(nginx_lines "$1" "$2" GET "$3" 200)
    (($(grep -c . <<< "$lines") == 1)) ||
        fail "want one GET of $2$3 answered 200 in nginx's log, got: $lines"
    sed -E 's/^.* 200 "([^"]*)" "[^"]*"$/\1/' <<< "$lines"
}

# --- processes -------------------------------------------------------------

start_nginx() {
    nginx -c /etc/acu-e2e/nginx.conf
    # Through the system trust store, which holds the fixtures' CA
    # (Dockerfile): the daemon's and the direct clients' trust.
    poll 10 "nginx on :443" "${CURL[@]}" -fsS -o /dev/null https://pool-only.test/dists/acu/InRelease
}

# write_config [ALL-MODE]: the daemon's configuration. pool-only.test always
# has the client check. all.test's rule is, by ALL-MODE: client (the
# default: the client check only), credentials (credentials_file only) or
# both. The credentials modes need CRED_FILE (restart_daemon writes it).
write_config() {
    local mode=${1:-client} all_rule
    case $mode in
        client) all_rule='client_auth = "upstream"' ;;
        credentials) all_rule="credentials_file = \"$CRED_FILE\"" ;;
        both) all_rule="client_auth = \"upstream\"
credentials_file = \"$CRED_FILE\"" ;;
        *) fail "write_config: unknown mode $mode" ;;
    esac
    mkdir -p "$CACHE_DIR"
    # The upstream is on loopback: deny_target_ranges = [] lets the daemon
    # dial it, and each rule's host must pass allowed_host_regex or the
    # daemon refuses to start. Adoption on, with the fixtures' key, as an
    # ESM cache would run: pool-only.test's open dists/ is adopted;
    # all.test's is adopted only in the credentials and both modes (in
    # client mode the cache has no credential of its own). Debug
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
$all_rule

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
    echo "$DAEMON_PID" > "$PIDFILE"
    poll 30 "the daemon's admin listener" "${CURL[@]}" -fs -o /dev/null "$ADMIN/healthz"
    poll 30 "the daemon's proxy listener" bash -c '(echo > /dev/tcp/127.0.0.1/3142) 2> /dev/null'
    poll 30 "the daemon's MITM CA" test -s "$CACHE_DIR/ca/ca.crt"
    install -m 644 "$CACHE_DIR/ca/ca.crt" "$MITM_CA"
}

# CAPTURES: the admin outputs (status JSON, status page, /metrics) of each
# daemon, taken by restart_daemon just before it stops it: the daemon that
# served the client_auth scenarios is gone by the time secret-not-logged
# runs, and what it showed (status, metric labels) must be searched too.
CAPTURES=/run/acu-e2e/captures

# capture_admin PREFIX: writes PREFIX.json, PREFIX.html and PREFIX.metrics.
capture_admin() {
    "${CURL[@]}" -fsS -o "$1.json" "$ADMIN/?format=json" || fail "the status JSON did not answer"
    "${CURL[@]}" -fsS -o "$1.html" "$ADMIN/" || fail "the status page did not answer"
    "${CURL[@]}" -fsS -o "$1.metrics" "$ADMIN/metrics" || fail "/metrics did not answer"
}

# restart_daemon ALL-MODE CRED-LINE: stops the daemon, empties its cache (so
# the next request for a file goes upstream), writes CRED-LINE as CRED_FILE
# (0600) and starts the daemon with write_config ALL-MODE. The scenarios
# that use it each need a cold cache and their own configuration.
restart_daemon() {
    local pid
    pid=$(daemon_pid)
    daemon_alive "$pid" || fail "the daemon (pid $pid) is gone before it was restarted: it crashed"
    mkdir -p "$CAPTURES"
    capture_admin "$CAPTURES/$(date +%s%N)"
    kill "$pid" 2> /dev/null || true
    poll 30 "the daemon $pid to stop" bash -c "! grep -qs '^State:[[:space:]]*[^Z[:space:]]' /proc/$pid/status"
    rm -rf "$CACHE_DIR"
    printf '%s\n' "$2" > "$CRED_FILE"
    chmod 600 "$CRED_FILE"
    write_config "$1"
    start_daemon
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

# has_401 FILE: apt's output has its error line for a 401. apt 2.4.15,
# 2.6.2 and 2.8.4 (the three images) print it alike, direct or proxied:
#   E: Failed to fetch https://all.test/dists/acu/InRelease  401  Unauthorized [IP: 127.0.0.1 3142]
# apt 3.x writes "Error:" for "E:". A bare 401 is not enough: it can be a
# size ("[401 B]", "Fetched 401 B").
has_401() {
    grep -Eq '^(E|Error): Failed to fetch .*[^0-9]401 +Unauthorized' "$1"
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

# run_body COMMAND...: runs COMMAND in a subshell with errexit live, so a
# failed check (fail) or any command that fails unexpectedly ends it; its
# exit status in BODY_RC. Returns 0 itself.
#
# AIDEV-NOTE: run_body, run_scenario and the scenario functions must never
# run on the left of || or &&, or in an if, while or until condition (nor
# under `!`). Bash ignores set -e in everything such a command runs, the
# subshell's own `set -e` included: a failing command inside a scenario
# would then not end it, and the scenario could print PASS after it (Task 9
# review, fix round 1; mutants.sh's safety-* mutants catch it, and setup's
# probe checks the shell). Read BODY_RC or LAST_RESULT instead. Inside a
# scenario, a command that is expected to fail is handled where it runs:
# `|| fail …`, `|| true`, `|| APT_RC=$?` (aptrun).
run_body() {
    set +e
    (
        set -e
        "$@"
    )
    BODY_RC=$?
    set -e
}

# scenario_start FUNCTION: the start of every scenario's subshell, then
# FUNCTION. A failed scenario may leave a package installed (an install
# that should have been refused): the next one starts without it, or its
# apt would answer "already the newest version" and fail or pass on that.
scenario_start() {
    dpkg --purge "$PKG_POOL" "$PKG_ALL" > /dev/null
    "$1"
}

# run_scenario NAME FUNCTION DESCRIPTION: runs FUNCTION through run_body
# and records PASS or FAIL in RESULTS and LAST_RESULT. Marks in the
# daemon's and nginx's logs date the scenario's lines. Returns 0; call it
# bare (run_body's note).
run_scenario() {
    local name=$1 fn=$2 reason
    SCENARIO=$name
    harness_mark "scenario=$name"
    SCENARIO_MARK=$(log_mark)
    NGINX_MARK=$(nginx_mark)
    : > "$REASON_FILE"
    say "=== scenario $name: $3"
    run_body scenario_start "$fn"
    if ((BODY_RC == 0)); then
        LAST_RESULT=PASS
        RESULTS+=("PASS $name")
        echo "PASS $name"
        return 0
    fi
    reason=$(cat "$REASON_FILE")
    if [[ -z $reason ]]; then
        reason="a command failed outside a check (exit status $BODY_RC; logs below)"
        show_logs
    fi
    LAST_RESULT=FAIL
    FAILED=$((FAILED + 1))
    RESULTS+=("FAIL $name")
    echo "FAIL $name: $reason"
}

# safety_probe: what setup runs through run_body to see the safety net
# hold on this image's bash: its first command fails, so the subshell must
# end there, with a non-zero status, and never reach the second.
safety_probe() {
    false
    echo "the safety probe went on after a failed command"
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
    # On its own: this client's install fetched nothing upstream. Then,
    # with pool-only-authorized's download: one GET since the control.
    (($(nginx_count "$NGINX_MARK" pool-only.test GET "$DEB_POOL") == 0)) ||
        fail "nginx logged a GET of $DEB_POOL in this scenario: $(nginx_lines "$NGINX_MARK" pool-only.test GET "$DEB_POOL")"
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
    NGINX_MARK=$(nginx_mark)
    update_ok b1
    install_ok b1 "$PKG_ALL"
    request_line_is all.test "$INRELEASE" auth_check=allowed upstream_status=304 mitm=true
    request_line_is all.test "$DEB_ALL" auth_check=allowed mitm=true
    # Upstream saw the client's header on both: the check, and the cache's
    # conditional download that it answered 304.
    (($(nginx_count "$NGINX_MARK" all.test HEAD "$INRELEASE" 200 "Basic $B64_GOOD") == 1)) ||
        fail "nginx did not log one HEAD (the check) of all.test's $INRELEASE with the client's header"
    (($(nginx_count "$NGINX_MARK" all.test GET "$INRELEASE" 304 "Basic $B64_GOOD") == 1)) ||
        fail "nginx did not log one conditional GET of all.test's $INRELEASE with the client's header, answered 304"
}

# 6. Without credentials apt cannot even update.
all_no_credentials() {
    client n2 proxy "$SRC_ALL"
    update_401 n2
    request_line_is all.test "$INRELEASE" auth_check=denied outcome=auth_denied status=401 mitm=true
    # The refusal was the check's HEAD, without a header; and nothing on
    # all.test was served in the scenario (the cache's own requests carry
    # no credential either, so they cannot succeed).
    (($(nginx_count "$NGINX_MARK" all.test HEAD "$INRELEASE" 401 -) == 1)) ||
        fail "nginx did not log one HEAD (the check) of all.test's $INRELEASE without a header, refused"
    [[ -z $(nginx_served "$NGINX_MARK" all.test) ]] ||
        fail "nginx served all.test requests in this scenario: $(nginx_served "$NGINX_MARK" all.test)"
}

# proxied_get OUT URL [USER:PASSWORD]: one GET of URL through the daemon's
# MITM proxy, trusting its CA only, as the apt clients do. The body goes to
# OUT and the status is printed.
proxied_get() {
    local out=$1 url=$2 user=${3:-}
    local args=(--proxy "$PROXY" --cacert "$MITM_CA" -sS -o "$out" -w '%{http_code}')
    if [[ -n $user ]]; then
        args+=(--user "$user")
    fi
    "${CURL[@]}" "${args[@]}" "$url" || fail "curl could not get $url through the proxy"
}

# 12. A server that redirects before it authenticates. nginx answers
# /moved/pool/... with a 302 to /pool/... for anyone (nginx.conf) and wants
# credentials only at the target. The check follows a redirect that stays on
# the origin, with the client's own header, so a client is judged by the
# target's answer: an authorized client is served, and one without
# credentials is refused, although the redirect answered its check 302 and
# the file is in the cache by then.
redirect_before_auth() {
    local moved="/moved$DEB_POOL" url status sum
    url="https://pool-only.test$moved"
    sum=$(sha256sum "/fixtures/www/pool-only.test$DEB_POOL" | cut -d' ' -f1)
    status=$(proxied_get /run/acu-e2e/moved-good.deb "$url" "$USER_NAME:$SECRET")
    [[ $status == 200 ]] || fail "an authorized client got $status for $moved, want 200"
    [[ $(sha256sum /run/acu-e2e/moved-good.deb | cut -d' ' -f1) == "$sum" ]] ||
        fail "the authorized client did not get the .deb"
    request_line_is pool-only.test "$moved" auth_check=allowed outcome=miss status=200 mitm=true
    (($(nginx_count "$NGINX_MARK" pool-only.test HEAD "$moved" 302 "Basic $B64_GOOD") == 1)) ||
        fail "nginx did not log one HEAD (the check) of $moved with the client's header, answered 302"
    (($(nginx_count "$NGINX_MARK" pool-only.test HEAD "$DEB_POOL" 200 "Basic $B64_GOOD") == 1)) ||
        fail "the check did not follow the redirect: no HEAD of $DEB_POOL with the client's header"
    # The file is cached now. A client without credentials asks for it.
    SCENARIO_MARK=$(log_mark)
    NGINX_MARK=$(nginx_mark)
    status=$(proxied_get /run/acu-e2e/moved-none.out "$url")
    [[ $status == 401 ]] || fail "a client without credentials got $status for the cached $moved, want 401"
    [[ $(sha256sum /run/acu-e2e/moved-none.out | cut -d' ' -f1) != "$sum" ]] ||
        fail "the client without credentials received the .deb"
    request_line_is pool-only.test "$moved" auth_check=denied outcome=auth_denied status=401 mitm=true
    # The premise: nginx answered this client's check 302, without a header.
    (($(nginx_count "$NGINX_MARK" pool-only.test HEAD "$moved" 302 -) == 1)) ||
        fail "nginx did not answer one HEAD of $moved without a header 302"
    # The refusal is the redirect target's.
    (($(nginx_count "$NGINX_MARK" pool-only.test HEAD "$DEB_POOL" 401 -) == 1)) ||
        fail "the check did not follow the redirect: no refused HEAD of $DEB_POOL without a header"
    # No download was made for it (GETs of these two paths only: the cache's
    # background work may GET the open dists/ at any time).
    (($(nginx_count "$NGINX_MARK" pool-only.test GET "$moved") == 0)) ||
        fail "the cache asked for $moved for a refused client: $(nginx_lines "$NGINX_MARK" pool-only.test GET "$moved")"
    (($(nginx_count "$NGINX_MARK" pool-only.test GET "$DEB_POOL") == 0)) ||
        fail "the cache downloaded $DEB_POOL for a refused client: $(nginx_lines "$NGINX_MARK" pool-only.test GET "$DEB_POOL")"
}

# 8. credentials_file alone, on all.test: the cache's own credentials go
# upstream on every request it makes, and no client is checked or asked for
# anything: a client without auth.conf installs, and one with a wrong
# password is not refused (its header is neither forwarded nor checked).
credentials_only() {
    restart_daemon credentials "$AUTH_ALL"
    SCENARIO_MARK=$(log_mark)
    NGINX_MARK=$(nginx_mark)
    client k1 proxy "$SRC_ALL"
    update_ok k1
    install_ok k1 "$PKG_ALL"
    request_line_is all.test "$DEB_ALL" outcome=miss status=200 mitm=true
    [[ -z $(request_lines all.test "$DEB_ALL" | grep -E '(^| )auth_check=[a-z]+( |$)' || true) ]] ||
        fail "the .deb's request line has an auth_check field, but no client is checked here"
    (($(nginx_count "$NGINX_MARK" all.test GET "$DEB_ALL" 200 "Basic $B64_GOOD") == 1)) ||
        fail "nginx did not log one GET of $DEB_ALL with the cache's own credentials"
    (($(nginx_count "$NGINX_MARK" all.test GET "$INRELEASE" 200 "Basic $B64_GOOD") >= 1)) ||
        fail "nginx did not log a GET of all.test's $INRELEASE with the cache's own credentials"
    (($(nginx_method_count "$NGINX_MARK" all.test HEAD) == 0)) ||
        fail "nginx logged a HEAD on all.test, but no check is made here: $(nginx_host_lines "$NGINX_MARK" all.test)"
    (($(nginx_header_count "$NGINX_MARK" all.test -) == 0)) ||
        fail "the cache sent a request without credentials: $(nginx_host_lines "$NGINX_MARK" all.test)"
    nginx_header "$NGINX_MARK" all.test "$DEB_ALL" > "$S8_HEADER"
    # A client with a wrong password is served too, and its header goes
    # nowhere.
    client k2 proxy "$SRC_ALL" "$AUTH_WRONG_ALL"
    update_ok k2
    install_ok k2 "$PKG_ALL"
    (($(nginx_header_count "$NGINX_MARK" all.test "Basic $B64_WRONG") == 0)) ||
        fail "nginx saw the wrong-password client's header: $(nginx_host_lines "$NGINX_MARK" all.test)"
    (($(nginx_method_count "$NGINX_MARK" all.test HEAD) == 0)) ||
        fail "nginx logged a HEAD on all.test after the second client"
}

# 9. The header the cache writes is the one apt writes for the same auth.conf
# line: byte for byte, for the fixtures' password and for one with %, : and +.
apt_parity() {
    local want daemon direct
    [[ -s $S8_HEADER ]] || fail "scenario credentials-only left no header to compare ($S8_HEADER)"
    want=$(cat "$S8_HEADER")
    [[ $want == "Basic $B64_GOOD" ]] || fail "the cache sent '$want' in scenario credentials-only, want 'Basic $B64_GOOD'"
    client d1 direct "$SRC_ALL" "$AUTH_ALL"
    update_ok d1
    install_ok d1 "$PKG_ALL"
    direct=$(nginx_header "$NGINX_MARK" all.test "$DEB_ALL")
    [[ $direct == "$want" ]] || fail "direct apt sent '$direct', the cache sent '$want'"
    # The odd password: a daemon with that credentials file, a cold cache.
    restart_daemon credentials "$AUTH_ODD_ALL"
    NGINX_MARK=$(nginx_mark)
    client p1 proxy "$SRC_ALL"
    update_ok p1
    install_ok p1 "$PKG_ALL"
    daemon=$(nginx_header "$NGINX_MARK" all.test "$DEB_ALL")
    NGINX_MARK=$(nginx_mark)
    client d2 direct "$SRC_ALL" "$AUTH_ODD_ALL"
    update_ok d2
    install_ok d2 "$PKG_ALL"
    direct=$(nginx_header "$NGINX_MARK" all.test "$DEB_ALL")
    [[ $direct == "Basic $B64_ODD" ]] || fail "direct apt sent '$direct' for the odd password, want 'Basic $B64_ODD'"
    [[ $daemon == "$direct" ]] || fail "direct apt sent '$direct', the cache sent '$daemon' (odd password)"
}

# 10. Both switches on all.test: a client is checked with its own header
# (the check never carries the cache's), the download carries the cache's.
both_switches() {
    restart_daemon both "$AUTH_ALL"
    SCENARIO_MARK=$(log_mark)
    NGINX_MARK=$(nginx_mark)
    client z1 proxy "$SRC_ALL" "$AUTH_OTHER_ALL"
    update_ok z1
    install_ok z1 "$PKG_ALL"
    request_line_is all.test "$DEB_ALL" auth_check=allowed outcome=miss status=200 mitm=true
    (($(nginx_count "$NGINX_MARK" all.test HEAD "$DEB_ALL" 200 "Basic $B64_OTHER") == 1)) ||
        fail "nginx did not log one HEAD (the check) of $DEB_ALL with the client's own header"
    (($(nginx_count "$NGINX_MARK" all.test GET "$DEB_ALL" 200 "Basic $B64_GOOD") == 1)) ||
        fail "nginx did not log one GET (the download) of $DEB_ALL with the cache's credentials"
    (($(nginx_count "$NGINX_MARK" all.test GET "$DEB_ALL" 200 "Basic $B64_OTHER") == 0)) ||
        fail "the client's header went on the cache's download"
    # A client without credentials is refused at the check, though the
    # cache could fetch everything with its own.
    SCENARIO_MARK=$(log_mark)
    NGINX_MARK=$(nginx_mark)
    client z2 proxy "$SRC_ALL"
    update_401 z2
    request_line_is all.test "$INRELEASE" auth_check=denied outcome=auth_denied status=401 mitm=true
    (($(nginx_count "$NGINX_MARK" all.test HEAD "$INRELEASE" 401 -) == 1)) ||
        fail "nginx did not log one HEAD (the check) of all.test's $INRELEASE without a header, refused"
    # Only the check sends a HEAD upstream (fetch.Probe); the cache's own
    # background work (adoption, refresh, prefetch) uses GETs, which may
    # carry the cache's credentials at any time. So the HEADs are what
    # belongs to the clients: none of them carried the cache's credentials.
    (($(nginx_method_header_count "$NGINX_MARK" all.test HEAD "Basic $B64_GOOD") == 0)) ||
        fail "a check carried the cache's credentials: $(nginx_host_lines "$NGINX_MARK" all.test)"
    # And the refused client got nothing from the cache.
    [[ -z $(find /clients/z2/lists -name '*InRelease*') ]] ||
        fail "the refused client z2 holds an InRelease: $(find /clients/z2/lists -name '*InRelease*')"
}

# write_credentials LINE: replaces the credentials file and waits out the
# reload check: the daemon looks at the file at most once a second, when a
# request needs the credentials (credentials.go), so 2 s is enough.
write_credentials() {
    printf '%s\n' "$1" > "$CRED_FILE"
    sleep 2
}

# 11. credentials_file is read again when it changes, with no restart: a
# wrong password in the file makes a new download fail, the right one
# restores it.
credentials_reload() {
    local pid
    restart_daemon credentials "$AUTH_ALL"
    pid=$(daemon_pid)
    SCENARIO_MARK=$(log_mark)
    NGINX_MARK=$(nginx_mark)
    client r1 proxy "$SRC_ALL"
    update_ok r1
    write_credentials "$AUTH_WRONG_ALL"
    install_401 r1 "$PKG_ALL"
    (($(nginx_count "$NGINX_MARK" all.test GET "$DEB_ALL" 401 "Basic $B64_WRONG") >= 1)) ||
        fail "nginx did not log the refused GET of $DEB_ALL with the reloaded (wrong) password"
    (($(log_count "$SCENARIO_MARK" "$(kv msg upstream_auth_credentials_reloaded)") == 1)) ||
        fail "want one upstream_auth_credentials_reloaded event after the first change"
    write_credentials "$AUTH_ALL"
    install_ok r1 "$PKG_ALL"
    (($(nginx_count "$NGINX_MARK" all.test GET "$DEB_ALL" 200 "Basic $B64_GOOD") == 1)) ||
        fail "nginx did not log one authorized GET of $DEB_ALL after the file was restored"
    (($(log_count "$SCENARIO_MARK" "$(kv msg upstream_auth_credentials_reloaded)") == 2)) ||
        fail "want two upstream_auth_credentials_reloaded events"
    [[ $(daemon_pid) == "$pid" ]] || fail "the daemon was restarted: pid $pid became $(daemon_pid)"
    daemon_alive "$pid" || fail "the daemon (pid $pid) is gone"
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
    # Not vacuous: the files read hold what this run did, and the captures
    # of the earlier daemons (restart_daemon) show the client checks.
    (($(cat "$CAPTURES"/*.metrics | grep -cE 'acu_upstream_auth_check_total\{[^}]*result="allowed"' || true) > 0)) ||
        fail "no capture of the earlier daemons' /metrics counts an allowed client check"
    jq -e '[.upstream_auth[] | .host] == ["pool-only.test", "all.test"]' "$d/status.json" > /dev/null ||
        fail "the status JSON does not list the two rules: $(jq -c '.upstream_auth' "$d/status.json")"
    (($(log_count 0 "$(kv auth_check allowed)") > 0)) || fail "the daemon log has no auth_check=allowed line"
    jq -e '.upstream_auth[1] | .credentials == true and (.credentials_loaded_at | type) == "string"' "$d/status.json" > /dev/null ||
        fail "the status JSON does not show all.test's credentials as loaded: $(jq -c '.upstream_auth' "$d/status.json")"
    for needle in "$SECRET" "${B64_GOOD%%=*}" "$WRONG" "${B64_WRONG%%=*}" "$OTHER_PASS" "${B64_OTHER%%=*}" "$ODD_PASS" "${B64_ODD%%=*}"; do
        n=$(count_in "$needle" "$DAEMON_LOG" "$d/status.json" "$d/status.html" "$d/metrics.txt" "$CAPTURES"/*)
        ((n == 0)) || fail "'$needle' is in $n line(s) of the daemon's log or admin output: $(grep -F -- "$needle" "$DAEMON_LOG" "$d"/* "$CAPTURES"/* | head -n 5)"
    done
    # The search can find them: nginx logged every header it got, and the
    # clients' auth.conf.d hold the passwords.
    for needle in "${B64_GOOD%%=*}" "${B64_WRONG%%=*}" "${B64_OTHER%%=*}" "${B64_ODD%%=*}"; do
        (($(count_in "$needle" "$NGINX_LOG") > 0)) || fail "count_in does not find $needle in nginx's log"
    done
    (($(count_in "$SECRET" /clients/a1/auth.conf.d/90e2e) > 0)) || fail "count_in does not find the secret in a1's auth.conf.d"
    (($(count_in "$WRONG" /clients/w1/auth.conf.d/90e2e) > 0)) || fail "count_in does not find the wrong password in w1's auth.conf.d"
    (($(count_in "$ODD_PASS" /clients/d2/auth.conf.d/90e2e) > 0)) || fail "count_in does not find the odd password in d2's auth.conf.d"
    (($(count_in "$SECRET" "$CRED_FILE") > 0)) || fail "count_in does not find the secret in the credentials file"
    say "no credential in $(wc -l < "$DAEMON_LOG") daemon log lines or the admin output"
}

# daemon-health: the daemon ran every scenario without a crash or a panic.
daemon_health() {
    daemon_alive "$(daemon_pid)" || fail "the daemon is not running"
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
    # Nor is the safety net: a failed command ends a scenario's subshell.
    run_body safety_probe
    ((BODY_RC != 0)) || { say "a failed command did not end run_body's subshell (run_body's note)"; exit 1; }
    start_nginx
}

# AIDEV-NOTE: every run_scenario call is bare (run_body's note); the
# control's verdict is read from LAST_RESULT.
setup
control_ok=1
run_scenario control-pool-only control_pool_only "direct apt: pool/ wants credentials, dists/ does not"
[[ $LAST_RESULT == PASS ]] || control_ok=0
run_scenario control-all control_all "direct apt: everything wants credentials"
[[ $LAST_RESULT == PASS ]] || control_ok=0
NGINX_BASE=$(nginx_mark)
scenarios=(
    "pool-only-authorized pool_only_authorized an authorized client installs through the proxy"
    "pool-only-cached pool_only_cached a second authorized client is served from the cache"
    "pool-only-no-credentials pool_only_no_credentials no auth.conf: update works, install gets 401"
    "pool-only-wrong-credentials pool_only_wrong_credentials a wrong password: install gets 401"
    "all-authorized all_authorized everything wants credentials: two runs, the second InRelease 304"
    "all-no-credentials all_no_credentials everything wants credentials: update gets 401"
    "redirect-before-auth redirect_before_auth a redirect issued before authentication does not pass the check"
    "credentials-only credentials_only credentials_file alone: a client without auth.conf installs"
    "apt-parity apt_parity the cache's Authorization header is byte-identical to apt's"
    "both-switches both_switches client check and the cache's credentials together"
    "credentials-reload credentials_reload a changed credentials file is used with no restart"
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
        run_scenario "$name" "$fn" "$desc"
    else
        not_run "$name"
    fi
done
summary
