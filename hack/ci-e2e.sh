#!/usr/bin/env bash

# -----------------------------------------------------------------------------
# Description: This script sets up the environment and runs E2E tests for the
#              BMO project. It uses either vbmc or sushy-tools based on
#              the BMC_PROTOCOL environment variable.
#              Supported protocols are: ipmi, redfish and redfish-virtualmedia.
#              VBMC is used for ipmi and sushy-tools for both redfish protocols.
#              By default, redfish-virtualmedia will be used.
# Usage:       export BMC_PROTOCOL="redfish"  # Or "ipmi" or "redfish-virtualmedia"
#              ./ci-e2e.sh
# -----------------------------------------------------------------------------

set -euxo pipefail

REPO_ROOT=$(realpath "$(dirname "${BASH_SOURCE[0]}")/..")

cd "${REPO_ROOT}" || exit 1

"${REPO_ROOT}"/hack/check-e2e.sh

BMC_PROTOCOL="${BMC_PROTOCOL:-"redfish-virtualmedia"}"
if [[ "${BMC_PROTOCOL}" == "redfish" ]] || [[ "${BMC_PROTOCOL}" == "redfish-virtualmedia" ]]; then
  export BMO_E2E_EMULATOR="sushy-tools"
elif [[ "${BMC_PROTOCOL}" == "ipmi" ]]; then
  export BMO_E2E_EMULATOR="vbmc"
else
  echo "FATAL: Invalid BMC protocol specified: ${BMC_PROTOCOL}"
  exit 1
fi

echo "BMC_PROTOCOL=${BMC_PROTOCOL}"
echo "BMO_E2E_EMULATOR=${BMO_E2E_EMULATOR}"

export E2E_CONF_FILE="${REPO_ROOT}/test/e2e/config/ironic.yaml"
export E2E_BMCS_CONF_FILE="${REPO_ROOT}/test/e2e/config/bmcs-${BMC_PROTOCOL}.yaml"

VBMC_IMAGE="${VBMC_IMAGE:-quay.io/metal3-io/vbmc}"
SUSHY_EMULATOR_IMAGE="${SUSHY_EMULATOR_IMAGE:-quay.io/metal3-io/sushy-tools:latest}"
SUSHY_EMULATOR_PORT="${SUSHY_EMULATOR_PORT:-8000}"

# Default to the required tests.
export GINKGO_LABEL_FILTER="${GINKGO_LABEL_FILTER:-required}"

# TODO: Get rid of this by passing GINKGO_LABEL_FILTER straight from project-infra.
GINKGO_FOCUS="${GINKGO_FOCUS:-}"
case "${GINKGO_FOCUS,,}" in
  *upgrade*)
    export GINKGO_LABEL_FILTER="optional"
    unset GINKGO_FOCUS
    export DEPLOY_IRONIC="false"
    export DEPLOY_BMO="false"
    export DEPLOY_CERT_MANAGER="false"
    export GINKGO_NODES=1
    ;;
esac

# Set CI_E2E_SKIP_INSTALLATION/CI_E2E_SKIP_BUILDING/CI_E2E_SKIP_SETUP to "true"
# (case-insensitive) to skip that stage when re-running this script.
CI_E2E_SKIP_INSTALLATION="${CI_E2E_SKIP_INSTALLATION:-false}"
CI_E2E_SKIP_BUILDING="${CI_E2E_SKIP_BUILDING:-false}"
CI_E2E_SKIP_SETUP="${CI_E2E_SKIP_SETUP:-false}"

# Ensure common requirements are installed before proceeding with the setup and tests
ensure_requirements() {
  "${REPO_ROOT}/hack/e2e/ensure_go.sh"
  "${REPO_ROOT}/hack/e2e/ensure_htpasswd.sh"
  # CAPI test framework uses kubectl in the background
  "${REPO_ROOT}/hack/e2e/ensure_kubectl.sh"
  "${REPO_ROOT}/hack/e2e/ensure_yq.sh"

  sudo apt-get update
  sudo apt-get install -y libvirt-dev pkg-config gettext-base curl
}

# Build binaries required for the tests
build_binaries() {
  # Build the container image with e2e tag (used in tests)
  IMG=quay.io/metal3-io/baremetal-operator IMG_TAG=e2e make docker

  # Build vbmctl
  make build-vbmctl
  sudo setcap cap_net_admin+epi ./bin/vbmctl
}

# Ensure requirements are installed
export PATH="/usr/local/go/bin:${PATH}"
if [[ "${CI_E2E_SKIP_INSTALLATION,,}" != "true" ]]; then
  ensure_requirements
fi

# Increase inotify limits to prevent "too many open files" errors.
# Kind nodes (Docker containers running systemd) consume inotify resources heavily.
# See: https://cluster-api.sigs.k8s.io/user/troubleshooting#cluster-api-with-docker----too-many-open-files
sudo sysctl fs.inotify.max_user_watches=1048576
sudo sysctl fs.inotify.max_user_instances=8192

# Build binaries required for the tests
if [[ "${CI_E2E_SKIP_BUILDING,,}" != "true" ]]; then
  build_binaries
fi

# This IP is defined by the network we created above. It is sushy-tools / image
# server endpoint, not ironic.
export IP_ADDRESS="192.168.222.1"

# E2E emulator configuration variables
if [[ "${BMO_E2E_EMULATOR}" == "vbmc" ]]; then
  export BMO_E2E_IMAGE="${VBMC_IMAGE}"
  export BMO_E2E_LISTEN_PORT="0"
elif [[ "${BMO_E2E_EMULATOR}" == "sushy-tools" ]]; then
  export BMO_E2E_IMAGE="${SUSHY_EMULATOR_IMAGE}"
  export BMO_E2E_LISTEN_PORT="${SUSHY_EMULATOR_PORT}"
else
  echo "FATAL: Invalid e2e emulator specified: ${BMO_E2E_EMULATOR}"
  exit 1
fi

# Image server variables
CIRROS_VERSION="0.6.2"
SYSRESCUE_VERSION="11.00"
IMAGE_FILE="cirros-${CIRROS_VERSION}-x86_64-disk.img"
ISO_FILE="systemrescue-${SYSRESCUE_VERSION}-amd64.iso"
export IMAGE_CHECKSUM="c8fc807773e5354afe61636071771906"
export IMAGE_URL="http://${IP_ADDRESS}/${IMAGE_FILE}"
export IMAGE_DIR="${REPO_ROOT}/test/e2e/images"
mkdir -p "${IMAGE_DIR}"

cache_image() {
    wget --no-verbose -P "${IMAGE_DIR}/" "$@"
}

## Download disk images
if [[ ! -f "${IMAGE_DIR}/${IMAGE_FILE}" ]]; then
    cache_image https://download.cirros-cloud.net/"${CIRROS_VERSION}/${IMAGE_FILE}"
fi
if [[ ! -f "${IMAGE_DIR}/${ISO_FILE}" ]]; then
    wget --no-verbose -O "${IMAGE_DIR}/${ISO_FILE}" https://sourceforge.net/projects/systemrescuecd/files/sysresccd-x86/"${SYSRESCUE_VERSION}"/"${ISO_FILE}"/download
fi

## Download IPA (Ironic Python Agent) image
# Ironic IPA downloader is configured to use this local image in the tests.
# This saves time, especially during ironic upgrade tests and also
# gives us early failure in case there is some issue downloading it.
IPA_FILE="ipa-centos9-master.tar.gz"
if [[ ! -f "${IMAGE_DIR}/${IPA_FILE}" ]]; then
    cache_image https://tarballs.opendev.org/openstack/ironic-python-agent/dib/"${IPA_FILE}"
fi

if [[ "${CI_E2E_SKIP_SETUP,,}" != "true" ]]; then
  # shellcheck disable=SC2016
  envsubst '${BMO_E2E_EMULATOR},${IP_ADDRESS},${BMO_E2E_IMAGE},${BMO_E2E_LISTEN_PORT},${IMAGE_DIR}' < \
    "${REPO_ROOT}/test/e2e/config/vbmctl.yaml.tmpl" > \
    "${REPO_ROOT}/test/e2e/config/vbmctl.yaml"

  # Create VMs to act as BMHs in the tests and the libvirt network. Create
  # also image server and E2E emulator containers.
  ./bin/vbmctl -c "${REPO_ROOT}/test/e2e/config/vbmctl.yaml" create bml
fi

# Wait for the sushy-tools BMC emulator to become reachable on the provisioning
# IP. sushy-tools may start before the provisioning bridge IP is assigned,
# failing to bind ("Cannot assign requested address"). If Ironic later tries to
# register a BMH before the emulator is listening it fails with
# "Connection refused", which surfaces much later as an opaque BMH registration
# error. Poll the Redfish endpoint, restarting the container if needed, and fail
# loudly if it never comes up
wait_for_sushy_tools() {
  local redfish_url="http://${IP_ADDRESS}:${BMO_E2E_LISTEN_PORT}/redfish/v1/"
  local container attempts=0 max_attempts=30

  # Detect the sushy-tools container name (vbmctl may name it with or without an
  # "-e2e" suffix depending on version), so the restart is not silently skipped.
  for name in vbmctl-sushy-tools vbmctl-sushy-tools-e2e; do
    if docker inspect "${name}" &>/dev/null; then
      container="${name}"
      break
    fi
  done
  if [[ -z "${container:-}" ]]; then
    echo "ERROR: sushy-tools BMC emulator container not found" >&2
    docker ps -a --format '{{.Names}}' | grep -i sushy >&2 || true
    return 1
  fi

  echo "Waiting for sushy-tools (${container}) to serve ${redfish_url}..."
  while (( attempts < max_attempts )); do
    if curl -sSf --connect-timeout 3 --max-time 5 "${redfish_url}" > /dev/null; then
      echo "sushy-tools is reachable."
      return 0
    fi
    # After every 5 attempts, restart to recover from the bind race.
    attempts=$((attempts + 1))
    if (( attempts < max_attempts && attempts % 5 == 0 )); then
      echo "sushy-tools not reachable yet; restarting ${container} to pick up the bridge IP..."
      docker restart "${container}" || true
    fi
    sleep 2
  done

  echo "ERROR: sushy-tools did not become reachable at ${redfish_url}" >&2
  docker logs --tail 50 "${container}" >&2 || true
  return 1
}

# Need to do some extra setup for the vbmc emulator
if [[ "${BMO_E2E_EMULATOR}" == "vbmc" ]] && [[ "${CI_E2E_SKIP_SETUP,,}" != "true" ]]; then
  readarray -t BMCS < <(yq e -o=j -I=0 '.[]' "${E2E_BMCS_CONF_FILE}")
  for bmc in "${BMCS[@]}"; do
    address=$(echo "${bmc}" | jq -r '.address')
    hostName=$(echo "${bmc}" | jq -r '.name')
    vbmc_port="${address##*:}"
    "${REPO_ROOT}/tools/bmh_test/vm2vbmc.sh" "${hostName}" "${vbmc_port}" "${IP_ADDRESS}"
  done
elif [[ "${BMO_E2E_EMULATOR}" == "sushy-tools" ]]; then
  wait_for_sushy_tools
fi

OCI_PUBLIC_REGISTRY="vbmctl-oci-registry-public-e2e"
OCI_PRIVATE_REGISTRY="vbmctl-oci-registry-private-e2e"
OCI_AUTH_DIR=""

# Invoked through the EXIT trap set in setup_oci_registries.
# shellcheck disable=SC2317
cleanup_oci_registries() {
  docker rm -f "${OCI_PUBLIC_REGISTRY}" "${OCI_PRIVATE_REGISTRY}" >/dev/null 2>&1 || true
  if [[ -n "${OCI_AUTH_DIR}" ]]; then
    rm -r "${OCI_AUTH_DIR}"
  fi
}

setup_oci_registries() {
  local registry_image="docker.io/library/registry@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373"
  local oras_image="ghcr.io/oras-project/oras@sha256:96ef3b6ddc71d8a6b7bcdae517f6b696bcb4f8abac4ea62beec1ee482f433a83"
  local disk_format public_status private_status private_ref private_digest

  disk_format="$(qemu-img info --output=json "${IMAGE_DIR}/${IMAGE_FILE}" | jq -r '.format')"
  if [[ "${disk_format}" != "raw" && "${disk_format}" != "qcow2" ]]; then
    echo "ERROR: Unsupported OCI test image format: ${disk_format}" >&2
    return 1
  fi

  OCI_AUTH_DIR="$(mktemp -d)"
  trap cleanup_oci_registries EXIT

  # The registry password must not appear in CI shell traces or process arguments.
  set +x
  export OCI_REGISTRY_USER="e2euser"
  OCI_REGISTRY_PASSWORD="$(uuidgen)"
  export OCI_REGISTRY_PASSWORD
  htpasswd -Bbn "${OCI_REGISTRY_USER}" "${OCI_REGISTRY_PASSWORD}" > "${OCI_AUTH_DIR}/htpasswd"
  set -x

  docker rm -f "${OCI_PUBLIC_REGISTRY}" "${OCI_PRIVATE_REGISTRY}" >/dev/null 2>&1 || true
  docker run -d --name "${OCI_PUBLIC_REGISTRY}" -p "${IP_ADDRESS}:5000:5000" "${registry_image}"
  docker run -d --name "${OCI_PRIVATE_REGISTRY}" -p "${IP_ADDRESS}:5001:5000" \
    -e REGISTRY_AUTH=htpasswd \
    -e REGISTRY_AUTH_HTPASSWD_REALM=bmo-e2e \
    -e REGISTRY_AUTH_HTPASSWD_PATH=/auth/htpasswd \
    -v "${OCI_AUTH_DIR}/htpasswd:/auth/htpasswd:ro" "${registry_image}"

  for ((attempt = 0; attempt < 30; attempt++)); do
    public_status="$(curl -s -o /dev/null -w '%{http_code}' "http://${IP_ADDRESS}:5000/v2/" || true)"
    private_status="$(curl -s -o /dev/null -w '%{http_code}' "http://${IP_ADDRESS}:5001/v2/" || true)"
    if [[ "${public_status}" == "200" && "${private_status}" == "401" ]]; then
      break
    fi
    sleep 1
  done
  if [[ "${public_status}" != "200" || "${private_status}" != "401" ]]; then
    echo "ERROR: OCI test registries did not become ready" >&2
    docker logs "${OCI_PUBLIC_REGISTRY}" >&2 || true
    docker logs "${OCI_PRIVATE_REGISTRY}" >&2 || true
    return 1
  fi

  export OCI_PUBLIC_IMAGE_URL="oci://${IP_ADDRESS}:5000/bmo-e2e/cirros:${CIRROS_VERSION}"
  docker run --rm --network host -w /images -v "${IMAGE_DIR}:/images:ro" "${oras_image}" \
    push --no-tty --plain-http --artifact-type application/vnd.metal3.disk-image \
    --annotation "disktype=${disk_format}" \
    "${IP_ADDRESS}:5000/bmo-e2e/cirros:${CIRROS_VERSION}" \
    "${IMAGE_FILE}:application/octet-stream"

  private_ref="${IP_ADDRESS}:5001/bmo-e2e/cirros:${CIRROS_VERSION}"
  set +x
  printf '%s' "${OCI_REGISTRY_PASSWORD}" | docker run --rm -i --network host -w /images \
    -v "${IMAGE_DIR}:/images:ro" "${oras_image}" push --no-tty --plain-http \
    --artifact-type application/vnd.metal3.disk-image --annotation "disktype=${disk_format}" \
    --username "${OCI_REGISTRY_USER}" --password-stdin \
    "${private_ref}" "${IMAGE_FILE}:application/octet-stream"
  private_digest="$(printf '%s' "${OCI_REGISTRY_PASSWORD}" | docker run --rm -i --network host \
    "${oras_image}" manifest fetch --descriptor --plain-http \
    --username "${OCI_REGISTRY_USER}" --password-stdin "${private_ref}" | \
    jq -er '.digest | select(test("^sha256:[0-9a-f]{64}$"))')"
  set -x
  export OCI_PRIVATE_IMAGE_URL="oci://${IP_ADDRESS}:5001/bmo-e2e/cirros@${private_digest}"
}

setup_oci_registries

# Generate ssh key pair for verifying provisioned BMHs
if [[ ! -f "${IMAGE_DIR}/ssh_testkey" ]]; then
  ssh-keygen -t ed25519 -f "${IMAGE_DIR}/ssh_testkey" -q -N ""
fi
pub_ssh_key=$(cut -d " " -f "1,2" "${IMAGE_DIR}/ssh_testkey.pub")

# Build an ISO image with baked ssh key
# See https://www.system-rescue.org/scripts/sysrescue-customize/
# We use the systemrescue ISO and their script for customizing it.
if [[ ! -f "${IMAGE_DIR}/sysrescue-out.iso" ]];then
  pushd "${IMAGE_DIR}"
  wget --no-verbose -O sysrescue-customize "https://gitlab.com/systemrescue/systemrescue-sources/-/raw/main/airootfs/usr/share/sysrescue/bin/sysrescue-customize?inline=false"
  chmod +x sysrescue-customize

  mkdir -p recipe/iso_add/sysrescue.d
  # Reference: https://www.system-rescue.org/manual/Configuring_SystemRescue/
  cat << EOF > recipe/iso_add/sysrescue.d/90-config.yaml
---
global:
    nofirewall: true
sysconfig:
    authorized_keys:
        "test@example.com": "${pub_ssh_key}"
EOF

  ./sysrescue-customize --auto --recipe-dir recipe --source "${ISO_FILE}" --dest=sysrescue-out.iso
  popd
fi
export ISO_IMAGE_URL="http://${IP_ADDRESS}/sysrescue-out.iso"

# Generate credentials
BMO_OVERLAYS=(
  "${REPO_ROOT}/config/overlays/e2e"
  "${REPO_ROOT}/config/overlays/e2e-release-0.12"
  "${REPO_ROOT}/config/overlays/e2e-release-0.13"
  "${REPO_ROOT}/config/overlays/e2e-release-0.14"
)

IRONIC_USERNAME="$(uuidgen)"
IRONIC_PASSWORD="$(uuidgen)"

# These must be exported so that envsubst can pick them up below
export IRONIC_USERNAME
export IRONIC_PASSWORD

for overlay in "${BMO_OVERLAYS[@]}"; do
  echo "${IRONIC_USERNAME}" > "${overlay}/ironic-username"
  echo "${IRONIC_PASSWORD}" > "${overlay}/ironic-password"
done

IRSO_IRONIC_AUTH_DIR="${REPO_ROOT}/test/e2e/data/ironic-standalone-operator/components/basic-auth"
echo "${IRONIC_USERNAME}" > "${IRSO_IRONIC_AUTH_DIR}/ironic-username"
echo "${IRONIC_PASSWORD}" > "${IRSO_IRONIC_AUTH_DIR}/ironic-password"

if [[ "${CI_E2E_SKIP_SETUP,,}" != "true" ]]; then
  # shellcheck disable=SC2016
  SSH_PUB_KEY_CONTENT="${pub_ssh_key}" envsubst '${SSH_PUB_KEY_CONTENT}' < \
    "${REPO_ROOT}/test/e2e/data/ironic-standalone-operator/ironic/base/ironic.yaml.tmpl" > \
    "${REPO_ROOT}/test/e2e/data/ironic-standalone-operator/ironic/base/ironic.yaml"
fi

# We need to gather artifacts/logs before exiting also if there are errors
set +e

# Run the e2e tests
make test-e2e
test_status="$?"

LOGS_DIR="${REPO_ROOT}/test/e2e/_artifacts/logs"
mkdir -p "${LOGS_DIR}/qemu"
sudo cp -r /var/log/libvirt/qemu/. "${LOGS_DIR}/qemu/"
sudo chown -R "${USER}:${USER}" "${LOGS_DIR}/qemu"

# Collect all artifacts
tar --directory test/e2e/ -czf "artifacts-e2e-${BMO_E2E_EMULATOR}-${BMC_PROTOCOL}.tar.gz" _artifacts

exit "${test_status}"
