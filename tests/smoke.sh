#!/usr/bin/env bash
# Usage: tests/smoke.sh IMAGE [REVISION], for example tests/smoke.sh ghcr.io/owner/headsync:latest
# With REVISION, the commit that the image was built from, it checks that headsync logs it.
set -euo pipefail
umask 022
unset ISSUER ACCESS_GROUP  # only the calls of start below set them

IMAGE="${1:?usage: tests/smoke.sh IMAGE [REVISION]}"
REVISION="${2:-}"
NAME="headsync-smoke-$$"
LABEL="headsync-smoke=$$"
WORKDIR="$(mktemp -d)"
chmod 755 "$WORKDIR"  # the container runs as a non-root user and must read mounted files
FAKE_PID=
cleanup() {
  docker ps -aq --filter "label=$LABEL" | xargs -r docker rm -f >/dev/null 2>&1 || true
  [ -z "$FAKE_PID" ] || kill "$FAKE_PID" 2>/dev/null || true
  rm -rf "$WORKDIR"
}
trap cleanup EXIT

section() { printf '\n== %s\n' "$*"; }
pass()    { echo "   ok    $*"; }
fail()    { echo "   FAIL  $*" >&2; exit 1; }

# Start a hardened headsync container: [ISSUER=URL] [ACCESS_GROUP=NAME] start NAME AUTHENTIK_TOKEN HEADSCALE_KEY [docker run flags...]
start() {
  local name=$1 token=$2 key=$3; shift 3
  mkdir "$WORKDIR/$name"
  printf %s "$token" > "$WORKDIR/$name/headsync_authentik_token"
  printf %s "$key" > "$WORKDIR/$name/headsync_headscale_api_key"
  docker run -d --name "$name" --label "$LABEL" \
    --network host \
    --read-only \
    --cap-drop=ALL \
    --security-opt=no-new-privileges:true \
    -v "$WORKDIR/$name:/run/secrets:ro,z" \
    -e "AUTHENTIK_URL=$AUTHENTIK_API" \
    -e "HEADSCALE_URL=$HEADSCALE_API" \
    -e "OIDC_ISSUER=${ISSUER:-https://sso.test/}" \
    -e "ACCESS_GROUP=${ACCESS_GROUP:-headscale}" \
    "$@" "$IMAGE" >/dev/null
}

healthcheck() { timeout 2 docker exec "$1" /headsync healthcheck 2>&1; }

# unhealthy_with CONTAINER START [LATER]: whether the health check fails with this error. Sets $health for the caller.
unhealthy_with() {
  if health="$(healthcheck "$1")"; then return 1; fi
  [[ $health == "unhealthy: $2"*"${3:-}"* ]]
}

has_log() { grep -qF "$2" <<< "$(docker logs "$1" 2>&1)"; }

# Retries a command for up to 10 seconds.
poll() {
  local end=$((SECONDS + 10))
  while [ "$SECONDS" -lt "$end" ]; do
    "$@" && return
    sleep 0.5
  done
  return 1
}

wait_until_healthy() {
  if poll healthcheck "$1" >/dev/null; then pass "healthy    $2"; return; fi
  docker logs "$1" >&2
  fail "$2: container did not become healthy"
}

expect_log() {
  if poll has_log "$1" "$2"; then pass "log        $2"; return; fi
  docker logs "$1" >&2
  fail "log of $1 lacks: $2"
}

# expect_no_secrets CONTAINER LABEL AUTHENTIK_TOKEN HEADSCALE_KEY
# Not a pipe into grep -q: with pipefail, an early match fails the pipeline and hides the leak.
expect_no_secrets() {
  local logs
  logs="$(docker logs "$1" 2>&1)" || fail "$2: can't read the logs"
  if grep -qE "$3|$4" <<< "$logs"; then fail "$2: a secret is in the logs"; fi
  pass "$2: no secret in the logs"
}

# expect_denied LABEL AUTHENTIK_TOKEN HEADSCALE_KEY: starts a container with a wrong credential
expect_denied() {
  start "$NAME-$1" "$2" "$3"
  expect_log "$NAME-$1" 'msg="sync failed"'
  expect_log "$NAME-$1" '401 Unauthorized'
  poll unhealthy_with "$NAME-$1" "last sync failed: " "401 Unauthorized" || fail "$1: health check, want 401 Unauthorized: ${health:-healthy}"
  if grep -qE "$2|$3" <<< "$health"; then fail "$1: a secret is in the health check"; fi
  pass "unhealthy  $1: the health check gives the reason, without a secret"
  expect_no_secrets "$NAME-$1" "$1" "$2" "$3"
  [ "$(writes)" = 1 ] || fail "$1: policy written"
}

writes() { cat "$WORKDIR/writes" 2>/dev/null || echo 0; }
expired() { paste -sd, "$WORKDIR/expired" 2>/dev/null || true; }
expired_keys() { paste -sd, "$WORKDIR/expired_keys" 2>/dev/null || true; }

section "Image"

config="$(docker image inspect --format '{{.Config.User}} {{json .Config.Entrypoint}} {{with .Config.Healthcheck}}{{json .Test}} {{.Interval}} {{.Timeout}} {{.StartPeriod}} {{.StartInterval}} {{.Retries}}{{end}}' "$IMAGE")"
[ "$config" = '65534:65534 ["/headsync"] ["CMD","/headsync","healthcheck"] 1m0s 5s 2m0s 2s 0' ] || fail "image config: $config"
pass "runs /headsync as 65534:65534, with a health check at the right times"

container="$(docker create --label "$LABEL" "$IMAGE")"
docker export --output "$WORKDIR/image.tar" "$container"
docker rm "$container" >/dev/null
files="$(tar -tvf "$WORKDIR/image.tar" | awk '$1 !~ /^d/ {print $1, $2, $6}')"
# Runtimes add their own files (/.dockerenv, /dev/console, /etc/hosts, ...); only the image's are compared.
files="$(grep -vE ' (\.dockerenv|dev/.*|etc/(hosts|hostname|resolv\.conf|mtab)|run/\.containerenv)$' <<< "$files")"
# Go lists the modules in the binary. Each needs its license, named after its path's last part, without a version like /v2.
modules="$(tar -xOf "$WORKDIR/image.tar" headsync | LC_ALL=C grep -ao $'^dep\t[^\t]*' | cut -f2 | sort -u)" || fail "no modules in the binary"
expected="-rwxr-xr-x 0/0 headsync
-rw-r--r-- 0/0 licenses/go
-rw-r--r-- 0/0 licenses/headsync
$(sed -E 's|/v[0-9]+$||; s|.*/||; s|^|-rw-r--r-- 0/0 licenses/|' <<< "$modules")"
[ "$(sort <<< "$files")" = "$(sort <<< "$expected")" ] ||
  fail "files in the image:"$'\n'"$files"$'\n'"want, with a license for each of its modules:"$'\n'"$expected"
pass "contains only the binary and the license of each module, all root-owned"

# The fake APIs only speak http, so nothing else notices if the public CA certificates aren't compiled in.
grep -qx golang.org/x/crypto/x509roots/fallback <<< "$modules" || fail "no CA certificates in the binary"
pass "has the public CA certificates in the binary"

# Runs headsync with an empty DRY_RUN as its only setting, and with the given arguments. Sets $output and $status.
run_unconfigured() {
  status=0
  output="$(timeout 10 docker run --rm --label "$LABEL" -e DRY_RUN= "$IMAGE" "$@" 2>&1)" || status=$?
}

run_unconfigured
[ "$status" = 1 ] || fail "without configuration: exit code $status, want 1 (124 means that it didn't exit): $output"
for want in "AUTHENTIK_URL: is required" "HEADSCALE_URL: is required" "OIDC_ISSUER: is required" "ACCESS_GROUP: is required" "AUTHENTIK_TOKEN_FILE" 'DRY_RUN: \"\" is not a boolean'; do
  grep -qF "$want" <<< "$output" || fail "missing configuration: $output"
done
pass "refuses to start without URLs and secrets, or with an empty DRY_RUN"

for args in --dry-run --help health "healthcheck --dry-run"; do
  read -ra argv <<< "$args"
  run_unconfigured "${argv[@]}"
  [ "$status" = 2 ] || fail "arguments $args: exit code $status, want 2: $output"
  [[ $output == "usage: headsync [healthcheck]"* ]] || fail "arguments $args: no usage: $output"
done
pass "refuses to start with unknown arguments"

section "Sync against fake Authentik and Headscale APIs"

cat > "$WORKDIR/policy" <<'EOF'
// Managed by hand, except for the groups
{
  "groups": {
    "group:admins": ["old@example.com"],
    "group:retired": ["alice@example.com"]
  },
  "acls": [
    { "action": "accept", "src": ["group:admins"], "dst": ["10.0.0.0/24:*"] }
  ]
}
EOF
python3 "$(dirname "$0")/fake_api.py" "$WORKDIR" & FAKE_PID=$!
for _ in {1..20}; do [ -s "$WORKDIR/ports" ] && break; sleep 0.25; done
[ -s "$WORKDIR/ports" ] || fail "fake APIs did not start"
read -r authentik_port headscale_port < "$WORKDIR/ports"
AUTHENTIK_API="http://127.0.0.1:$authentik_port"
HEADSCALE_API="http://127.0.0.1:$headscale_port"

start "$NAME-dry" authentik-token headscale-key -e DRY_RUN=true -e GROUP_PREFIX=vpn-
wait_until_healthy "$NAME-dry" "dry run: synced"
[ -z "$REVISION" ] || expect_log "$NAME-dry" "msg=started revision=$REVISION "
expect_log "$NAME-dry" 'msg="sync succeeded"'
expect_log "$NAME-dry" 'group=group:admins from=[old@example.com] to=[carol@example.com] dry_run=true'
expect_log "$NAME-dry" 'msg="node expired" node=bob-phone owner=bob@example.com dry_run=true'
expect_log "$NAME-dry" 'msg="pre-auth key expired" key=1 owner=bob@example.com dry_run=true'
[ "$(writes)" = 0 ] || fail "dry run wrote the policy"
pass "dry run: policy not written"
[ -z "$(expired)$(expired_keys)" ] || fail "dry run expired nodes $(expired), keys $(expired_keys)"
pass "dry run: no node or key expired"
docker rm -f "$NAME-dry" >/dev/null

ISSUER=https://wrong.test/ start "$NAME-wrong-issuer" authentik-token headscale-key
expect_log "$NAME-wrong-issuer" 'refusing to sync: no Headscale user is a member of access group'
[ -z "$(expired)$(expired_keys)" ] || fail "wrong issuer: expired nodes $(expired), keys $(expired_keys)"
pass "wrong issuer: no node or key expired"
[ "$(writes)" = 0 ] || fail "wrong issuer: policy written"
pass "wrong issuer: policy not written"
docker rm -f "$NAME-wrong-issuer" >/dev/null

start "$NAME-live" authentik-token headscale-key -e LOG_LEVEL=debug
wait_until_healthy "$NAME-live" "live: synced"
[ "$(writes)" = 1 ] || fail "live: policy written $(writes) times, want 1"
expected='// Managed by hand, except for the groups
{
	"groups": {
		"group:admins": [
			"https://sso.test/alice-uid@", // alice@example.com
		],
		"group:dev": [],
		"group:ops": [
			"https://sso.test/carol-uid@", // carol@example.com
		],
		"group:retired": [],
	},
	"acls": [
		{"action": "accept", "src": ["group:admins"], "dst": ["10.0.0.0/24:*"]},
	],
}'
[ "$(cat "$WORKDIR/policy")" = "$expected" ] || fail "live: policy:"$'\n'"$(cat "$WORKDIR/policy")"
pass "live: groups rewritten, policy formatted, comment kept"
expect_log "$NAME-live" 'level=DEBUG msg="sync started"'
expect_log "$NAME-live" 'msg="group changed" group=group:ops from=[] to=[carol@example.com]'
expect_log "$NAME-live" 'msg="skipping Authentik group member: not in the access group" group=headscale-dev member=bob@example.com'
expect_log "$NAME-live" 'msg="skipping Authentik group member: not in the access group" group=headscale-ops member=frank@example.com'
expect_log "$NAME-live" 'msg="group changed" group=group:retired from=[alice@example.com] to=[]'
expect_log "$NAME-live" 'msg="node expired" node=bob-phone owner=bob@example.com'
[ "$(expired)" = 2 ] || fail "live: expired nodes $(expired), want only bob-phone (2)"
pass "live: only the OIDC node outside the access group expired, not the tagged or CLI one"
expect_log "$NAME-live" 'msg="pre-auth key expired" key=1 owner=bob@example.com'
expect_log "$NAME-live" 'msg="pre-auth key expired" key=3 owner=bob@example.com'
[ "$(expired_keys)" = 1,3 ] || fail "live: expired keys $(expired_keys), want both of bob's keys (1,3)"
pass "live: only the OIDC keys outside the access group expired, tagged or not, but not the CLI one or those without a user"
expect_log "$NAME-live" 'msg="not expiring an untagged node without a user" node=orphan'
expect_log "$NAME-live" 'msg="not expiring an untagged pre-auth key without a user" key=6'
expect_no_secrets "$NAME-live" live authentik-token headscale-key
docker stop -t 5 "$NAME-live" >/dev/null
[ "$(docker inspect -f '{{.State.ExitCode}}' "$NAME-live")" = 143 ] || fail "live: did not stop on SIGTERM"
pass "live: stops on SIGTERM"

start "$NAME-again" authentik-token headscale-key -e LOG_LEVEL=warn
wait_until_healthy "$NAME-again" "again: synced"
[ "$(writes)" = 1 ] || fail "again: unchanged policy written again"
pass "again: unchanged policy not written"
[ "$(expired)" = 2 ] || fail "again: expired nodes $(expired), want no new ones"
[ "$(expired_keys)" = 1,3 ] || fail "again: expired keys $(expired_keys), want no new ones"
pass "again: expired node and keys not expired again"
expect_log "$NAME-again" 'level=WARN msg="skipping Authentik group member: not in the access group"'
if has_log "$NAME-again" level=INFO; then fail "again: LOG_LEVEL=warn, but the log has level=INFO"; fi
pass "again: LOG_LEVEL=warn hides level=INFO"
docker rm -f "$NAME-again" >/dev/null

# With no old status, the health check can't go by one, so headsync must not end.
start "$NAME-no-status" authentik-token headscale-key --tmpfs /dev/shm:ro
expect_log "$NAME-no-status" 'msg="writing the sync status"'
expect_log "$NAME-no-status" 'msg="sync succeeded"'
poll unhealthy_with "$NAME-no-status" "no sync has finished yet, or its status couldn't be written" ||
  fail "no-status: health check, want no status: ${health:-healthy}"
pass "unhealthy  no-status: goes on without a writable /dev/shm"
docker rm -f "$NAME-no-status" >/dev/null

mkdir "$WORKDIR/shm"
printf ok > "$WORKDIR/shm/headsync.status"
start "$NAME-old-status" authentik-token headscale-key -v "$WORKDIR/shm:/dev/shm:ro,z"
[ "$(timeout 10 docker wait "$NAME-old-status")" = 1 ] || fail "old-status: didn't end with exit code 1"
expect_log "$NAME-old-status" 'removing the old sync status'
pass "old-status: ends when it can't remove an old status"

ACCESS_GROUP=nonexistent start "$NAME-nogroup" authentik-token headscale-key
expect_log "$NAME-nogroup" 'group \"nonexistent\" not found in Authentik'
[ "$(expired)" = 2 ] && [ "$(expired_keys)" = 1,3 ] || fail "nogroup: expired nodes $(expired), keys $(expired_keys)"
pass "nogroup: no node or key expired"

expect_denied authentik-denied wrong-token headscale-key
expect_denied headscale-denied authentik-token wrong-key

printf '\nAll smoke tests passed for %s.\n' "$IMAGE"
