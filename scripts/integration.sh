#!/usr/bin/env bash
# Runs the database integration tests against throwaway servers in Docker.
# The passwords below protect nothing: the containers hold only fabricated
# rows, listen on loopback, and are removed when the script exits.
set -euo pipefail
cd "$(dirname "$0")/.."

PG_PW=testpw-pg-123 MY_PW=testpw-my-123 MS_PW='Testpw-ms-123!'
cleanup() { docker rm -f psn-pg psn-my psn-ms >/dev/null 2>&1 || true; }
trap cleanup EXIT
cleanup

docker run -d --name psn-pg -e POSTGRES_PASSWORD=$PG_PW -p 127.0.0.1:55432:5432 postgres:16-alpine@sha256:38fc304aa5b136f221507ef048367b45c83eb46f171b72bb944de128966a79d6 >/dev/null
docker run -d --name psn-my -e MARIADB_ROOT_PASSWORD=$MY_PW -p 127.0.0.1:53306:3306 mariadb:11@sha256:f9c8e1499321d4fef75cd16828bfa6e64a108710ab50c27a27e27812f22afc24 >/dev/null
docker run -d --name psn-ms -e ACCEPT_EULA=Y -e MSSQL_SA_PASSWORD="$MS_PW" -p 127.0.0.1:51433:1433 mcr.microsoft.com/mssql/server:2022-latest@sha256:aa8b3d8c1fcfbc2613c30c9f47df4cdb83cca7d1af3793809be23d9268dc8aff >/dev/null

echo "waiting for the servers to accept connections..."
for _ in $(seq 60); do
  docker exec psn-pg pg_isready -q 2>/dev/null &&
    docker exec psn-my mariadb -uroot -p$MY_PW -e 'select 1' >/dev/null 2>&1 &&
    docker logs psn-ms 2>&1 | grep -q 'Recovery is complete' && break
  sleep 2
done

export PSEUDONOM_TEST_POSTGRES="postgres://postgres:$PG_PW@127.0.0.1:55432/%s?sslmode=disable"
export PSEUDONOM_TEST_MYSQL="mysql://root:$MY_PW@127.0.0.1:53306/%s"
export PSEUDONOM_TEST_MSSQL="sqlserver://sa:$MS_PW@127.0.0.1:51433?database=%s&encrypt=disable"
go test -tags integration -count=1 -run TestServers -v ./internal/pipeline/
