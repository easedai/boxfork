#!/bin/bash
# Proves that two daemons on one Docker, each with a data directory of its
# own, keep to what each one made: the volumes, the snapshots and the
# containers. Daemon B does not list, mount or delete a volume of daemon A,
# and gets the answer for a volume that is not there. Each daemon has a
# volume of the same name. B does not list, start from or delete a
# snapshot of A, and a restart of B removes no container of A. A copy of
# the data directory of A does not list, mount or delete a volume of A; it
# takes one over only with --adopt-volume, as after a restore. Each check
# reads what a user sees; docker makes sure of it from the outside.
#
#   BOXFORK=/usr/local/bin/boxfork bash two-daemons.sh
#
# BOXFORK is the boxfork command of this build. The script starts its own
# daemons on 127.0.0.1, on the ports PORT, PORT+1 and PORT+2 (7171 to 7173),
# on the Docker that DOCKER_HOST or the default socket gives, each with a
# data directory in a new temporary directory. Run it as root on the
# machine of the Docker: it needs docker, curl and python3. A daemon of the
# machine can run beside it, as the script touches only what its own
# daemons make. It removes all of that at the end. Exits 1 if a check
# failed.
set -u
BOXFORK="${BOXFORK:-boxfork}"
PORT="${PORT:-7171}"
IMAGE="${IMAGE:-ubuntu:24.04}"
PY="${PY:-python3 -I}"
T="$(mktemp -d)"
FAILS=0
pass() { echo "PASS  $*"; }
bad() { echo "FAIL  $*"; FAILS=$((FAILS + 1)); }
check() { what="$1"; shift; if "$@" >/dev/null 2>&1; then pass "$what"; else bad "$what"; fi; }
same() { if [ "$2" = "$3" ]; then pass "$1"; else bad "$1: got [$2], want [$3]"; fi; }
has() { case "$2" in *"$3"*) pass "$1" ;; *) bad "$1: [$2] does not hold [$3]" ;; esac; }
until_true() { tenths="$1"; shift; k=0; while [ "$k" -lt "$tenths" ]; do "$@" >/dev/null 2>&1 && return 0; sleep 0.1; k=$((k + 1)); done; return 1; }
j() { $PY -c "import json, sys
d = json.load(sys.stdin)
print($1)"; }

# The daemons are a, b and c, each with its port and its data directory.
port() { case "$1" in a) echo "$PORT" ;; b) echo $((PORT + 1)) ;; c) echo $((PORT + 2)) ;; esac; }
key() { cat "$T/$1/api-key" 2>/dev/null; }
# up <daemon> [flags]: starts the daemon, after a stop of the one before.
up() {
	n="$1"
	shift
	down "$n"
	echo "== $(date -u +%H:%M:%S) start $*" >>"$T/$n.log"
	"$BOXFORK" serve --listen "127.0.0.1:$(port "$n")" --data-dir "$T/$n" "$@" >>"$T/$n.log" 2>&1 &
	echo $! >"$T/$n.pid"
	until_true 600 sh -c "curl -sf -H \"Authorization: Bearer \$(cat '$T/$n/api-key')\" http://127.0.0.1:$(port "$n")/v1/info" ||
		bad "daemon $n does not answer after its start: $(tail -n 2 "$T/$n.log")"
}
down() {
	pid="$(cat "$T/$1.pid" 2>/dev/null)"
	[ -n "$pid" ] || return 0
	kill "$pid" 2>/dev/null
	k=0
	while kill -0 "$pid" 2>/dev/null && [ "$k" -lt 300 ]; do sleep 0.1; k=$((k + 1)); done
	: >"$T/$1.pid"
}
bx() { n="$1"; shift; BOXFORK_URL="http://127.0.0.1:$(port "$n")" BOXFORK_API_KEY="$(key "$n")" "$BOXFORK" "$@"; }
# api <daemon> <method> <path> [body]: prints the body, and the status of
# the answer as the last line.
api() {
	n="$1"
	shift
	if [ $# -ge 3 ]; then
		curl -sS -w '\n%{http_code}' -X "$1" -H "Authorization: Bearer $(key "$n")" -H 'Content-Type: application/json' -d "$3" "http://127.0.0.1:$(port "$n")$2"
	else
		curl -sS -w '\n%{http_code}' -X "$1" -H "Authorization: Bearer $(key "$n")" "http://127.0.0.1:$(port "$n")$2"
	fi
}
status() { tail -n 1; }
body() { sed '$d'; }
mark() { api "$1" GET /v1/info | body | j 'd.get("mark", "")'; }
names() { api "$1" GET /v1/volumes | body | j '" ".join(v["name"] for v in d["volumes"])'; }
sum() { bx "$1" exec "$2" "sha256sum $3 | cut -c1-64"; }
cleanup() {
	for n in a b c; do down "$n"; done
	rm -rf "$T"
}
trap cleanup EXIT
docker pull -q "$IMAGE" >/dev/null 2>&1

echo "== two daemons, each with a data directory of its own"
up a
up b
MA="$(mark a)"
MB="$(mark b)"
check "each daemon has a mark, and the two marks differ: $MA and $MB" [ -n "$MA" -a -n "$MB" -a "$MA" != "$MB" ]

echo "== a volume of daemon A, with no sandbox on it"
bx a mkvolume models >/dev/null
s="$(bx a create --timeout 10m --volume models:/models)"
bx a exec "$s" 'echo data-of-A > /models/f' >/dev/null
SA="$(sum a "$s" /models/f)"
bx a kill "$s" >/dev/null
check "A wrote its file on its volume" [ -n "$SA" ]
same "docker: the engine's name of the volume holds the mark of A" "$(docker volume ls -q --filter label=boxfork.volume=models)" "boxfork-vol-$MA-models"
same "docker: the volume has the label boxfork.daemon with the mark of A" "$(docker volume inspect -f '{{index .Labels "boxfork.daemon"}}' "boxfork-vol-$MA-models")" "$MA"
same "B lists no volume" "$(names b)" ""
bx b rmvolume models >"$T/out" 2>&1
check "boxfork rmvolume on B fails for the volume of A" [ $? -ne 0 ]
got="$(api b DELETE /v1/volumes/models)"
same "DELETE /v1/volumes/models on B: 404 volume_not_found" "$(echo "$got" | status) $(echo "$got" | body | j 'd["error"]["code"]')" "404 volume_not_found"
none="$(api b DELETE /v1/volumes/nosuch)"
same "the answer of B is the one for a volume that no daemon has" "$(echo "$got" | body)" "$(echo "$none" | body | sed 's/nosuch/models/g')"
got="$(api b POST /v1/sandboxes '{"timeout_seconds":600,"volumes":[{"name":"models","path":"/models"}]}')"
same "B does not mount the volume of A: 404 volume_not_found" "$(echo "$got" | status) $(echo "$got" | body | j 'd["error"]["code"]')" "404 volume_not_found"
s="$(bx a create --timeout 10m --volume models:/models)"
same "the file of A is on its volume after the calls of B" "$(sum a "$s" /models/f)" "$SA"
bx a kill "$s" >/dev/null

echo "== a volume of the same name in each daemon"
check "B makes a volume named models" bx b mkvolume models
s="$(bx b create --timeout 10m --volume models:/models)"
bx b exec "$s" 'echo data-of-B > /models/f' >/dev/null
same "B reads its own file in its models" "$(bx b exec "$s" 'cat /models/f')" "data-of-B"
same "docker volume ls with the label of the name finds the volume of each daemon" "$(docker volume ls -q --filter label=boxfork.volume=models | sort | tr '\n' ' ')" "$(printf '%s\n' "boxfork-vol-$MA-models" "boxfork-vol-$MB-models" | sort | tr '\n' ' ')"
same "each daemon lists its own models" "$(names a) $(names b)" "models models"
bx b kill "$s" >/dev/null
check "B deletes its own models" bx b rmvolume models
s="$(bx a create --timeout 10m --volume models:/models)"
same "the models of A keeps the file of A" "$(bx a exec "$s" 'cat /models/f')" "data-of-A"
bx a kill "$s" >/dev/null

echo "== a snapshot of daemon A"
s="$(bx a create --timeout 10m)"
bx a exec "$s" 'echo snap-of-A > /root/f' >/dev/null
snap="$(api a POST "/v1/sandboxes/$s/snapshot" '{}' | body | j 'd.get("id", "")')"
bx a kill "$s" >/dev/null
check "A takes a snapshot" [ -n "$snap" ]
same "B does not list it" "$(api b GET /v1/snapshots | body | j '" ".join(s["id"] for s in d["snapshots"])')" ""
got="$(api b POST /v1/sandboxes "{\"timeout_seconds\":600,\"snapshot\":\"$snap\"}")"
same "B does not start a sandbox from it: 404 snapshot_not_found" "$(echo "$got" | status) $(echo "$got" | body | j 'd["error"]["code"]')" "404 snapshot_not_found"
got="$(api b POST /v1/sandboxes "{\"timeout_seconds\":600,\"image\":\"boxfork-snapshot:${snap#snap_}\"}")"
same "B does not start a sandbox from its image: 400 invalid_request" "$(echo "$got" | status) $(echo "$got" | body | j 'd["error"]["code"]')" "400 invalid_request"
got="$(api b DELETE "/v1/snapshots/$snap")"
same "B does not delete it: 404 snapshot_not_found" "$(echo "$got" | status) $(echo "$got" | body | j 'd["error"]["code"]')" "404 snapshot_not_found"
s="$(api a POST /v1/sandboxes "{\"timeout_seconds\":600,\"snapshot\":\"$snap\"}" | body | j 'd.get("id", "")')"
same "A starts a sandbox from it, with its file" "$(bx a exec "$s" 'cat /root/f')" "snap-of-A"
bx a kill "$s" >/dev/null

echo "== the containers of daemon A and a restart of B"
s="$(bx a create --timeout 10m)"
before="$(docker ps -aq --filter "label=boxfork.daemon=$MA" | sort | tr '\n' ' ')"
up b
same "docker: a restart of B removes no container of A" "$(docker ps -aq --filter "label=boxfork.daemon=$MA" | sort | tr '\n' ' ')" "$before"
same "and the sandbox of A answers" "$(bx a exec "$s" 'echo here')" "here"
bx a kill "$s" >/dev/null

echo "== a copy of the data directory of A, beside A"
down a
cp -a "$T/a" "$T/c"
up a
up c
MC="$(mark c)"
check "the copy has a mark of its own: $MC" [ -n "$MC" -a "$MC" != "$MA" ]
same "the copy lists no volume" "$(names c)" ""
got="$(api c DELETE /v1/volumes/models)"
same "DELETE /v1/volumes/models on the copy: 404 volume_not_found" "$(echo "$got" | status) $(echo "$got" | body | j 'd["error"]["code"]')" "404 volume_not_found"
got="$(api c POST /v1/sandboxes '{"timeout_seconds":600,"volumes":[{"name":"models","path":"/models"}]}')"
same "the copy does not mount the volume of A: 404 volume_not_found" "$(echo "$got" | status) $(echo "$got" | body | j 'd["error"]["code"]')" "404 volume_not_found"
has "the log of the copy names the volume of A" "$(cat "$T/c.log")" "volume=boxfork-vol-$MA-models"
has "and the flag that takes it over" "$(cat "$T/c.log")" "take_over=\"--adopt-volume boxfork-vol-$MA-models\""
s="$(bx a create --timeout 10m --volume models:/models)"
same "the volume of A keeps its file" "$(sum a "$s" /models/f)" "$SA"
bx a kill "$s" >/dev/null

echo "== a restore: A is gone for good, and the copy takes over its volume"
down a
up c --adopt-volume "boxfork-vol-$MA-models"
same "the copy lists models" "$(names c)" "models"
s="$(bx c create --timeout 10m --volume models:/models)"
same "a sandbox of the copy reads the file of A" "$(sum c "$s" /models/f)" "$SA"
bx c kill "$s" >/dev/null
up c
same "the copy keeps the volume after a start without the flag" "$(names c)" "models"
down c

echo "== end"
up a
api a DELETE "/v1/snapshots/$snap" >/dev/null
api a DELETE /v1/volumes/models >/dev/null
for n in a b; do
	for id in $(api "$n" GET /v1/sandboxes | body | j '" ".join(s["id"] for s in d["sandboxes"])'); do bx "$n" kill "$id" >/dev/null; done
	down "$n"
done
left="$(for m in "$MA" "$MB" "$MC"; do docker ps -aq --filter "label=boxfork.daemon=$m"; docker volume ls -q --filter "label=boxfork.daemon=$m"; done)"
same "docker: no container and no volume of the three daemons is left" "$left" ""
for m in "$MA" "$MB" "$MC"; do
	docker ps -aq --filter "label=boxfork.daemon=$m" | xargs -r docker rm -f >/dev/null
	docker volume ls -q --filter "label=boxfork.daemon=$m" | xargs -r docker volume rm >/dev/null
done
echo "== done, $FAILS failed"
[ "$FAILS" = 0 ] || exit 1
