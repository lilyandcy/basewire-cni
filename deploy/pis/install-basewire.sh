#!/usr/bin/env bash
# AKS Prepared Image Specification (PIS) NodeImageBuildTime customization script.
# Installs basewire + basewire-agent + systemd unit/drop-ins into the node VHD.
# Supports AUTH_MODE=uami (Managed Identity IMDS token, zero secrets) and AUTH_MODE=sas
# (short-lived read-only HTTPS blob SAS for Contributor-only subscriptions without roleAssignments/write).
set -euo pipefail
set +x

AUTH_MODE="__AUTH_MODE__"
BUNDLE_URL="__BUNDLE_URL__"
UAMI_CLIENT_ID="__UAMI_CLIENT_ID__"
BUNDLE_SHA256="__BUNDLE_SHA256__"
CNI_BIN_SHA256="__CNI_BIN_SHA256__"
AGENT_BIN_SHA256="__AGENT_BIN_SHA256__"
PIS_VERSION="__PIS_VERSION__"
STARTUP_MODE="__STARTUP_MODE__"

case "${STARTUP_MODE}" in
  systemd|daemonset) ;;
  *) echo "[basewire-pis] ERROR: invalid startup mode ${STARTUP_MODE}" >&2; exit 1 ;;
esac

WORKDIR="$(mktemp -d /tmp/basewire-pis.XXXXXX)"
cleanup() {
  rm -rf "${WORKDIR}"
}
trap cleanup EXIT

DOWNLOADED=0
if [ "${AUTH_MODE}" = "uami" ]; then
  echo "[basewire-pis] Fetching Azure Storage OAuth token via IMDS for UAMI ${UAMI_CLIENT_ID}..."
  TOKEN=""
  for attempt in $(seq 1 20); do
    IMDS_JSON="$(curl -fsS --max-time 10 -H 'Metadata:true' \
      "http://169.254.169.254/metadata/identity/oauth2/token?api-version=2018-02-01&resource=https://storage.azure.com/&client_id=${UAMI_CLIENT_ID}" || true)"
    if [ -n "${IMDS_JSON}" ]; then
      TOKEN="$(python3 -c 'import json,sys; print(json.loads(sys.stdin.read()).get("access_token",""))' <<< "${IMDS_JSON}" || true)"
    fi
    if [ -n "${TOKEN}" ]; then
      break
    fi
    echo "[basewire-pis] Waiting for IMDS token (attempt ${attempt}/20)..."
    sleep 3
  done

  if [ -z "${TOKEN}" ]; then
    echo "[basewire-pis] ERROR: failed to acquire Azure Storage token from IMDS" >&2
    exit 1
  fi

  echo "[basewire-pis] Downloading staged bundle via Managed Identity..."
  for attempt in $(seq 1 15); do
    if curl -fsSL --max-time 60 \
      -H "Authorization: Bearer ${TOKEN}" \
      -H "x-ms-version: 2020-04-08" \
      -o "${WORKDIR}/bundle.tar.gz" \
      "${BUNDLE_URL}"; then
      DOWNLOADED=1
      break
    fi
    echo "[basewire-pis] Blob download retry (${attempt}/15)..."
    sleep 4
  done
  unset TOKEN
elif [ "${AUTH_MODE}" = "sas" ]; then
  echo "[basewire-pis] Downloading staged bundle via short-lived HTTPS read-only SAS..."
  for attempt in $(seq 1 15); do
    if curl -fsSL --max-time 60 \
      -o "${WORKDIR}/bundle.tar.gz" \
      "${BUNDLE_URL}"; then
      DOWNLOADED=1
      break
    fi
    echo "[basewire-pis] Blob download retry (${attempt}/15)..."
    sleep 4
  done
  unset BUNDLE_URL
else
  echo "[basewire-pis] ERROR: unsupported AUTH_MODE=${AUTH_MODE}" >&2
  exit 1
fi

if [ "${DOWNLOADED}" -ne 1 ]; then
  echo "[basewire-pis] ERROR: failed to download staged bundle" >&2
  exit 1
fi

echo "[basewire-pis] Verifying bundle SHA-256..."
echo "${BUNDLE_SHA256}  ${WORKDIR}/bundle.tar.gz" | sha256sum -c -

echo "[basewire-pis] Installing basewire binaries, systemd unit, and drop-ins..."
mkdir -p /opt/cni/bin /usr/local/bin /etc/systemd/system /etc/systemd/network /etc/sysctl.d /etc/basewire /etc/cni/net.d
tar -xzpf "${WORKDIR}/bundle.tar.gz" -C / --no-same-owner

chmod 0755 /opt/cni/bin/basewire /usr/local/bin/basewire-agent
chmod 0755 /usr/local/lib/basewire/run-agent.sh
chmod 0644 /etc/systemd/system/basewire-agent.service \
           /etc/systemd/network/10-basewire.link \
           /etc/sysctl.d/99-basewire.conf

echo "[basewire-pis] Verifying installed binary SHA-256 checksums..."
echo "${CNI_BIN_SHA256}  /opt/cni/bin/basewire" | sha256sum -c -
echo "${AGENT_BIN_SHA256}  /usr/local/bin/basewire-agent" | sha256sum -c -

# Ensure pristine image state (never start the agent or leave live conflist/IPAM state on the build VM).
rm -rf /run/basewire /var/lib/basewire /etc/cni/net.d/10-basewire.conflist /var/log/basewire-cni.log /var/log/basewire-cni.log.1

cat > /etc/basewire/baked-image.json <<EOF
{
  "bakedBy": "basewire-pis",
  "pisVersion": "${PIS_VERSION}",
  "startupMode": "${STARTUP_MODE}",
  "cniSha256": "${CNI_BIN_SHA256}",
  "agentSha256": "${AGENT_BIN_SHA256}"
}
EOF
chmod 0644 /etc/basewire/baked-image.json

systemctl daemon-reload
if [ "${STARTUP_MODE}" = "systemd" ]; then
  systemctl unmask basewire-agent.service
  systemctl enable basewire-agent.service
else
  systemctl disable basewire-agent.service
  # A unit in /etc cannot be masked in place; keep the same unit bytes in /usr/lib.
  mkdir -p /usr/lib/systemd/system
  mv /etc/systemd/system/basewire-agent.service /usr/lib/systemd/system/basewire-agent.service
  systemctl mask basewire-agent.service
fi

echo "[basewire-pis] Successfully baked basewire (${PIS_VERSION}, ${STARTUP_MODE}) into node image."
