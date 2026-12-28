#!/usr/bin/env bash
# Show what portwing prints at startup, in this terminal, from the current source.
#
# Builds the binary, points it at a throwaway stub instead of a Docker daemon, and
# stops it after a few seconds. No Docker is needed and nothing is left running.
#
#   bash scripts/startup-preview.sh            # stop after 4 seconds
#   PREVIEW_SECONDS=30 bash scripts/startup-preview.sh
set -euo pipefail
# The agent refuses an authorized_keys file that other users can read.
umask 077

seconds="${PREVIEW_SECONDS:-4}"
case "$seconds" in
'' | *[!0-9]*)
	echo "startup-preview: PREVIEW_SECONDS must be a whole number of seconds" >&2
	exit 2
	;;
esac

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# A short path: macOS limits unix socket paths to 104 bytes.
work="$(mktemp -d /tmp/pwpv.XXXXXX)"
stub_pid=""
agent_pid=""
timer_pid=""

# shellcheck disable=SC2317,SC2329 # run by the EXIT trap
cleanup() {
	for pid in "$timer_pid" "$agent_pid" "$stub_pid"; do
		if [ -n "$pid" ]; then
			kill "$pid" 2>/dev/null || true
			wait "$pid" 2>/dev/null || true
		fi
	done
	rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

version="$(git -C "$root" describe --tags --always 2>/dev/null | sed 's/^v//' || true)"
(cd "$root" && go build \
	-ldflags "-X github.com/codeswhat/portwing/internal/protocol.AgentVersion=${version:-dev}" \
	-o "$work/portwing" ./cmd/portwing)

python3 -I - "$work/docker.sock" 2>/dev/null <<'PY' &
import http.server, json, socketserver, sys, time

class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        path = self.path.split("?")[0]
        if path.endswith("/events"):
            self.send_response(200)
            self.end_headers()
            self.wfile.flush()
            time.sleep(600)
            return
        if path.endswith("/version"):
            body = {"Version": "29.1.3", "ApiVersion": "1.52", "MinAPIVersion": "1.44"}
        elif path.endswith("/info"):
            body = {"ServerVersion": "29.1.3", "OSType": "linux"}
        else:
            body = []
        data = json.dumps(body).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def address_string(self):
        return "unix"

class Server(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True

Server(sys.argv[1], Handler).serve_forever()
PY
stub_pid=$!

tries=0
while [ ! -S "$work/docker.sock" ]; do
	tries=$((tries + 1))
	if [ "$tries" -gt 100 ]; then
		echo "startup-preview: the Docker stub didn't start" >&2
		exit 1
	fi
	sleep 0.1
done

port="$(python3 -I -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')"
"$work/portwing" keygen -comment preview >"$work/keygen.txt" 2>/dev/null
grep '^ed25519 ' "$work/keygen.txt" >"$work/authorized_keys"

# env -i keeps settings from this shell, such as DRYDOCK_URL, out of the preview.
env -i PATH="$PATH" HOME="$work" TERM="${TERM:-}" \
	${NO_COLOR:+NO_COLOR="$NO_COLOR"} ${FORCE_COLOR:+FORCE_COLOR="$FORCE_COLOR"} \
	DOCKER_SOCKET="$work/docker.sock" AUTHORIZED_KEYS="$work/authorized_keys" \
	STATE_DIR="$work/state" STACKS_DIR="$work/stacks" \
	BIND_ADDRESS=127.0.0.1 PORT="$port" "$work/portwing" &
agent_pid=$!

# The marker records that this script, not something else, asked the agent to stop.
(
	sleep "$seconds" &
	sleeper=$!
	trap 'kill "$sleeper" 2>/dev/null; exit 0' TERM
	wait "$sleeper"
	: >"$work/timed-stop"
	kill "$agent_pid" 2>/dev/null
) &
timer_pid=$!

status=0
wait "$agent_pid" || status=$?
agent_pid=""
# 143 is death by SIGTERM, in case it lands before the agent handles signals.
if [ -f "$work/timed-stop" ] && [ "$status" -eq 143 ]; then
	status=0
fi
exit "$status"
