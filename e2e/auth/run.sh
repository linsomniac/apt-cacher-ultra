#!/usr/bin/env bash
# e2e/auth driver ([[upstream_auth]], e2e/auth/README.md). For each client
# image in E2E_AUTH_IMAGES, builds e2e/auth/Dockerfile on it and runs the
# test container (nginx over https, the daemon and apt clients in one
# container).
#
#   E2E_AUTH_IMAGES  client images, whitespace-separated (default:
#                    ubuntu:24.04 debian:12 ubuntu:22.04)
#   E2E_AUTH_NAME    image and container name prefix (default acu-e2e-auth)
#
#   make e2e-auth
#   E2E_AUTH_IMAGES=ubuntu:24.04 bash e2e/auth/run.sh
#
# Each image is independent: one failing does not stop the others. The
# exit status is non-zero iff any image failed, which an image does when
# any of its scenarios failed or did not run. The end of the output
# repeats each image's summary line (test.sh's).
set -euo pipefail
# Ctrl-C ends the running container through its own trap, and docker run
# then returns normally: stop here too rather than go on to the next image.
trap 'echo "[e2e-auth] interrupted"; exit 130' INT
trap 'echo "[e2e-auth] terminated"; exit 143' TERM
cd "$(dirname "$0")/../.."

# Whitespace-split the whole value (a CI block scalar spans lines; see
# e2e/deb/run.sh for why read -d '' is used).
IFS=$' \t\n' read -r -d '' -a images < <(
    printf '%s\0' "${E2E_AUTH_IMAGES:-ubuntu:24.04 debian:12 ubuntu:22.04}"
)
name="${E2E_AUTH_NAME:-acu-e2e-auth}"

if ((${#images[@]} == 0)); then
    echo "[e2e-auth] E2E_AUTH_IMAGES is empty; nothing to test"
    exit 2
fi
for img in "${images[@]}"; do
    if ! [[ $img =~ ^(debian|ubuntu):[0-9]+(\.[0-9]+)?$ ]]; then
        echo "[e2e-auth] unsupported client image '$img' (want debian:N or ubuntu:NN.NN)"
        exit 2
    fi
done
if ! [[ $name =~ ^[a-z0-9][a-z0-9_.-]*$ ]]; then
    echo "[e2e-auth] invalid E2E_AUTH_NAME '$name'"
    exit 2
fi

out="$(mktemp)"
trap 'rm -f "$out"' EXIT

failures=()
summaries=()
for img in "${images[@]}"; do
    tag="${img/:/-}"
    echo
    echo "==============================="
    echo "[e2e-auth] $img"
    echo "==============================="
    start=$SECONDS
    if ! docker build -f e2e/auth/Dockerfile --build-arg CLIENT_IMAGE="$img" \
        -t "$name:$tag" .; then
        echo "[e2e-auth] $img FAIL (build)"
        failures+=("$img:build")
        summaries+=("[e2e-auth] $img: NOT RUN (the image did not build)")
        continue
    fi
    built=$((SECONDS - start))
    # A container left by an interrupted run would take the name. --init
    # puts a real init first, so Ctrl-C and docker stop end the test.
    docker rm -f "$name-$tag" > /dev/null 2>&1 || true
    rc=0
    docker run --rm --init --name "$name-$tag" -e E2E_IMAGE="$img" "$name:$tag" |
        tee "$out" || rc=$?
    took="build ${built}s, test $((SECONDS - start - built))s"
    line=$(grep -F '] summary: ' "$out" | tail -n 1 || true)
    summaries+=("${line:-[e2e-auth] $img: no summary line (the test ended early; output above)} ($took)")
    if ((rc != 0)); then
        echo "[e2e-auth] $img FAIL (test)"
        failures+=("$img:test")
        continue
    fi
    echo "[e2e-auth] $img PASS"
done

echo
for s in "${summaries[@]}"; do
    echo "$s"
done
if ((${#failures[@]} > 0)); then
    echo "[e2e-auth] OVERALL FAIL: ${failures[*]}"
    exit 1
fi
echo "[e2e-auth] OVERALL PASS (${images[*]})"
