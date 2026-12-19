#!/usr/bin/env bash
# Hardened image smoke test, run by uug-ai/workflows release-create (profile
# standalone) and by the Check workflow.
set -euo pipefail
image="${1:?usage: image/smoke-test.sh IMAGE}"
architecture=$(docker image inspect "$image" --format '{{.Architecture}}')
bash image/check-image.sh "$image" "$architecture" "${RUNTIME_EVIDENCE_DIR:-.build/evidence}"
hardening=(--read-only --cap-drop ALL --security-opt no-new-privileges
  --pids-limit 32 --memory 128m --cpus 1 --network none)
args=(--rm "${hardening[@]}")

# The version.
test -n "$(timeout 30 docker run "${args[@]}" "$image" version)"

# Unknown arguments must fail with usage (exit 2), not start the agent.
if timeout 30 docker run "${args[@]}" "$image" --invalid-option; then
  echo "invalid arguments must not start the agent" >&2
  exit 1
else
  test "$?" -eq 2
fi

# Without AGENT_KEY and the Owlet account the agent must refuse to start (exit 1).
if timeout 30 docker run "${args[@]}" "$image"; then
  echo "the agent must not start without its configuration" >&2
  exit 1
else
  test "$?" -eq 1
fi

# Configured, with Owlet out of reach (no network): it keeps running and
# retrying, writes its checkpoint to the /data volume as the runtime user, and
# never logs the Owlet refresh token, the Vault secret or the Hub private key.
volume=$(docker volume create)
container=$(docker run -d "${hardening[@]}" \
  --mount "type=volume,src=$volume,dst=/data" \
  -e AGENT_KEY=smoke-camera -e OWLET_REFRESH_TOKEN=smoke-refresh-token \
  -e OWLET_CAMERAS=OCD000000000001=192.0.2.10 -e BABYCAM_VITALS_INTERVAL=10s \
  -e AGENT_CLOUD=kstorage \
  -e AGENT_KERBEROSVAULT_URI=http://127.0.0.1:2/api \
  -e AGENT_KERBEROSVAULT_ACCESS_KEY=smoke-access \
  -e AGENT_KERBEROSVAULT_SECRET_KEY=smoke-vault-secret \
  -e AGENT_KERBEROSVAULT_DIRECTORY=smoke \
  -e AGENT_HUB_URI=http://127.0.0.1:3 -e AGENT_HUB_KEY=smoke-public \
  -e AGENT_HUB_PRIVATE_KEY=smoke-hub-private \
  "$image")
trap 'docker rm -f "$container" >/dev/null 2>&1 || true; docker volume rm "$volume" >/dev/null 2>&1 || true' EXIT
sleep 6
test "$(docker inspect --format '{{.State.Running}}' "$container")" = true
logs=$(docker logs "$container" 2>&1)
grep -q 'babycam agent started' <<<"$logs"
for secret in smoke-refresh-token smoke-vault-secret smoke-hub-private; do
  if grep -q "$secret" <<<"$logs"; then
    echo "a credential ($secret) appears in the logs" >&2
    exit 1
  fi
done
docker cp "$container:/data/checkpoint.json" - | tar -xO | jq -e '.targets | length == 1' >/dev/null
