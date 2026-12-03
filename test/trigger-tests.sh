#!/bin/bash

scriptdir=$(dirname "$0")
topdir=${scriptdir}/..

source "${scriptdir}/env.sh" || exit 1

# Check if exactly 2 arguments are supplied
if [ "$#" -ne 2 ]; then
  echo "Error: Exactly 2 arguments are required."
  echo "Usage: $0 <PRIVATE_SPLUNK_OPERATOR_IMAGE> <PRIVATE_SPLUNK_ENTERPRISE_IMAGE>"
  exit 1
fi

# Assign arguments to variables
PRIVATE_SPLUNK_OPERATOR_IMAGE="$1"
PRIVATE_SPLUNK_ENTERPRISE_IMAGE="$2"

rc=$(which go)
if [ -z "$rc" ]; then
  echo "go is not installed or in the PATH. Exiting..."
  exit 1
fi

rc=$(which ginkgo)
if [ -z "$rc" ]; then
  echo "ginkgo is not installed or in the PATH. Installing..."
  go install -mod=mod github.com/onsi/ginkgo/v2/ginkgo@$(go list -m -f '{{.Version}}' github.com/onsi/ginkgo/v2)
fi

echo "Running test using number of nodes: ${NUM_NODES}"
echo "Running test using these images: ${PRIVATE_SPLUNK_OPERATOR_IMAGE} and ${PRIVATE_SPLUNK_ENTERPRISE_IMAGE}..."


for legacy in TEST_FOCUS TEST_TO_SKIP TEST_REGEX SKIP_REGEX; do
  if [[ -n "${!legacy:-}" ]]; then
    echo "ERROR: ${legacy} is no longer supported. Use TEST_LABELS with a Ginkgo label-filter expression instead." >&2
    exit 2
  fi
done

if [[ -z "${TEST_LABELS:-}" ]]; then
  echo "ERROR: TEST_LABELS is required. Example: TEST_LABELS=\"e2e-pr && c3\"." >&2
  exit 2
fi

LABEL_FILTER="${TEST_LABELS}"
echo "Running tests with --label-filter :: ${LABEL_FILTER}"

TEST_SUITE_DIR="${topdir}/test/"
if [[ -n "${TEST_SUITE:-}" ]]; then
  case "${TEST_SUITE}" in
    test/*) ;;
    *) echo "ERROR: TEST_SUITE must be a directory inside test/." >&2; exit 2 ;;
  esac
  TEST_ROOT="$(cd "${topdir}/test" && pwd -P)" || exit 2
  TEST_SUITE_DIR="$(cd "${topdir}/${TEST_SUITE}" && pwd -P)" || exit 2
  case "${TEST_SUITE_DIR}/" in
    "${TEST_ROOT}/"*) ;;
    *) echo "ERROR: TEST_SUITE escapes test/." >&2; exit 2 ;;
  esac
fi

# Used only for log lines and the JUnit report filename below.
TEST_TO_RUN="${TEST_LABELS}"

# Set variables
export CLUSTER_PROVIDER="${CLUSTER_PROVIDER}"
case ${CLUSTER_PROVIDER} in
    "eks")
        if [[ -z "${ENTERPRISE_LICENSE_LOCATION}" ]]; then
          echo "License path not set. Changing to default"
          export ENTERPRISE_LICENSE_LOCATION="${ENTERPRISE_LICENSE_S3_PATH}"
        fi

        if [[ -z "${TEST_BUCKET}" ]]; then
          echo "Data bucket not set. Changing to default"
          export TEST_BUCKET="${TEST_S3_BUCKET}"
        fi

        if [[ -z "${TEST_INDEXES_S3_BUCKET}" ]]; then
          echo "Test bucket not set. Changing to default"
          export TEST_INDEXES_S3_BUCKET="${INDEXES_S3_BUCKET}"
        fi

        if [[ -z "${S3_REGION}" ]]; then
          echo "S3 Region not set. Changing to default"
          export S3_REGION="${AWS_S3_REGION}"
        fi
        ;;
    "azure")
        if [[ -z "${ENTERPRISE_LICENSE_LOCATION}" ]]; then
          echo "License path not set. Changing to default"
          export ENTERPRISE_LICENSE_LOCATION="${AZURE_ENTERPRISE_LICENSE_PATH}"
        fi

        if [[ -z "${TEST_CONTAINER}" ]]; then
          echo "Data container not set. Changing to default"
          export TEST_CONTAINER="${AZURE_TEST_CONTAINER}"
        fi

        if [[ -z "${INDEXES_CONTAINER}" ]]; then
          echo "Test container not set. Changing to default"
          export INDEXES_CONTAINER="${AZURE_INDEXES_CONTAINER}"
        fi

        if [[ -z "${REGION}" ]]; then
          echo "Azure Region not set. Changing to default"
          export REGION="${AZURE_REGION}"
        fi

        if [[ -z "${STORAGE_ACCOUNT}" ]]; then
          echo "Azure Storage account not set. Changing to default"
          export STORAGE_ACCOUNT="${AZURE_STORAGE_ACCOUNT}"
        fi

        if [[ -z "${STORAGE_ACCOUNT_KEY}" ]]; then
          echo "Azure Storage account key not set. Changing to default"
          export STORAGE_ACCOUNT_KEY="${AZURE_STORAGE_ACCOUNT_KEY}"
        fi
        ;;
    "gcp")
        if [[ -z "${GCP_ENTERPRISE_LICENSE_LOCATION}" ]]; then
          echo "License path not set. Changing to default"
          export ENTERPRISE_LICENSE_LOCATION="${GCP_ENTERPRISE_LICENSE_LOCATION}"
        fi
        if [[ -z "${ENTERPRISE_LICENSE_LOCATION}" ]]; then
          echo "License path not set. Changing to default"
          export ENTERPRISE_LICENSE_LOCATION="${ENTERPRISE_LICENSE_S3_PATH}"
        fi

        if [[ -z "${TEST_BUCKET}" ]]; then
          echo "Data bucket not set. Changing to default"
          export TEST_BUCKET="${TEST_S3_BUCKET}"
        fi

        if [[ -z "${TEST_INDEXES_S3_BUCKET}" ]]; then
          echo "Test bucket not set. Changing to default"
          export TEST_INDEXES_S3_BUCKET="${INDEXES_S3_BUCKET}"
        fi

        if [[ -z "${S3_REGION}" ]]; then
          echo "S3 Region not set. Changing to default"
          export S3_REGION="${AWS_S3_REGION}"
        fi
        ;;
    "kraken")
        # Kraken provides a vCluster — KUBECONFIG is already set by the caller.
        # AppFramework tests that need cloud storage should set TEST_BUCKET,
        # TEST_INDEXES_S3_BUCKET, ENTERPRISE_LICENSE_LOCATION, and S3_REGION
        # directly in the workflow via secrets/vars; defaults below are fallbacks.
        if [[ -z "${ENTERPRISE_LICENSE_LOCATION}" ]]; then
          echo "License path not set. Changing to default"
          export ENTERPRISE_LICENSE_LOCATION="${ENTERPRISE_LICENSE_S3_PATH}"
        fi

        if [[ -z "${TEST_BUCKET}" ]]; then
          echo "Data bucket not set. Changing to default"
          export TEST_BUCKET="${TEST_S3_BUCKET}"
        fi

        if [[ -z "${TEST_INDEXES_S3_BUCKET}" ]]; then
          echo "Test bucket not set. Changing to default"
          export TEST_INDEXES_S3_BUCKET="${INDEXES_S3_BUCKET}"
        fi

        if [[ -z "${S3_REGION}" ]]; then
          echo "S3 Region not set. Changing to default"
          export S3_REGION="${AWS_S3_REGION}"
        fi
        ;;
esac


if [[ -z "${CLUSTER_NODES}" ]]; then
    echo "Test Cluster Nodes Not Set in Environment Variables. Changing to env.sh value"
    export CLUSTER_NODES="${NUM_NODES}"
fi
if [[ -z "${DEBUG}" ]]; then
  echo "DEBUG not set. Changing to default"
  export DEBUG="${DEBUG_RUN}"
fi

# Always set telemetry test to true before running tests
echo "Setting telemetry test to true"
kubectl patch configmap splunk-operator-manager-telemetry -n splunk-operator --type merge -p '{"data":{"status":"{\"test\":\"true\",\"lastTransmission\":\"\"}"}}'

TIMESTAMP=$(date +%Y%m%d-%H%M%S)
REPORT_LABEL=$(printf '%s' "${TEST_TO_RUN:-all}" | tr ' /,' '_' | tr -s '_' | tr -cd '[:alnum:]_.-')
RUN_ID="${CI_PIPELINE_ID:-${CI_JOB_ID:-}}"
REPORT_FILENAME="report-junit-${TIMESTAMP}${RUN_ID:+-${RUN_ID}}-${REPORT_LABEL:-all}.xml"

# Suite-level timeouts are set programmatically via sc.Timeout in each suite's
# TestBasic function (see test/testenv/timeouts.go). The --timeout flag below
# acts only as a CLI-level safety net; per-suite sc.Timeout values take precedence.
TEST_TIMEOUT="${TEST_TIMEOUT:-225m}"

ginkgo_cmd=(
  ginkgo
  run
  "--junit-report=${REPORT_FILENAME}"
  "--output-dir=$(pwd)"
  -v
  --keep-going
  --trace
  -r
  "--timeout=${TEST_TIMEOUT}"
  "-nodes=${CLUSTER_NODES}"
  "--label-filter=${LABEL_FILTER}"
  --output-interceptor-mode=none
  --cover
)

# Smoke-tagged runs (tier:e2e-pr) should stop each suite at its first failure
# instead of burning the remaining NodeTimeout budget on specs that share the
# now-broken cluster state. TEST_LABELS is a Ginkgo label-filter expression, so
# match tier:e2e-pr only as a positive token -- a plain substring check would
# also fire on a negated override like "tier:e2e-full && !tier:e2e-pr". Strip
# grouping parens first so a negated-and-grouped override such as
# "!(tier:e2e-pr)" is still recognized by the negation check below.
NORMALIZED_LABELS="${TEST_LABELS//[()]/}"
if [[ "${NORMALIZED_LABELS}" =~ (^|[^![:alnum:]_])tier:e2e-pr($|[^[:alnum:]_]) ]] && \
   [[ ! "${NORMALIZED_LABELS}" =~ !\ *tier:e2e-pr ]]; then
  ginkgo_cmd+=(--fail-fast)
fi

ginkgo_cmd+=(
  "${TEST_SUITE_DIR}"
  --
  "-commit-hash=${COMMIT_HASH}"
  "-operator-image=${PRIVATE_SPLUNK_OPERATOR_IMAGE}"
  "-splunk-image=${PRIVATE_SPLUNK_ENTERPRISE_IMAGE}"
  "-cluster-wide=${CLUSTER_WIDE}"
  "-job-id=${CI_JOB_ID:-}"
)

if [ -n "${JOB_SPLUNK_UPGRADE_IMAGE:-}" ]; then
  private_splunk_upgrade_image="$(SPLUNK_ENTERPRISE_IMAGE="${JOB_SPLUNK_UPGRADE_IMAGE}" bash "${topdir}/test/get-private-registry-enterprise.sh")" || exit $?
  ginkgo_cmd+=("-splunk-upgrade-image=${private_splunk_upgrade_image}")
fi

printf '%q ' "${ginkgo_cmd[@]}"
echo
"${ginkgo_cmd[@]}"
