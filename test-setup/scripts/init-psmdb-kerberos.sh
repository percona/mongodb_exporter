#!/bin/bash
set -eu

# wait_for retries a command until it succeeds, giving up early if psmdb-kerberos has exited,
# and prints both containers' logs on failure.
wait_for() {
    local what=$1
    shift

    echo "Waiting for ${what}..."
    for _ in $(seq 60); do
        if "$@" > /dev/null 2>&1; then
            echo "${what} is ready"
            return
        fi
        if [ "$(docker inspect -f '{{.State.Status}}' psmdb-kerberos 2>/dev/null)" = "exited" ]; then
            echo "psmdb-kerberos exited while waiting for ${what}"
            break
        fi
        printf '.'
        sleep 2
    done

    echo "gave up waiting for ${what}"
    for container in psmdb-kerberos kerberos; do
        echo "--- ${container}"
        docker logs --tail 30 "${container}" || true
    done
    exit 1
}

is_healthy() {
    [ "$(docker inspect -f '{{.State.Health.Status}}' "$1")" = "healthy" ]
}

# `docker compose up -d` does not wait for the server to start.
wait_for "psmdb-kerberos" is_healthy psmdb-kerberos

# The KDC's healthcheck passes before it exports the keytab.
wait_for "the kerberos keytab" docker exec psmdb-kerberos test -f /krb5/mongodb.keytab

docker exec --user root psmdb-kerberos bash -c 'chown mongodb:root /krb5/mongodb.keytab'
docker exec psmdb-kerberos bash -c '/scripts/setup-krb5-mongo.sh'
