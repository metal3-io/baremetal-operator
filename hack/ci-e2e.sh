#!/usr/bin/env bash

# -----------------------------------------------------------------------------
# Description: This script sets up the environment and runs E2E tests for the
#              BMO project. It uses either vbmc or sushy-tools based on
#              the BMC_PROTOCOL environment variable.
#              Supported protocols are: ipmi, redfish, redfish-virtualmedia,
#              fake and fixture.
#              VBMC is used for ipmi and sushy-tools for both redfish protocols.
#              fixture uses BMO's fixture provisioner, with no Ironic or VMs.
#              fake uses Ironic with the sushy-tools fake driver and fake-IPA
#              instead of VMs. It is meant for the scalability tests and runs
#              only those by default. The number of hosts is set with
#              SCALABILITY_NUM_HOSTS.
#              By default, redfish-virtualmedia will be used.
# Usage:       export BMC_PROTOCOL="redfish"  # Or "ipmi", "redfish-virtualmedia", "fake" or "fixture"
#              ./ci-e2e.sh
# -----------------------------------------------------------------------------

set -eux

REPO_ROOT=$(realpath "$(dirname "${BASH_SOURCE[0]}")/..")

cd "${REPO_ROOT}" || exit 1

"${REPO_ROOT}"/hack/check-e2e.sh

BMC_PROTOCOL="${BMC_PROTOCOL:-"redfish-virtualmedia"}"
BMO_E2E_FAKE="false"
if [[ "${BMC_PROTOCOL}" == "redfish" ]] || [[ "${BMC_PROTOCOL}" == "redfish-virtualmedia" ]]; then
  export BMO_E2E_EMULATOR="sushy-tools"
elif [[ "${BMC_PROTOCOL}" == "fake" ]]; then
  export BMO_E2E_EMULATOR="sushy-tools"
  BMO_E2E_FAKE="true"
elif [[ "${BMC_PROTOCOL}" == "ipmi" ]]; then
  export BMO_E2E_EMULATOR="vbmc"
elif [[ "${BMC_PROTOCOL}" == "fixture" ]]; then
  export BMO_E2E_EMULATOR="fixture"
else
  echo "FATAL: Invalid BMC protocol specified: ${BMC_PROTOCOL}"
  exit 1
fi

echo "BMC_PROTOCOL=${BMC_PROTOCOL}"
echo "BMO_E2E_EMULATOR=${BMO_E2E_EMULATOR}"

FAKE_IPA_CONTAINER="fake-ipa"

# Gather artifacts/logs on exit, including when setup or tests fail.
collect_artifacts() {
  set +e
  mkdir -p "${REPO_ROOT}/test/e2e/_artifacts"
  if [[ "${BMO_E2E_FAKE}" == "true" ]]; then
    local containers_dir="${REPO_ROOT}/test/e2e/_artifacts/logs/containers"
    mkdir -p "${containers_dir}"
    for name in "${FAKE_IPA_CONTAINER}" vbmctl-sushy-tools vbmctl-sushy-tools-e2e; do
      docker logs "${name}" > "${containers_dir}/${name}.log" 2>&1
    done
    docker rm -f "${FAKE_IPA_CONTAINER}"
  fi
  if [[ "${BMO_E2E_EMULATOR}" != "fixture" ]]; then
    local logs_dir="${REPO_ROOT}/test/e2e/_artifacts/logs"
    mkdir -p "${logs_dir}/qemu"
    sudo cp -r /var/log/libvirt/qemu/. "${logs_dir}/qemu/"
    sudo chown -R "${USER}:${USER}" "${logs_dir}/qemu"
  fi
  tar --directory "${REPO_ROOT}/test/e2e/" -czf "${REPO_ROOT}/artifacts-e2e-${BMO_E2E_EMULATOR}-${BMC_PROTOCOL}.tar.gz" _artifacts
}
trap collect_artifacts EXIT

# Same steps as .github/workflows/e2e-fixture-test.yml: the whole suite against
# the fixture provisioner, with no Ironic, BMC emulators or VMs.
if [[ "${BMO_E2E_EMULATOR}" == "fixture" ]]; then
  unset GINKGO_FOCUS GINKGO_SKIP GINKGO_LABEL_FILTER
  export PATH="/usr/local/go/bin:${PATH}"
  "${REPO_ROOT}/hack/e2e/ensure_go.sh"
  # CAPI test framework uses kubectl in the background
  "${REPO_ROOT}/hack/e2e/ensure_kubectl.sh"
  IMG=quay.io/metal3-io/baremetal-operator IMG_TAG=e2e make docker
  E2E_CONF_FILE="${REPO_ROOT}/test/e2e/config/fixture.yaml" GINKGO_NODES=1 GINKGO_TIMEOUT=30m make test-e2e
  exit
fi

export E2E_CONF_FILE="${REPO_ROOT}/test/e2e/config/ironic.yaml"
if [[ "${BMO_E2E_FAKE}" == "true" ]]; then
  # There are no VMs with fake hardware. The suite still needs a BMC config
  # with an entry per Ginkgo node, but the scalability tests do not use it.
  export E2E_BMCS_CONF_FILE="${REPO_ROOT}/test/e2e/config/bmcs-redfish.yaml"
else
  export E2E_BMCS_CONF_FILE="${REPO_ROOT}/test/e2e/config/bmcs-${BMC_PROTOCOL}.yaml"
fi

VBMC_IMAGE="${VBMC_IMAGE:-quay.io/metal3-io/vbmc}"
SUSHY_EMULATOR_IMAGE="${SUSHY_EMULATOR_IMAGE:-quay.io/metal3-io/sushy-tools:latest}"
SUSHY_EMULATOR_PORT="${SUSHY_EMULATOR_PORT:-8000}"

if [[ "${BMO_E2E_FAKE}" == "true" ]]; then
  # Fake hardware can only run the specs that do not need a real VM, and the
  # scalability specs are serial.
  export GINKGO_LABEL_FILTER="${GINKGO_LABEL_FILTER:-scalability}"
  export GINKGO_NODES="${GINKGO_NODES:-1}"
  # Used for both the fake systems below and the tests. Keep the default in
  # sync with defaultScalabilityHosts in test/e2e/scalability_test.go.
  export SCALABILITY_NUM_HOSTS="${SCALABILITY_NUM_HOSTS:-10}"
  # BMO with the scalability settings, and Ironic that accepts plain HTTP from
  # fake-IPA.
  export BMO_KUSTOMIZATION="${BMO_KUSTOMIZATION:-../../config/overlays/e2e-scalability}"
  export IRONIC_KUSTOMIZATION="${IRONIC_KUSTOMIZATION:-data/ironic-standalone-operator/ironic/overlays/e2e-fake}"
fi

# Default to the required tests.
export GINKGO_LABEL_FILTER="${GINKGO_LABEL_FILTER:-required}"

# Compatibility: the project-infra Jenkins job still selects the upgrade tests
# via GINKGO_FOCUS. Map it to the optional label filter.
# TODO: Remove once the Jenkins job no longer passes GINKGO_FOCUS.
GINKGO_FOCUS="${GINKGO_FOCUS:-}"
case "${GINKGO_FOCUS,,}" in
  *upgrade*)
    export GINKGO_LABEL_FILTER="optional"
    unset GINKGO_FOCUS
    ;;
esac

# The optional tier (upgrade tests) creates its own clusters, so the default
# management cluster must not deploy Ironic/BMO/cert-manager.
case "${GINKGO_LABEL_FILTER,,}" in
  *optional*)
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

# Generate a self-signed TLS certificate for the image server using openssl.
# Since the certificate is self-signed, the same file is used both as the
# server certificate (by the image server) and as the trusted CA (by
# Ironic's ramdisk-downloader init container), so that the IPA
# kernel/ramdisk can be downloaded over HTTPS instead of plain HTTP.
IMAGE_SERVER_CERTS_DIR="${REPO_ROOT}/test/e2e/certs"
mkdir -p "${IMAGE_SERVER_CERTS_DIR}"
export IMAGE_SERVER_TLS_CERT_FILE="${IMAGE_SERVER_CERTS_DIR}/tls.crt"
export IMAGE_SERVER_TLS_KEY_FILE="${IMAGE_SERVER_CERTS_DIR}/tls.key"
if [[ -f "${IMAGE_SERVER_TLS_CERT_FILE}" ]] && [[ -f "${IMAGE_SERVER_TLS_KEY_FILE}" ]]; then
  echo "Reusing existing TLS certificate/key in ${IMAGE_SERVER_CERTS_DIR}"
else
  openssl req -x509 -newkey rsa:4096 -nodes -days 365 -subj "/CN=${IP_ADDRESS}" \
    -addext "subjectAltName = IP:${IP_ADDRESS}" \
    -out "${IMAGE_SERVER_TLS_CERT_FILE}" -keyout "${IMAGE_SERVER_TLS_KEY_FILE}"
  # chown the cert/key files to UID 101 (container user)
  sudo chown 101 "${IMAGE_SERVER_TLS_KEY_FILE}"
  sudo chown 101 "${IMAGE_SERVER_TLS_CERT_FILE}"
fi

# Static nginx configuration adding an HTTPS listener (see
# test/e2e/config/nginx-tls.conf) alongside the default plain-HTTP one, mounted
# into the image server container together with the certificate/key above via
# spec.imageServer.extraMounts/extraPorts in vbmctl.yaml.tmpl.
export IMAGE_SERVER_NGINX_CONF_FILE="${REPO_ROOT}/test/e2e/config/nginx-tls.conf"

IRSO_TRUSTED_CA_DIR="${REPO_ROOT}/test/e2e/data/ironic-standalone-operator/components/trusted-ca"
cp "${IMAGE_SERVER_TLS_CERT_FILE}" "${IRSO_TRUSTED_CA_DIR}/ca.crt"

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

if [[ "${BMO_E2E_FAKE}" == "true" ]]; then
  # Where the scalability tests point the BMHs: the address and port that
  # sushy-tools serves the fake systems on.
  export SCALABILITY_BMC_ENDPOINT="${IP_ADDRESS}:${BMO_E2E_LISTEN_PORT}"
fi

# Image server variables
CIRROS_VERSION="0.6.2"
SYSRESCUE_VERSION="11.00"
IMAGE_FILE="cirros-${CIRROS_VERSION}-x86_64-disk.img"
ISO_FILE="systemrescue-${SYSRESCUE_VERSION}-amd64.iso"
export IMAGE_CHECKSUM="c8fc807773e5354afe61636071771906"
export IMAGE_URL="https://${IP_ADDRESS}/${IMAGE_FILE}"
export IMAGE_DIR="${REPO_ROOT}/test/e2e/images"
mkdir -p "${IMAGE_DIR}"

cache_image() {
    wget --no-verbose -P "${IMAGE_DIR}/" "$@"
}

## Download disk images
if [[ ! -f "${IMAGE_DIR}/${IMAGE_FILE}" ]]; then
    cache_image https://download.cirros-cloud.net/"${CIRROS_VERSION}/${IMAGE_FILE}"
fi
# The live-ISO spec is skipped for BMCs without ISO support, so there is no
# need to download the ISO for the redfish and ipmi protocols.
NEED_ISO="true"
if [[ "${BMC_PROTOCOL}" == "redfish" ]] || [[ "${BMC_PROTOCOL}" == "ipmi" ]] || [[ "${BMO_E2E_FAKE}" == "true" ]]; then
    NEED_ISO="false"
fi
if [[ "${NEED_ISO}" == "true" ]] && [[ ! -f "${IMAGE_DIR}/${ISO_FILE}" ]]; then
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

# Run fake-IPA, the fake Ironic Python Agent, on the host network. It listens
# for power state notifications from the sushy-tools fake driver (port 9999) and
# then acts as the agent of the fake host: it looks up and heartbeats to Ironic.
launch_fake_ipa() {
  local ironic_ip="${IRONIC_PROVISIONING_IP:-192.168.222.2}"
  local ironic_port="${IRONIC_PROVISIONING_PORT:-6385}"
  local ironic_url="https://${ironic_ip}:${ironic_port}"
  local fake_ipa_image="${FAKE_IPA_IMAGE:-quay.io/metal3-io/fake-ipa@sha256:d78c01f57c2aeff84cb25a2496e84029d8988fd46f1fa1a5e087b9e73f44e23c}"
  local fake_ipa_dir="${REPO_ROOT}/test/e2e/config/fake-ipa"

  mkdir -p "${fake_ipa_dir}"
  # FAKE_IPA_ADVERTISE_ADDRESS_IP is the address Ironic uses to reach the
  # agent. That is this host, on the bridge of the libvirt network.
  cat > "${fake_ipa_dir}/config.py" << EOF
FAKE_IPA_API_URL = "${ironic_url}"
FAKE_IPA_INSPECTION_CALLBACK_URL = "${ironic_url}/v1/continue_inspection"
FAKE_IPA_ADVERTISE_ADDRESS_IP = "${IP_ADDRESS}"
FAKE_IPA_REDFISH_URL = "http://${IP_ADDRESS}:${BMO_E2E_LISTEN_PORT}"
FAKE_IPA_INSECURE = True
FAKE_IPA_MIN_BOOT_TIME = 20
FAKE_IPA_MAX_BOOT_TIME = 30
EOF

  docker rm -f "${FAKE_IPA_CONTAINER}" 2> /dev/null || true
  docker run -d --net host --name "${FAKE_IPA_CONTAINER}" \
    -v "${fake_ipa_dir}:/root/cert:ro" \
    -e CONFIG=/root/cert/config.py \
    "${fake_ipa_image}"
}

if [[ "${CI_E2E_SKIP_SETUP,,}" != "true" ]]; then
  # shellcheck disable=SC2016
  envsubst '${BMO_E2E_EMULATOR},${IP_ADDRESS},${BMO_E2E_IMAGE},${BMO_E2E_LISTEN_PORT},${IMAGE_DIR},${IMAGE_SERVER_TLS_CERT_FILE},${IMAGE_SERVER_TLS_KEY_FILE},${IMAGE_SERVER_NGINX_CONF_FILE}' < \
    "${REPO_ROOT}/test/e2e/config/vbmctl.yaml.tmpl" > \
    "${REPO_ROOT}/test/e2e/config/vbmctl.yaml"
  VBMCTL_CONFIG="${REPO_ROOT}/test/e2e/config/vbmctl.yaml"
  if [[ "${BMO_E2E_FAKE}" == "true" ]]; then
    # No VMs: the BMHs point to fake Redfish systems.
    VBMCTL_CONFIG="${REPO_ROOT}/test/e2e/config/vbmctl-fake.yaml"
    export SUSHY_FAKE_CONFIG="${REPO_ROOT}/test/e2e/config/sushy-fake.conf"
    "${REPO_ROOT}/hack/e2e/generate_sushy_fake_config.sh" \
      "${SCALABILITY_NUM_HOSTS}" "${IP_ADDRESS}" "${BMO_E2E_LISTEN_PORT}" "${SUSHY_FAKE_CONFIG}"
    # shellcheck disable=SC2016
    envsubst '${BMO_E2E_IMAGE},${SUSHY_FAKE_CONFIG},${IMAGE_DIR},${IMAGE_SERVER_TLS_CERT_FILE},${IMAGE_SERVER_TLS_KEY_FILE},${IMAGE_SERVER_NGINX_CONF_FILE}' < \
      "${REPO_ROOT}/test/e2e/config/vbmctl-fake.yaml.tmpl" > "${VBMCTL_CONFIG}"
  fi

  # Clean up any leftover VMs/networks/containers from a previous run before
  # provisioning a fresh lab.
  ./bin/vbmctl -c "${VBMCTL_CONFIG}" delete bml 2>/dev/null || true

  # Create VMs to act as BMHs in the tests and the libvirt network. Create
  # also image server and E2E emulator containers.
  ./bin/vbmctl -c "${VBMCTL_CONFIG}" create bml
fi

# Start fake-IPA also when the setup is skipped: collect_artifacts removes it on
# every exit, while the rest of the lab is kept.
if [[ "${BMO_E2E_FAKE}" == "true" ]]; then
  launch_fake_ipa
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

# Generate ssh key pair for verifying provisioned BMHs
if [[ ! -f "${IMAGE_DIR}/ssh_testkey" ]]; then
  ssh-keygen -t ed25519 -f "${IMAGE_DIR}/ssh_testkey" -q -N ""
fi
pub_ssh_key=$(cut -d " " -f "1,2" "${IMAGE_DIR}/ssh_testkey.pub")

# Build an ISO image with baked ssh key
# See https://www.system-rescue.org/scripts/sysrescue-customize/
# We use the systemrescue ISO and their script for customizing it.
if [[ "${NEED_ISO}" == "true" ]] && [[ ! -f "${IMAGE_DIR}/sysrescue-out.iso" ]]; then
  pushd "${IMAGE_DIR}"
  # Pin the customization script to the same release as ISO_FILE above, so the
  # recipe format cannot drift from the ISO it customizes.
  wget --no-verbose -O sysrescue-customize "https://gitlab.com/systemrescue/systemrescue-sources/-/raw/${SYSRESCUE_VERSION}/airootfs/usr/share/sysrescue/bin/sysrescue-customize?inline=false"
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
export ISO_IMAGE_URL="https://${IP_ADDRESS}/sysrescue-out.iso"

# Generate credentials
BMO_OVERLAYS=(
  "${REPO_ROOT}/config/overlays/e2e"
  "${REPO_ROOT}/config/overlays/e2e-release-0.12"
  "${REPO_ROOT}/config/overlays/e2e-release-0.13"
  "${REPO_ROOT}/config/overlays/e2e-release-0.14"
  "${REPO_ROOT}/config/overlays/e2e-release-0.15"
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

# Run the e2e tests
make test-e2e
