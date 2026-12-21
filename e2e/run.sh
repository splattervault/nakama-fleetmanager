#!/usr/bin/env bash
# End-to-end test in a real Nakama: builds the plugin into a Nakama image (Dockerfile), starts Postgres, the
# SplatterVault API mock (tools/sdk-mock) and Nakama with the plugin, then two players (nakama-js) sign in, join the
# matchmaker together and must both get the same server address in the 7301 notification; then the server-to-server
# update and delete RPCs are called with the http_key and the mock must show the session ended. Needs Docker (the
# test reads the mock's control API with docker exec) and Node 22+.
# Nakama shares the mock's network namespace, so the plugin reaches the mock at http://127.0.0.1:8787 (the only
# http address it accepts). Everything is removed at the end. Ports 7350 and 7351 must be free.
set -euo pipefail
cd "$(dirname "$0")/.."
REPO="$PWD"
NET=sv-nk-e2e
IMAGE=sv-nakama-fm:e2e

cleanup() {
  docker rm -f nk-e2e-nakama nk-e2e-mock nk-e2e-pg >/dev/null 2>&1 || true
  docker network rm $NET >/dev/null 2>&1 || true
}
trap cleanup EXIT
cleanup

docker build -q -t $IMAGE . >/dev/null
docker network create $NET >/dev/null
docker run -d --name nk-e2e-pg --network $NET -e POSTGRES_PASSWORD=localdev -e POSTGRES_DB=nakama postgres:16-alpine >/dev/null
docker run -d --name nk-e2e-mock --network $NET -p 127.0.0.1:7350:7350 \
  -v "$REPO/tools/sdk-mock:/mock:ro" node:22-alpine node /mock/server.mjs --port 8787 --host 127.0.0.1 >/dev/null
for _ in $(seq 1 30); do docker exec nk-e2e-pg pg_isready -U postgres >/dev/null 2>&1 && break; sleep 1; done

DB=postgres:localdev@nk-e2e-pg:5432/nakama
docker run -d --name nk-e2e-nakama --network container:nk-e2e-mock --entrypoint /bin/sh $IMAGE -ec "
  /nakama/nakama migrate up --database.address $DB
  exec /nakama/nakama --name nk1 --database.address $DB \
    --runtime.env SPLATTERVAULT_API_KEY=sv_org_MOCKKEY_never_logged_0123456789abcdef \
    --runtime.env SPLATTERVAULT_GAME_KEY=org_SvMockGame_1763164800000_5eed0001 \
    --runtime.env SPLATTERVAULT_DEFAULT_AREA=us-east \
    --runtime.env SPLATTERVAULT_API_URL=http://127.0.0.1:8787/rest \
    --runtime.env SPLATTERVAULT_POLL_INTERVAL=1s \
    --matchmaker.interval_sec 2" >/dev/null

up=""
for _ in $(seq 1 60); do
  if curl -sf http://127.0.0.1:7350/healthcheck >/dev/null 2>&1; then up=1; break; fi
  sleep 1
done
if [ -z "$up" ]; then echo "Nakama did not start"; docker logs --tail 40 nk-e2e-nakama; exit 1; fi
docker logs nk-e2e-nakama 2>&1 | grep -q '"msg":"Registered Fleet Manager"' || { echo "plugin not registered"; docker logs --tail 40 nk-e2e-nakama; exit 1; }

(cd e2e && npm install --silent --no-audit --no-fund)
status=0
node e2e/players.mjs || status=$?

# The organization API key must never appear in Nakama's log (it is on the command line, which is not logged).
if docker logs nk-e2e-nakama 2>&1 | grep -q MOCKKEY; then echo "FAIL: the API key appears in the Nakama log"; status=1; fi
exit $status
