#!/bin/sh
# End-to-end single sign-on test: a throwaway Keycloak (localhost:8180) with
# the "lab" realm from lab-realm.json (alice = energon-users, bob =
# energon-admins, eve = neither), an OIDC-enabled hub on 127.0.0.1:8091, and
# flow.py driving the browser login. Everything is removed afterwards.
#   scripts/build.sh && test/oidc/run.sh
set -eu
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
tmp=$(mktemp -d)
cleanup() {
	[ -n "${hub:-}" ] && kill "$hub" 2>/dev/null || true
	podman rm -f energon-kc-test >/dev/null 2>&1 || true
	rm -rf "$tmp"
}
trap cleanup EXIT INT TERM
cp "$here/lab-realm.json" "$tmp/"
chmod 755 "$tmp"; chmod 644 "$tmp/lab-realm.json"   # Keycloak runs as a non-root user in the container
podman run -d --name energon-kc-test -p 127.0.0.1:8180:8080 \
	-e KC_BOOTSTRAP_ADMIN_USERNAME=admin -e KC_BOOTSTRAP_ADMIN_PASSWORD=admin \
	-v "$tmp":/opt/keycloak/data/import:Z quay.io/keycloak/keycloak:latest \
	start-dev --import-realm --hostname=http://localhost:8180 >/dev/null
printf 'waiting for Keycloak'
i=0
until curl -sf http://localhost:8180/realms/lab/.well-known/openid-configuration >/dev/null; do
	i=$((i + 1)); [ $i -lt 60 ] || { echo " timed out"; exit 1; }
	printf .; sleep 3
done
echo
mkdir "$tmp/data"
ENERGON_OIDC_ISSUER=http://localhost:8180/realms/lab ENERGON_OIDC_CLIENT_SECRET=test-secret \
	ENERGON_URL=http://127.0.0.1:8091 ENERGON_UI_PASSWORD=breakglass ENERGON_SECRET=test \
	"$root/bin/energon-hub" -listen 127.0.0.1:8091 -data "$tmp/data" >"$tmp/hub.log" 2>&1 &
hub=$!
sleep 1
python3 -I "$here/flow.py"
