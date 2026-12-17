#!/bin/bash
# This is script is defined as the following:
# 1 - We declare the required environment variables
# 2 - Has the functions defined
# 3 - Setup the environment and run the tests by using the appropriated functions

set -e

# Env vars
echo "GIT_WORKSPACE=$GIT_WORKSPACE"
if [ "$GIT_WORKSPACE" = "" ]; then
    echo "GIT_WORKSPACE variable not defined. Should be the root of the source code. Example GIT_WORKSPACE=/home/dev/git/data-science-pipelines-operator" && exit 1
fi

CLEAN_INFRA=false
SKIP_DEPLOY=false
SKIP_CLEANUP=false
SETUP_ONLY=false
K8SAPISERVERHOST=""
DSPA_NAMESPACE="test-dspa"
DSPA_NAME="test-dspa"
DSPA_EXTERNAL_NAMESPACE="dspa-ext"
DSPA_EXTERNAL_NAME="dspa-ext"
DSPA_K8S_NAMESPACE="test-k8s-dspa"
DSPA_K8S_NAME="test-k8s-dspa"
DSPA_MLFLOW_NAMESPACE="test-dspa-mlflow"
RUSTFS_NAMESPACE="test-rustfs"
MARIADB_NAMESPACE="test-mariadb"
POSTGRESQL_NAMESPACE="test-postgresql"
POSTGRESQL_HOST="postgresql.${POSTGRESQL_NAMESPACE}.svc.cluster.local"
DSPA_POSTGRESQL_NAMESPACE="test-dspa-postgresql"
DSPA_POSTGRESQL_NAME="test-dspa-postgresql"
PYPISERVER_NAMESPACE="test-pypiserver"
CERT_MANAGER_NAMESPACE="cert-manager"
ARGO_NAMESPACE="argo"
ARGO_VERSION="v3.6.7"
DEPLOY_EXTERNAL_ARGO=false
MODULAR=false
LEGACY_SERVICE_MONITOR_UID=""
AWF_MANAGEMENT_STATE="Managed"
DSPA_DEPLOY_WAIT_TIMEOUT="300"
INTEGRATION_TESTS_DIR="${GIT_WORKSPACE}/tests"
DSPA_PATH="${GIT_WORKSPACE}/tests/resources/dspa-lite.yaml"
DSPA_EXTERNAL_PATH="${GIT_WORKSPACE}/tests/resources/dspa-external-lite.yaml"
DSPA_K8S_PATH="${GIT_WORKSPACE}/tests/resources/dspa-k8s.yaml"
DSPA_MLFLOW_PATH="${GIT_WORKSPACE}/tests/resources/dspa-mlflow-lite.yaml"
DSPA_CUSTOM_SERVICE_ACCOUNTS_NAMESPACE="test-dspa-custom-sa"
DSPA_CUSTOM_SERVICE_ACCOUNTS_PATH="${GIT_WORKSPACE}/tests/resources/dspa-custom-service-accounts.yaml"
DSPA_POSTGRESQL_PATH="${GIT_WORKSPACE}/tests/resources/dspa-postgresql.yaml"
DSPA_MLFLOW_NAME="test-dspa-mlflow"
MLFLOW_NAMESPACE="${MLFLOW_NAMESPACE:-opendatahub}"
MLFLOW_CA_BUNDLE_NAME="${MLFLOW_CA_BUNDLE_NAME:-mlflow-ca-bundle}"
MLFLOW_CA_BUNDLE_KEY="${MLFLOW_CA_BUNDLE_KEY:-ca-bundle.crt}"
MLFLOW_TLS_SECRET_NAME="${MLFLOW_TLS_SECRET_NAME:-mlflow-tls}"
MLFLOW_TLS_SECRET_CERT_KEY="${MLFLOW_TLS_SECRET_CERT_KEY:-tls.crt}"
DSP_TESTS_IMAGE_TAG="${DSP_TESTS_IMAGE_TAG:-master}"
DSP_TESTS_IMAGE="${DSP_TESTS_IMAGE:-quay.io/opendatahub/ds-pipelines-tests:${DSP_TESTS_IMAGE_TAG}}"
TESTS_SCRIPT_DIR="${GIT_WORKSPACE}/.github/scripts/tests"
CONFIG_DIR="${GIT_WORKSPACE}/config"
RESOURCES_DIR_CRD="${GIT_WORKSPACE}/.github/resources"
OPERATOR_NS="${OPERATOR_NS:-opendatahub}"
OPENDATAHUB_NAMESPACE="$OPERATOR_NS"
RESOURCES_DIR_PYPI="${GIT_WORKSPACE}/.github/resources/pypiserver/base"
ENDPOINT_TYPE="service"
DSPO_IMAGE_REF="${DSPO_IMAGE_REF:-}"
CONTAINER_CLI="${CONTAINER_CLI:-docker}"
RUN_PKG_UPLOADER_IN_CONTAINER="${RUN_PKG_UPLOADER_IN_CONTAINER:-true}"
MLFLOW_ONLY="${MLFLOW_ONLY:-false}"
MLFLOW_TEST_LABEL="${MLFLOW_TEST_LABEL:-${TEST_LABEL:-MLflow}}"

get_dspo_image() {
  if [ ! -z "$DSPO_IMAGE_REF" ]; then
    echo $DSPO_IMAGE_REF
  else
    if [ -z "$REGISTRY_ADDRESS" ]; then
      # this function is called by `IMG=$(get_dspo_image)` that captures the standard output of get_dspo_image
      set -x
      echo "REGISTRY_ADDRESS variable not defined."
      exit 1
    fi
    local image="${REGISTRY_ADDRESS}/data-science-pipelines-operator"
    echo $image
  fi
}

apply_crd() {
  echo "---------------------------------"
  echo "# Apply OCP CRDs"
  echo "---------------------------------"
  kubectl apply -f ${RESOURCES_DIR_CRD}/crds
  kubectl apply -f "${CONFIG_DIR}/crd/external/route.openshift.io_routes.yaml"
}

build_image() {
  IMG=$(get_dspo_image)
  echo "---------------------------------"
  echo "Building image: $IMG"
  echo "---------------------------------"
  ( cd $GIT_WORKSPACE && make podman-build -e IMG="$IMG" )
}

create_opendatahub_namespace() {
  echo "---------------------------------"
  echo "Create operator namespace: $OPERATOR_NS"
  echo "---------------------------------"
  kubectl get namespace $OPENDATAHUB_NAMESPACE >/dev/null 2>&1 || \
  kubectl create namespace $OPENDATAHUB_NAMESPACE
}

create_argo_namespace() {
  echo "---------------------------------"
  echo "Create Argo namespace"
  echo "---------------------------------"
  kubectl get namespace $ARGO_NAMESPACE >/dev/null 2>&1 || \
  kubectl create namespace $ARGO_NAMESPACE
}

deploy_argo_lite() {
  if [ "$MODULAR" = true ]; then
    return
  fi
  echo "---------------------------------"
  echo "Deploy Argo Lite"
  echo "---------------------------------"
  ( cd "$GIT_WORKSPACE" && make kustomize )
  ( cd "${GIT_WORKSPACE}/.github/resources/argo-lite" && \
    "${GIT_WORKSPACE}/bin/kustomize" edit set namespace "$OPERATOR_NS" && \
    kubectl apply -k . )
}

seed_legacy_service_monitor_owner() {
  # Keep the legacy owner live until the module adopts the existing monitor.
  # An owner reference to a nonexistent CR could be removed by garbage collection.
  local fixture_dir="${GIT_WORKSPACE}/.github/resources/aipipelines"
  kubectl apply -f "${fixture_dir}/legacy-datasciencecluster-crd.yaml"
  kubectl wait crd/datascienceclusters.datasciencecluster.opendatahub.io --for=condition=Established --timeout=60s
  kubectl create -f "${fixture_dir}/legacy-datasciencecluster.yaml"
  local dsc_uid
  dsc_uid=$(kubectl get datascienceclusters.datasciencecluster.opendatahub.io default-dsc -o jsonpath='{.metadata.uid}')
  test -n "$dsc_uid"

  kubectl apply -f "${fixture_dir}/legacy-datasciencepipelines-crd.yaml"
  kubectl wait crd/datasciencepipelines.components.platform.opendatahub.io --for=condition=Established --timeout=60s
  kubectl create -f "${fixture_dir}/legacy-datasciencepipelines.yaml"
  kubectl patch datasciencepipelines.components.platform.opendatahub.io default-datasciencepipelines \
    --type=merge \
    -p "{\"metadata\":{\"ownerReferences\":[{\"apiVersion\":\"datasciencecluster.opendatahub.io/v2\",\"kind\":\"DataScienceCluster\",\"name\":\"default-dsc\",\"uid\":\"${dsc_uid}\",\"controller\":true,\"blockOwnerDeletion\":true}]}}"

  local legacy_uid
  legacy_uid=$(kubectl get datasciencepipelines.components.platform.opendatahub.io default-datasciencepipelines -o jsonpath='{.metadata.uid}')
  test -n "$legacy_uid"
  kubectl -n "$OPENDATAHUB_NAMESPACE" patch servicemonitor data-science-pipelines-operator-service-monitor \
    --type=merge \
    -p "{\"metadata\":{\"ownerReferences\":[{\"apiVersion\":\"components.platform.opendatahub.io/v1alpha1\",\"kind\":\"DataSciencePipelines\",\"name\":\"default-datasciencepipelines\",\"uid\":\"${legacy_uid}\",\"controller\":true,\"blockOwnerDeletion\":true}]}}"
  local monitor_owner_uid
  monitor_owner_uid=$(kubectl -n "$OPENDATAHUB_NAMESPACE" get servicemonitor data-science-pipelines-operator-service-monitor -o jsonpath='{.metadata.ownerReferences[0].uid}')
  if [ "$monitor_owner_uid" != "$legacy_uid" ]; then
    echo "ServiceMonitor was not seeded with the legacy DataSciencePipelines owner" >&2
    return 1
  fi
  LEGACY_SERVICE_MONITOR_UID=$(kubectl -n "$OPENDATAHUB_NAMESPACE" get servicemonitor data-science-pipelines-operator-service-monitor -o jsonpath='{.metadata.uid}')
  test -n "$LEGACY_SERVICE_MONITOR_UID"
}

enable_aipipelines_module() {
  if [ "$MODULAR" != true ]; then
    return
  fi
  if [ "$TARGET" = kind ]; then
    seed_legacy_service_monitor_owner
  fi
  # Fail on an existing singleton/handshake: these tests own their fixtures.
  kubectl wait crd/aipipelines.components.platform.opendatahub.io --for=condition=Established --timeout=60s
  ( cd "$GIT_WORKSPACE" && make kustomize )
  # Only the handshake ConfigMap is namespaced; AIPipelines is cluster-scoped.
  ( cd "${GIT_WORKSPACE}/.github/resources/aipipelines" && \
    "${GIT_WORKSPACE}/bin/kustomize" edit add patch --kind ConfigMap --name odh-aipipelines-config \
      --patch "[{\"op\":\"replace\",\"path\":\"/metadata/namespace\",\"value\":\"${OPERATOR_NS}\"}]" && \
    kubectl create -k . )
  kubectl set env -n "$OPENDATAHUB_NAMESPACE" deployment/data-science-pipelines-operator-controller-manager \
    DSPO_ENABLEAIPIPELINESMODULECONTROLLER=true \
    APPLICATIONS_NAMESPACE="$OPENDATAHUB_NAMESPACE" \
    DSPO_ARGOWORKFLOWSCONTROLLERS='{"managementState":"Removed"}'
  # The conflicting legacy setting proves that the module spec takes priority.
  kubectl rollout status -n "$OPENDATAHUB_NAMESPACE" deployment/data-science-pipelines-operator-controller-manager --timeout=300s
  kubectl wait aipipelines/default-aipipelines --for=condition=Ready=true --timeout=300s
  kubectl wait aipipelines/default-aipipelines --for=condition=ProvisioningSucceeded=true --timeout=300s
  if [ "$TARGET" = kind ]; then
    kubectl wait aipipelines/default-aipipelines --for=condition=MonitoringReady=true --timeout=300s
    kubectl wait datasciencepipelines.components.platform.opendatahub.io/default-datasciencepipelines --for=delete --timeout=60s
    local module_uid monitor_uid monitor_owner_uid monitor_owner_kind monitor_owner_name monitor_owner_controller
    module_uid=$(kubectl get aipipelines default-aipipelines -o jsonpath='{.metadata.uid}')
    monitor_uid=$(kubectl -n "$OPENDATAHUB_NAMESPACE" get servicemonitor data-science-pipelines-operator-service-monitor -o jsonpath='{.metadata.uid}')
    monitor_owner_uid=$(kubectl -n "$OPENDATAHUB_NAMESPACE" get servicemonitor data-science-pipelines-operator-service-monitor -o jsonpath='{.metadata.ownerReferences[0].uid}')
    monitor_owner_kind=$(kubectl -n "$OPENDATAHUB_NAMESPACE" get servicemonitor data-science-pipelines-operator-service-monitor -o jsonpath='{.metadata.ownerReferences[0].kind}')
    monitor_owner_name=$(kubectl -n "$OPENDATAHUB_NAMESPACE" get servicemonitor data-science-pipelines-operator-service-monitor -o jsonpath='{.metadata.ownerReferences[0].name}')
    monitor_owner_controller=$(kubectl -n "$OPENDATAHUB_NAMESPACE" get servicemonitor data-science-pipelines-operator-service-monitor -o jsonpath='{.metadata.ownerReferences[0].controller}')
    test -n "$module_uid"
    if [ "$monitor_uid" != "$LEGACY_SERVICE_MONITOR_UID" ] ||
       [ "$monitor_owner_uid" != "$module_uid" ] ||
       [ "$monitor_owner_kind" != AIPipelines ] ||
       [ "$monitor_owner_name" != default-aipipelines ] ||
       [ "$monitor_owner_controller" != true ]; then
      echo "ServiceMonitor was not adopted by AIPipelines/default-aipipelines" >&2
      return 1
    fi
  fi
}

deploy_argo_external() {
  echo "---------------------------------"
  echo "Deploy External Argo"
  echo "---------------------------------"
  kubectl apply -n "$ARGO_NAMESPACE" -f https://github.com/argoproj/argo-workflows/releases/download/"$ARGO_VERSION"/install.yaml
  echo "---------------------------------"
  echo "Configure Argo executor to run as non-root"
  echo "---------------------------------"
  PATCH_JSON=$(python3 -c '
import json
executor = json.dumps({
    "imagePullPolicy": "IfNotPresent",
    "securityContext": {
        "runAsNonRoot": True,
        "runAsUser": 65532,
        "allowPrivilegeEscalation": False,
        "capabilities": {"drop": ["ALL"]},
        "seccompProfile": {"type": "RuntimeDefault"}
    }
})
print(json.dumps({"data": {"executor": executor}}))
')
  kubectl patch configmap workflow-controller-configmap -n "$ARGO_NAMESPACE" --type=merge -p "$PATCH_JSON"
  # Temporary workaround: KFP opens its artifact-store client before applying the
  # mounted custom CA bundle. Make it discoverable at process startup for BYO Argo
  # workflow pods. Remove this after KFP fixes that initialization ordering.
  WORKFLOW_DEFAULTS_PATCH=$(python3 -c '
import json
workflow_defaults = """spec:
  templateDefaults:
    container:
      env:
        - name: SSL_CERT_DIR
          value: /kfp/certs:/etc/ssl/certs:/etc/pki/tls/certs
"""
print(json.dumps({"data": {"workflowDefaults": workflow_defaults}}))
')
  kubectl patch configmap workflow-controller-configmap -n "$ARGO_NAMESPACE" --type=merge -p "$WORKFLOW_DEFAULTS_PATCH"
  kubectl rollout restart deployment/workflow-controller -n "$ARGO_NAMESPACE"
  kubectl rollout status deployment/workflow-controller -n "$ARGO_NAMESPACE" --timeout=120s
}

deploy_dspo() {
  IMG=$(get_dspo_image)
  echo "---------------------------------"
  echo "Deploying DSPO: $IMG"
  echo "---------------------------------"
  ( cd $GIT_WORKSPACE && make deploy -e IMG="$IMG" OPERATOR_NS="$OPERATOR_NS" )
}

deploy_dspo_kind() {
  IMG=$(get_dspo_image)
  echo "---------------------------------"
  echo "Push DSPO Image and Deploying DSPO on Kind: $IMG"
  echo "---------------------------------"
  ( cd $GIT_WORKSPACE && make podman-push -e IMG="$IMG" )
  ( cd $GIT_WORKSPACE && make deploy-kind -e IMG="$IMG" OPERATOR_NS="$OPERATOR_NS" )
}

deploy_rustfs() {
  local fixture_path="${GIT_WORKSPACE}/.github/resources/rustfs"
  if [ "${1:-}" = "kind" ]; then
    fixture_path="${fixture_path}/kind"
  fi
  echo "---------------------------------"
  echo "Create RustFS Namespace"
  echo "---------------------------------"
  kubectl create namespace $RUSTFS_NAMESPACE
  echo "---------------------------------"
  echo "Deploy RustFS S3 fixture"
  echo "---------------------------------"
  kubectl -n "$RUSTFS_NAMESPACE" apply -k "$fixture_path"
}

deploy_mariadb() {
  echo "---------------------------------"
  echo "Create MariaDB Namespace"
  echo "---------------------------------"
  kubectl create namespace $MARIADB_NAMESPACE
  echo "---------------------------------"
  echo "Deploy MariaDB"
  echo "---------------------------------"
  ( cd "${GIT_WORKSPACE}/.github/resources/mariadb" && kubectl -n $MARIADB_NAMESPACE apply -k . )
}

# Deploys PostgreSQL with a server certificate signed by a CA generated for
# this run. The DSPA namespace gets the CA and the pipeline role's password.
deploy_postgresql() {
  echo "---------------------------------"
  echo "Create PostgreSQL Namespaces"
  echo "---------------------------------"
  kubectl create namespace "$POSTGRESQL_NAMESPACE"
  kubectl get namespace "$DSPA_POSTGRESQL_NAMESPACE" >/dev/null 2>&1 || \
  kubectl create namespace "$DSPA_POSTGRESQL_NAMESPACE"
  echo "---------------------------------"
  echo "Generate PostgreSQL TLS certificates"
  echo "---------------------------------"
  local certs_dir
  certs_dir="$(mktemp -d)"
  openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj "/CN=DSPO PostgreSQL test CA" \
    -addext "basicConstraints=critical,CA:TRUE" -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -keyout "$certs_dir/ca.key" -out "$certs_dir/ca.crt"
  openssl req -newkey rsa:2048 -nodes -subj "/CN=${POSTGRESQL_HOST}" \
    -keyout "$certs_dir/tls.key" -out "$certs_dir/tls.csr"
  cat > "$certs_dir/server.ext" <<EXT
basicConstraints=CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
subjectAltName=DNS:${POSTGRESQL_HOST},DNS:postgresql.${POSTGRESQL_NAMESPACE}.svc,DNS:postgresql.${POSTGRESQL_NAMESPACE},DNS:postgresql
EXT
  openssl x509 -req -in "$certs_dir/tls.csr" -CA "$certs_dir/ca.crt" -CAkey "$certs_dir/ca.key" \
    -CAcreateserial -days 2 -extfile "$certs_dir/server.ext" -out "$certs_dir/tls.crt"
  kubectl create secret tls postgresql-tls -n "$POSTGRESQL_NAMESPACE" \
    --cert="$certs_dir/tls.crt" --key="$certs_dir/tls.key"
  kubectl create configmap postgresql-ca -n "$DSPA_POSTGRESQL_NAMESPACE" \
    --from-file=ca.crt="$certs_dir/ca.crt"
  rm -rf "$certs_dir"
  echo "---------------------------------"
  echo "Deploy PostgreSQL"
  echo "---------------------------------"
  kubectl -n "$POSTGRESQL_NAMESPACE" apply -k "${GIT_WORKSPACE}/.github/resources/postgresql"
  local pipelines_password
  pipelines_password="$(kubectl get secret postgresql-credentials -n "$POSTGRESQL_NAMESPACE" \
    -o jsonpath='{.data.pipelines-password}' | base64 -d)"
  kubectl create secret generic postgresql-credentials -n "$DSPA_POSTGRESQL_NAMESPACE" \
    --from-literal=password="$pipelines_password"
}

wait_for_postgresql() {
  echo "---------------------------------"
  echo "Wait for PostgreSQL"
  echo "---------------------------------"
  kubectl wait -n "$POSTGRESQL_NAMESPACE" --timeout=180s --for=condition=Available=true deployment postgresql
}

verify_postgresql_requires_tls() {
  echo "---------------------------------"
  echo "Verify PostgreSQL rejects plaintext connections"
  echo "---------------------------------"
  if kubectl exec -n "$POSTGRESQL_NAMESPACE" deployment/postgresql -- /bin/sh -c \
    'PGPASSWORD="$PIPELINES_PASSWORD" psql "host=127.0.0.1 dbname=pipelines user=pipelines sslmode=disable" \
    -Atc "SELECT 1"' >/dev/null 2>&1; then
    echo "PostgreSQL accepted a plaintext TCP connection" >&2
    return 1
  fi

  kubectl exec -n "$POSTGRESQL_NAMESPACE" deployment/postgresql -- /bin/sh -c \
    'PGPASSWORD="$PIPELINES_PASSWORD" psql "host=127.0.0.1 dbname=pipelines user=pipelines sslmode=require" \
    -Atc "SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()"' | grep -qx t
}

deploy_pypi_server() {
  echo "---------------------------------"
  echo "Create Pypiserver Namespace"
  echo "---------------------------------"
  kubectl create namespace $PYPISERVER_NAMESPACE
  echo "---------------------------------"
  echo "Deploy pypi-server"
  echo "---------------------------------"
  ( cd "${GIT_WORKSPACE}/.github/resources/pypiserver/base" && kubectl -n $PYPISERVER_NAMESPACE apply -k . )
}

deploy_cert_manager() {
  echo "---------------------------------"
  echo "Create Cert Manager Namespace"
  echo "---------------------------------"
  kubectl get namespace $CERT_MANAGER_NAMESPACE >/dev/null 2>&1 || \
  kubectl create namespace $CERT_MANAGER_NAMESPACE
  echo "---------------------------------"
  echo "Deploy Cert Manager"
  echo "---------------------------------"
  ( kubectl apply -f https://github.com/cert-manager/cert-manager/releases/latest/download/cert-manager.yaml )
  kubectl wait -n "$CERT_MANAGER_NAMESPACE" --timeout=180s \
    --for=condition=Available deployments --all
}

configure_kind_service_ca() {
  local namespace="$1"
  local dspa_name="$2"
  local resources_dir="${GIT_WORKSPACE}/.github/resources/cert-manager"
  local ca_secret="dspa-service-ca-${dspa_name}"

  echo "---------------------------------"
  echo "Configure cert-manager service CA for DSPA ${namespace}/${dspa_name}"
  echo "---------------------------------"
  export DSPA_SERVICE_CA_NAMESPACE="$namespace"
  export DSPA_SERVICE_CA_NAME="$dspa_name"
  envsubst < "${resources_dir}/service-ca.yaml.tmpl" | kubectl apply -f -
  kubectl wait -n "$namespace" --for=condition=Ready \
    "certificate/dspa-service-ca-${dspa_name}" --timeout=90s

  local service_ca
  service_ca="$(kubectl get secret "$ca_secret" -n "$namespace" \
    -o jsonpath='{.data.tls\.crt}' | base64 -d)"
  if [ -z "$service_ca" ]; then
    echo "Service CA certificate was empty in secret ${namespace}/${ca_secret}" >&2
    return 1
  fi
  kubectl create configmap openshift-service-ca.crt -n "$namespace" \
    --from-literal="service-ca.crt=${service_ca}" \
    --dry-run=client -o yaml | kubectl apply -f -

  envsubst < "${resources_dir}/service-certificates.yaml.tmpl" | kubectl apply -f -
  for cert in \
    "ds-pipelines-proxy-tls-${dspa_name}" \
    "ds-pipelines-envoy-proxy-tls-${dspa_name}" \
    "ds-pipeline-metadata-grpc-tls-certs-${dspa_name}"; do
    kubectl wait -n "$namespace" --for=condition=Ready "certificate/${cert}" --timeout=90s
  done
}

wait_for_dspo_dependencies() {
  echo "---------------------------------"
  echo "Wait for DSPO Dependencies"
  echo "---------------------------------"
  kubectl wait -n $OPENDATAHUB_NAMESPACE --timeout=60s --for=condition=Available=true deployment data-science-pipelines-operator-controller-manager
}

wait_for_dspo_redeploy() {
  echo "---------------------------------"
  echo "Wait for DSPO Redeploy"
  echo "---------------------------------"
  sleep_amount=10
  counter=0
  max_counter=20
  sleep $sleep_amount  # Initial sleep to allow for deployment to roll out new pod
  while [ $counter -lt $max_counter ]; do
    echo "Waiting for DSPO to redeploy, attempt $counter out of $max_counter..."
    num_pods=`kubectl get pods -n $OPENDATAHUB_NAMESPACE -l app.kubernetes.io/name=data-science-pipelines-operator --no-headers | wc -l`
    if [ $num_pods -eq 1 ]; then
      break
    fi
    counter=$((counter+1))
    sleep $sleep_amount
  done
  if [ $counter -eq $max_counter ]; then
    echo "Error:DSPO did not redeploy $(($counter * $sleep_amount)) seconds."
    exit 1
  fi
  echo "DSPO redeployed after $(($counter * $sleep_amount)) seconds."
}

wait_for_dependencies() {
  echo "---------------------------------"
  echo "Wait for Dependencies (RustFS, Mariadb, Pypi server)"
  echo "---------------------------------"
  kubectl wait -n $MARIADB_NAMESPACE --timeout=60s --for=condition=Available=true deployment mariadb
  kubectl wait -n $RUSTFS_NAMESPACE --timeout=300s --for=condition=Available=true deployment rustfs
  kubectl wait -n $PYPISERVER_NAMESPACE --timeout=60s --for=condition=Available=true deployment pypi-server
}

verify_mariadb_requires_tls() {
  echo "---------------------------------"
  echo "Verify MariaDB rejects plaintext connections"
  echo "---------------------------------"
  if kubectl exec -n "$MARIADB_NAMESPACE" deployment/mariadb -- /bin/sh -c \
    'MYSQL_PWD="$MYSQL_PASSWORD" mysql --protocol=TCP --skip-ssl \
    -h 127.0.0.1 -u "$MYSQL_USER" -e "SELECT 1"' >/dev/null 2>&1; then
    echo "MariaDB accepted a plaintext TCP connection" >&2
    return 1
  fi

  kubectl exec -n "$MARIADB_NAMESPACE" deployment/mariadb -- /bin/sh -c \
    'MYSQL_PWD="$MYSQL_PASSWORD" mysql --protocol=TCP \
    --ssl-ca=/.mariadb/certs/CAs/public.crt -h 127.0.0.1 \
    -u "$MYSQL_USER" -Nse "SHOW STATUS LIKE '\''Ssl_cipher'\''"' | \
    grep -Eq '^Ssl_cipher[[:space:]]+.+$'
}

upload_python_packages_to_pypi_server() {
  echo "---------------------------------"
  echo "Upload Python Packages to pypi-server"
  echo "---------------------------------"
  ( cd "${GIT_WORKSPACE}/.github/scripts/python_package_upload" && sh package_upload_run.sh)
}

create_dspa_namespace() {
  echo "---------------------------------"
  echo "Create DSPA Namespace"
  echo "---------------------------------"
  kubectl get namespace $DSPA_NAMESPACE >/dev/null 2>&1 || \
  kubectl create namespace $DSPA_NAMESPACE
}

create_namespace_dspa_external_connections() {
  echo "---------------------------------"
  echo "Create Namespace for DSPA with External connections"
  echo "---------------------------------"
  kubectl create namespace $DSPA_EXTERNAL_NAMESPACE
}

create_dspa_k8s_namespace() {
  echo "---------------------------------"
  echo "Create DSPA Namespace with Kubernetes Pipeline Storage"
  echo "---------------------------------"
  kubectl get namespace $DSPA_K8S_NAMESPACE >/dev/null 2>&1 || \
  kubectl create namespace $DSPA_K8S_NAMESPACE
}

create_dspa_mlflow_namespace() {
  echo "---------------------------------"
  echo "Create DSPA Namespace for MLflow-enabled DSPA"
  echo "---------------------------------"
  kubectl get namespace $DSPA_MLFLOW_NAMESPACE >/dev/null 2>&1 || \
  kubectl create namespace $DSPA_MLFLOW_NAMESPACE
}

copy_mlflow_ca_bundle() {
  echo "---------------------------------"
  echo "Copy MLflow CA bundle (${MLFLOW_CA_BUNDLE_NAME}) to ${DSPA_MLFLOW_NAMESPACE}"
  echo "---------------------------------"
  local ca_pem=""
  local ca_source=""
  local jsonpath_key=""
  if kubectl get configmap "${MLFLOW_CA_BUNDLE_NAME}" -n "${MLFLOW_NAMESPACE}" >/dev/null 2>&1; then
    jsonpath_key="${MLFLOW_CA_BUNDLE_KEY//./\\.}"
    ca_pem="$(kubectl get configmap "${MLFLOW_CA_BUNDLE_NAME}" -n "${MLFLOW_NAMESPACE}" \
      -o "jsonpath={.data.${jsonpath_key}}")"
    ca_source="${MLFLOW_NAMESPACE}/${MLFLOW_CA_BUNDLE_NAME}"
  elif kubectl get secret "${MLFLOW_TLS_SECRET_NAME}" -n "${MLFLOW_NAMESPACE}" >/dev/null 2>&1; then
    jsonpath_key="${MLFLOW_TLS_SECRET_CERT_KEY//./\\.}"
    ca_pem="$(kubectl get secret "${MLFLOW_TLS_SECRET_NAME}" -n "${MLFLOW_NAMESPACE}" \
      -o "jsonpath={.data.${jsonpath_key}}" | base64 -d)"
    ca_source="${MLFLOW_NAMESPACE}/${MLFLOW_TLS_SECRET_NAME} (${MLFLOW_TLS_SECRET_CERT_KEY})"
  else
    echo "Neither ConfigMap ${MLFLOW_CA_BUNDLE_NAME} nor Secret ${MLFLOW_TLS_SECRET_NAME} found in ${MLFLOW_NAMESPACE}" >&2
    exit 1
  fi
  if [ -z "${ca_pem}" ]; then
    echo "MLflow CA material from ${ca_source} is empty" >&2
    exit 1
  fi
  echo "Using MLflow CA from ${ca_source}"
  kubectl create configmap "${MLFLOW_CA_BUNDLE_NAME}" \
    --from-literal="${MLFLOW_CA_BUNDLE_KEY}=${ca_pem}" \
    -n "${DSPA_MLFLOW_NAMESPACE}" \
    --dry-run=client -o yaml | kubectl apply -f -
}

apply_mariadb_rustfs_secrets_configmaps_external_namespace() {
  echo "---------------------------------"
  echo "Apply MariaDB and RustFS Secrets and Configmaps in the External Namespace"
  echo "---------------------------------"
  ( cd "${GIT_WORKSPACE}/.github/resources/external-pre-reqs" && kubectl -n $DSPA_EXTERNAL_NAMESPACE apply -k . )
}

apply_pip_server_configmap() {
  echo "---------------------------------"
  echo "Apply PIP Server ConfigMap"
  echo "---------------------------------"
  for ns in $DSPA_NAMESPACE $DSPA_K8S_NAMESPACE $DSPA_MLFLOW_NAMESPACE $DSPA_CUSTOM_SERVICE_ACCOUNTS_NAMESPACE; do
    echo "Applying ConfigMap in namespace: $ns"
    ( cd "${GIT_WORKSPACE}/.github/resources/pypiserver/base" && kubectl apply -f "$RESOURCES_DIR_PYPI/nginx-tls-config.yaml" -n "$ns" )
  done
}

run_tests() {
  echo "---------------------------------"
  echo "Run tests"
  echo "---------------------------------"
  ( cd $GIT_WORKSPACE && make integrationtest OPERATOR_NS="$OPERATOR_NS" K8SAPISERVERHOST=${K8SAPISERVERHOST} DSPANAMESPACE=${DSPA_NAMESPACE} DSPAPATH=${DSPA_PATH} ENDPOINT_TYPE=${ENDPOINT_TYPE} INTTEST_AWF_MANAGEMENT_STATE=${AWF_MANAGEMENT_STATE} INTTEST_SKIP_DEPLOY=${SKIP_DEPLOY} INTTEST_SKIP_CLEANUP=${SKIP_CLEANUP} )
}

run_tests_external_argo() {
  echo "---------------------------------"
  echo "Run tests"
  echo "---------------------------------"
  ( cd $GIT_WORKSPACE && make integrationtest OPERATOR_NS="$OPERATOR_NS" K8SAPISERVERHOST=${K8SAPISERVERHOST} DSPANAMESPACE=${DSPA_NAMESPACE} DSPAPATH=${DSPA_PATH} ENDPOINT_TYPE=${ENDPOINT_TYPE} INTTEST_AWF_MANAGEMENT_STATE=${AWF_MANAGEMENT_STATE} INTTEST_SKIP_DEPLOY=${SKIP_DEPLOY} INTTEST_SKIP_CLEANUP=${SKIP_CLEANUP} )
}

run_tests_dspa_external_connections() {
  echo "---------------------------------"
  echo "Run tests for DSPA with External Connections"
  echo "---------------------------------"
  ( cd $GIT_WORKSPACE && make integrationtest OPERATOR_NS="$OPERATOR_NS" K8SAPISERVERHOST=${K8SAPISERVERHOST} DSPANAMESPACE=${DSPA_EXTERNAL_NAMESPACE} DSPAPATH=${DSPA_EXTERNAL_PATH} ENDPOINT_TYPE=${ENDPOINT_TYPE} OBJECTSTORAGENAMESPACE=${RUSTFS_NAMESPACE} INTTEST_AWF_MANAGEMENT_STATE=${AWF_MANAGEMENT_STATE} INTTEST_SKIP_DEPLOY=${SKIP_DEPLOY} INTTEST_SKIP_CLEANUP=${SKIP_CLEANUP})
}

run_tests_dspa_k8s() {
  echo "---------------------------------"
  echo "Run tests for DSPA with Kubernetes Pipeline Storage"
  echo "---------------------------------"
  local verify_kind_webhook_tls=false
  if [ "$TARGET" = "kind" ]; then
    verify_kind_webhook_tls=true
  fi
  ( cd $GIT_WORKSPACE && make integrationtest INTTEST_VERIFY_KIND_WEBHOOK_TLS="$verify_kind_webhook_tls" OPERATOR_NS="$OPERATOR_NS" K8SAPISERVERHOST=${K8SAPISERVERHOST} DSPANAMESPACE=${DSPA_K8S_NAMESPACE} DSPAPATH=${DSPA_K8S_PATH} ENDPOINT_TYPE=${ENDPOINT_TYPE} INTTEST_AWF_MANAGEMENT_STATE=${AWF_MANAGEMENT_STATE} INTTEST_SKIP_DEPLOY=${SKIP_DEPLOY} INTTEST_SKIP_CLEANUP=${SKIP_CLEANUP})
}

run_tests_dspa_postgresql() {
  echo "---------------------------------"
  echo "Run tests for DSPA with customer-managed PostgreSQL"
  echo "---------------------------------"
  if [ "$SKIP_DEPLOY" = true ] && ! kubectl get namespace "$DSPA_POSTGRESQL_NAMESPACE" >/dev/null 2>&1; then
    echo "Skipping PostgreSQL suite: --skip-deploy set and fixture not found"
    return 0
  fi
  # Only the PostgreSQL tests run against this DSPA. They rotate the server
  # certificate through the TLS Secret and Deployment named below.
  (
    cd "$GIT_WORKSPACE" && \
    DSPO_TEST_POSTGRES_TLS_SECRET="${POSTGRESQL_NAMESPACE}/postgresql-tls" \
    DSPO_TEST_POSTGRES_DEPLOYMENT="${POSTGRESQL_NAMESPACE}/postgresql" \
    make integrationtest OPERATOR_NS="$OPERATOR_NS" K8SAPISERVERHOST="$K8SAPISERVERHOST" DSPANAMESPACE="$DSPA_POSTGRESQL_NAMESPACE" DSPAPATH="$DSPA_POSTGRESQL_PATH" ENDPOINT_TYPE="$ENDPOINT_TYPE" INTTEST_AWF_MANAGEMENT_STATE="$AWF_MANAGEMENT_STATE" INTTEST_SKIP_DEPLOY="$SKIP_DEPLOY" INTTEST_SKIP_CLEANUP="$SKIP_CLEANUP" INTTEST_TESTIFY_M=PostgreSQL
  )
}

run_tests_dspa_custom_service_accounts() {
  echo "---------------------------------"
  echo "Run tests for DSPA with custom pipeline runner ServiceAccounts"
  echo "---------------------------------"
  if [ "$SKIP_DEPLOY" = true ]; then
    # With --skip-deploy the setup block never provisioned this fixture. Reuse
    # it when a previous run left it in place; otherwise there is nothing to
    # attach the suite to, so skip it. Skip only on a confirmed NotFound:
    # other lookup failures (timeout, Forbidden) must fail the suite, not
    # silently skip it.
    fixture_missing() {
      local lookup_err
      if kubectl get "$@" -o name >/dev/null 2>/tmp/dspo-fixture-lookup.err; then
        return 1
      fi
      lookup_err=$(cat /tmp/dspo-fixture-lookup.err)
      case "$lookup_err" in
        *NotFound*) return 0 ;;
        *)
          echo "Failed to look up $*: $lookup_err" >&2
          exit 1
          ;;
      esac
    }
    if fixture_missing namespace "$DSPA_CUSTOM_SERVICE_ACCOUNTS_NAMESPACE" \
       || fixture_missing dspa test-dspa-custom-sa -n "$DSPA_CUSTOM_SERVICE_ACCOUNTS_NAMESPACE"; then
      echo "Skipping custom ServiceAccounts suite: --skip-deploy set and fixture not found"
      return 0
    fi
  fi
  create_dspa_custom_service_accounts_namespace
  # The custom default ServiceAccount and the extra allowlisted one are
  # user-managed: pre-create them with the same permissions the DSPO-managed
  # runner Role grants (config/internal/apiserver/default/role_pipeline-runner.yaml.tmpl),
  # mirroring the customer contract. Every run in the full suite uses the
  # custom default ServiceAccount, so it must exist before the suite deploys
  # the DSPA.
  kubectl create serviceaccount custom-default-service-account -n "$DSPA_CUSTOM_SERVICE_ACCOUNTS_NAMESPACE" --dry-run=client -o yaml | kubectl apply -f -
  kubectl create serviceaccount custom-allowlisted-service-account -n "$DSPA_CUSTOM_SERVICE_ACCOUNTS_NAMESPACE" --dry-run=client -o yaml | kubectl apply -f -
  for sa in custom-default-service-account custom-allowlisted-service-account; do
    kubectl apply -n "$DSPA_CUSTOM_SERVICE_ACCOUNTS_NAMESPACE" -f - <<RBAC
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: "runner-rbac-$sa"
rules:
  - apiGroups: [""]
    resources: [secrets, configmaps]
    verbs: [get, list, watch]
  - apiGroups: [""]
    resources: [persistentvolumes, persistentvolumeclaims]
    verbs: [get, list, watch, create, update, patch, delete]
  - apiGroups: [snapshot.storage.k8s.io]
    resources: [volumesnapshots]
    verbs: [create, delete, get]
  - apiGroups: [argoproj.io]
    resources: [workflowtaskresults]
    verbs: [create, patch]
  - apiGroups: [argoproj.io]
    resources: [workflows]
    verbs: [get, list, watch, update, patch]
  - apiGroups: [""]
    resources: [pods, pods/log, services]
    verbs: [get, list, watch, create, update, patch, delete]
  - apiGroups: ["", apps, extensions]
    resources: [deployments, replicasets]
    verbs: [get, list, watch, create, update, patch, delete]
  - apiGroups: [kubeflow.org]
    resources: [scheduledworkflows, scheduledworkflows/finalizers]
    verbs: [get, list, watch, create, update, patch, delete]
  - apiGroups: [batch]
    resources: [jobs]
    verbs: [get, list, watch, create, update, patch, delete]
  - apiGroups: [ray.io]
    resources: [rayclusters, rayjobs, rayservices]
    verbs: [create, get, list, patch, delete]
  - apiGroups: [workload.codeflare.dev]
    resources: [appwrappers, appwrappers/finalizers, appwrappers/status]
    verbs: [create, delete, deletecollection, get, list, patch, update, watch]
  - apiGroups: [networking.k8s.io]
    resources: [ingresses]
    verbs: [get, list]
  - apiGroups: [route.openshift.io]
    resources: [routes]
    verbs: [get, list]
  - apiGroups: [serving.kserve.io]
    resources: [inferenceservices]
    verbs: [create, get, list, patch, delete]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: "runner-rbac-$sa"
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: "runner-rbac-$sa"
subjects:
  - kind: ServiceAccount
    name: "$sa"
RBAC
  done

(
    cd "$GIT_WORKSPACE" && make integrationtest OPERATOR_NS="$OPERATOR_NS" K8SAPISERVERHOST="$K8SAPISERVERHOST" DSPANAMESPACE="$DSPA_CUSTOM_SERVICE_ACCOUNTS_NAMESPACE" DSPAPATH="$DSPA_CUSTOM_SERVICE_ACCOUNTS_PATH" ENDPOINT_TYPE="$ENDPOINT_TYPE" INTTEST_AWF_MANAGEMENT_STATE="$AWF_MANAGEMENT_STATE" INTTEST_SKIP_DEPLOY="$SKIP_DEPLOY" INTTEST_SKIP_CLEANUP="$SKIP_CLEANUP"
  )
}

create_dspa_custom_service_accounts_namespace() {
  echo "---------------------------------"
  echo "Create Namespace for DSPA with custom pipeline runner ServiceAccounts"
  echo "---------------------------------"
  kubectl get namespace $DSPA_CUSTOM_SERVICE_ACCOUNTS_NAMESPACE >/dev/null 2>&1 || \
  kubectl create namespace $DSPA_CUSTOM_SERVICE_ACCOUNTS_NAMESPACE
}

deploy_dspa_mlflow() {
  echo "---------------------------------"
  echo "Deploy MLflow-enabled DSPA"
  echo "---------------------------------"
  if [ ! -f "${DSPA_MLFLOW_PATH}" ]; then
    echo "MLflow DSPA manifest not found at ${DSPA_MLFLOW_PATH}" >&2
    exit 1
  fi
  kubectl apply -f "${DSPA_MLFLOW_PATH}" -n "${DSPA_MLFLOW_NAMESPACE}"
}

wait_for_dspa_mlflow_deployment() {
  local deployment_name="ds-pipeline-${DSPA_MLFLOW_NAME}"
  local elapsed=0
  echo "---------------------------------"
  echo "Wait for MLflow-enabled DSPA API server (${deployment_name})"
  echo "---------------------------------"
  echo "Waiting for deployment ${deployment_name} to be ready..."
  while [ "${elapsed}" -lt "${DSPA_DEPLOY_WAIT_TIMEOUT}" ]; do
    if kubectl wait --for=condition=available \
        "deployment/${deployment_name}" \
        -n "${DSPA_MLFLOW_NAMESPACE}" \
        --timeout=5s >/dev/null 2>&1; then
      return 0
    fi
    elapsed=$((elapsed + 5))
    sleep 5
  done
  echo "Timed out waiting for deployment ${deployment_name} after ${DSPA_DEPLOY_WAIT_TIMEOUT}s"
  kubectl get "deployment/${deployment_name}" -n "${DSPA_MLFLOW_NAMESPACE}" || true
  return 1
}

wait_for_dspa_mlflow_plugin() {
  local deployment_name="ds-pipeline-${DSPA_MLFLOW_NAME}"
  local server_config_cm="ds-pipeline-server-config-${DSPA_MLFLOW_NAME}"
  local elapsed=0

  # Plugin config is generated only after the API server deployment is Available, then
  # server-config and the deployment configHash annotation are updated on the next reconcile.
  echo "Waiting for MLflow plugin in ${server_config_cm}..."
  elapsed=0
  while [ "${elapsed}" -lt "${DSPA_DEPLOY_WAIT_TIMEOUT}" ]; do
    if kubectl get configmap "${server_config_cm}" -n "${DSPA_MLFLOW_NAMESPACE}" -o jsonpath='{.data.config\.json}' 2>/dev/null \
        | grep -q '"mlflow"'; then
      break
    fi
    elapsed=$((elapsed + 5))
    sleep 5
  done
  if [ "${elapsed}" -ge "${DSPA_DEPLOY_WAIT_TIMEOUT}" ]; then
    echo "Timed out waiting for MLflow plugin in ${server_config_cm} after ${DSPA_DEPLOY_WAIT_TIMEOUT}s"
    kubectl get configmap "${server_config_cm}" -n "${DSPA_MLFLOW_NAMESPACE}" -o yaml || true
    return 1
  fi

  echo "Waiting for API server rollout after MLflow plugin config..."
  if ! kubectl rollout status "deployment/${deployment_name}" \
      -n "${DSPA_MLFLOW_NAMESPACE}" \
      --timeout="${DSPA_DEPLOY_WAIT_TIMEOUT}s"; then
    kubectl get "deployment/${deployment_name}" -n "${DSPA_MLFLOW_NAMESPACE}" || true
    return 1
  fi
}

verify_dspo_applications_namespace() {
  local deployment_name="data-science-pipelines-operator-controller-manager"
  local configured
  echo "---------------------------------"
  echo "Verify DSPO APPLICATIONS_NAMESPACE (${deployment_name})"
  echo "---------------------------------"
  # MLflow AUTODETECT resolves the platform MLflow CR via APPLICATIONS_NAMESPACE and
  # the MLflow egress NetworkPolicy peers are scoped to it. The platform operator
  # injects this value in managed deployments, and config/overlays/kind-tests sets it
  # for standalone CI deployments. Fail fast instead of timing out waiting for the
  # MLflow plugin when the value is missing or points at the wrong namespace.
  configured="$(kubectl get deployment -n "${OPENDATAHUB_NAMESPACE}" "${deployment_name}" \
    -o 'jsonpath={.spec.template.spec.containers[?(@.name=="manager")].env[?(@.name=="APPLICATIONS_NAMESPACE")].value}')"
  if [ "${configured}" != "${MLFLOW_NAMESPACE}" ]; then
    echo "APPLICATIONS_NAMESPACE on the DSPO deployment is '${configured:-<unset>}' but MLflow is deployed in '${MLFLOW_NAMESPACE}'." >&2
    echo "Deploy DSPO with APPLICATIONS_NAMESPACE=${MLFLOW_NAMESPACE} so the MLflow CR lookup and the MLflow egress peers match." >&2
    return 1
  fi
  echo "DSPO APPLICATIONS_NAMESPACE=${configured}"
}

run_tests_dspa_mlflow() {
  echo "---------------------------------"
  echo "Run DSP MLflow tests for DSPA with MLflow enabled"
  echo "---------------------------------"
  verify_dspo_applications_namespace
  create_dspa_mlflow_namespace
  copy_mlflow_ca_bundle
  deploy_dspa_mlflow
  wait_for_dspa_mlflow_deployment
  wait_for_dspa_mlflow_plugin
  (
    export DSPA_MLFLOW_NAMESPACE MLFLOW_NAMESPACE DSP_TESTS_IMAGE DSP_TESTS_IMAGE_TAG CONTAINER_CLI
    export DSPA_NAME="${DSPA_MLFLOW_NAME}"
    export TEST_LABEL="${MLFLOW_TEST_LABEL}"
    bash "${TESTS_SCRIPT_DIR}/run_dsp_mlflow_tests.sh"
  )
}

update_dspo_env() {
  echo "---------------------------------"
  echo "Update DSPO Environment Variable"
  echo "---------------------------------"
  envkey=$1
  envval=$2
  echo "Updating DSPO Environment Variable: $envkey to $envval"
  kubectl set env -n $OPENDATAHUB_NAMESPACE deployment/data-science-pipelines-operator-controller-manager $envkey="$envval"
}

undeploy_kind_resources() {
  echo "---------------------------------"
  echo "Clean up resources created for testing on kind"
  echo "---------------------------------"
  ( cd $GIT_WORKSPACE && make undeploy-kind OPERATOR_NS="$OPERATOR_NS" )
}

remove_namespace_created_for_rhoai() {
  echo "---------------------------------"
  echo "Clean up resources created for testing on RHOAI"
  echo "---------------------------------"
  kubectl delete projects $DSPA_NAMESPACE --now || true
  kubectl delete projects $DSPA_EXTERNAL_NAMESPACE --now || true
  kubectl delete projects $DSPA_K8S_NAMESPACE --now || true
  kubectl delete projects $DSPA_CUSTOM_SERVICE_ACCOUNTS_NAMESPACE --now || true
  kubectl delete projects $RUSTFS_NAMESPACE --now || true
  kubectl delete projects $MARIADB_NAMESPACE --now || true
  kubectl delete projects $PYPISERVER_NAMESPACE --now || true
}

setup_kind_requirements() {
  apply_crd
  build_image
  create_opendatahub_namespace
  # The Kind overlay includes cert-manager Issuer and Certificate resources.
  deploy_cert_manager
  deploy_argo_lite
  deploy_dspo_kind
  enable_aipipelines_module
  deploy_rustfs kind
  deploy_mariadb
  # The PostgreSQL fixture runs as root, so it is deployed only on Kind.
  deploy_postgresql
  deploy_pypi_server
  wait_for_dspo_dependencies
  wait_for_dependencies
  wait_for_postgresql
  verify_mariadb_requires_tls
  verify_postgresql_requires_tls
  upload_python_packages_to_pypi_server
  create_dspa_namespace
  create_namespace_dspa_external_connections
  create_dspa_k8s_namespace
  create_dspa_mlflow_namespace
  create_dspa_custom_service_accounts_namespace
  apply_mariadb_rustfs_secrets_configmaps_external_namespace
  # Kind has no OpenShift service-ca. Mint the proxy TLS secrets the always-on
  # kube-rbac-proxy-metrics sidecar mounts (ds-pipelines-proxy-tls-<dspa>).
  configure_kind_service_ca "$DSPA_NAMESPACE" "$DSPA_NAME"
  configure_kind_service_ca "$DSPA_EXTERNAL_NAMESPACE" "$DSPA_EXTERNAL_NAME"
  configure_kind_service_ca "$DSPA_K8S_NAMESPACE" "$DSPA_K8S_NAME"
  configure_kind_service_ca "$DSPA_MLFLOW_NAMESPACE" "$DSPA_MLFLOW_NAME"
  configure_kind_service_ca "$DSPA_CUSTOM_SERVICE_ACCOUNTS_NAMESPACE" "test-dspa-custom-sa"
  configure_kind_service_ca "$DSPA_POSTGRESQL_NAMESPACE" "$DSPA_POSTGRESQL_NAME"
  apply_pip_server_configmap
}

setup_openshift_ci_requirements() {
  apply_crd
  create_opendatahub_namespace
  deploy_argo_lite
  deploy_dspo
  enable_aipipelines_module
  deploy_rustfs
  deploy_mariadb
  deploy_pypi_server
  wait_for_dspo_dependencies
  wait_for_dependencies
  verify_mariadb_requires_tls
  upload_python_packages_to_pypi_server
  create_dspa_namespace
  create_namespace_dspa_external_connections
  create_dspa_k8s_namespace
  create_dspa_mlflow_namespace
  create_dspa_custom_service_accounts_namespace
  apply_mariadb_rustfs_secrets_configmaps_external_namespace
  apply_pip_server_configmap
}

setup_rhoai_requirements() {
  deploy_rustfs
  deploy_mariadb
  deploy_pypi_server
  wait_for_dependencies
  verify_mariadb_requires_tls
  upload_python_packages_to_pypi_server
  create_dspa_namespace
  create_namespace_dspa_external_connections
  create_dspa_k8s_namespace
  create_dspa_mlflow_namespace
  create_dspa_custom_service_accounts_namespace
  apply_mariadb_rustfs_secrets_configmaps_external_namespace
  apply_pip_server_configmap
}

setup_external_argo() {
  update_dspo_env "DSPO_ARGOWORKFLOWSCONTROLLERS" "{\"managementState\": \"$AWF_MANAGEMENT_STATE\"}"
  create_argo_namespace
  deploy_argo_external
  wait_for_dspo_redeploy
}

# Run
while [ "$#" -gt 0 ]; do
  case "$1" in
    --skip-deploy)
      SKIP_DEPLOY=true
      shift
      ;;
    --skip-cleanup)
      SKIP_CLEANUP=true
      shift
      ;;
    --mlflow-only)
      MLFLOW_ONLY=true
      shift
      ;;
    --kind)
      TARGET="kind"
      shift
      ;;
    --modular)
      MODULAR=true
      shift
      ;;
    --openshift-ci)
      TARGET="openshift-ci"
      shift
      ;;
    --rhoai)
      TARGET="rhoai"
      shift
      ;;
    --setup-only)
      SETUP_ONLY=true
      shift
      ;;
    # The clean-infra option is helpful when rerunning tests on the same target environment, as it eliminates
    # the need to manually delete the necessary infrastructure. By default, this setting is set to false.
    # If true, before running the test, it delete the necessary infrastructure.
    --clean-infra)
      CLEAN_INFRA=true
      shift
      ;;
    --k8s-api-server-host)
      shift
      if [[ -n "$1" ]]; then
        K8SAPISERVERHOST="$1"
        shift
      else
        echo "Error: --k8s-api-server-host requires a value"
        exit 1
      fi
      ;;
    --dspa-namespace)
      shift
      if [[ -n "$1" ]]; then
        DSPA_NAMESPACE="$1"
        shift
      else
        echo "Error: --dspa-namespace requires a value"
        exit 1
      fi
      ;;
    --dspa-external-namespace)
      shift
      if [[ -n "$1" ]]; then
        DSPA_EXTERNAL_NAMESPACE="$1"
        shift
      else
        echo "Error: --dspa-external-namespace requires a value"
        exit 1
      fi
      ;;
    --dspa-k8s-namespace)
      shift
      if [[ -n "$1" ]]; then
        DSPA_K8S_NAMESPACE="$1"
        shift
      else
        echo "Error: --dspa-k8s-namespace requires a value"
        exit 1
      fi
      ;;
    --dspa-path)
      shift
      if [[ -n "$1" ]]; then
        DSPA_PATH="$1"
        shift
      else
        echo "Error: --dspa-path requires a value"
        exit 1
      fi
      ;;
    --external-dspa-path)
      shift
      if [[ -n "$1" ]]; then
        DSPA_EXTERNAL_PATH="$1"
        shift
      else
        echo "Error: --external-dspa-path requires a value"
        exit 1
      fi
      ;;
    --dspa-k8s-path)
      shift
      if [[ -n "$1" ]]; then
        DSPA_K8S_PATH="$1"
        shift
      else
        echo "Error: --dspa-k8s-path requires a value"
        exit 1
      fi
      ;;
    --deploy-external-argo)
      DEPLOY_EXTERNAL_ARGO=true
      AWF_MANAGEMENT_STATE=Removed
      shift
      ;;
    --external-argo-version)
      shift
      if [[ -n "$1" ]]; then
	      ARGO_VERSION="$1"
	      shift
      else
	      echo "Error: --external-argo-version requires a value (in form of vX.Y.Z)"
	      exit 1
      fi
      ;;
    --kube-config)
      shift
      if [[ -n "$1" ]]; then
        KUBECONFIGPATH="$1"
        shift
      else
        echo "Error: --kube-config requires a value"
        exit 1
      fi
      ;;
    --endpoint-type)
      shift
      if [[ -n "$1" ]]; then
        ENDPOINT_TYPE="$1"
        shift
      else
        echo "Error: --endpoint-type requires a value [service, route]"
        exit 1
      fi
      ;;
    *)
      echo "Unknown command line switch: $1"
      exit 1
      ;;
  esac
done

if [ "$MODULAR" = true ] && { [ "$DEPLOY_EXTERNAL_ARGO" = true ] || [ "$TARGET" = "rhoai" ]; }; then
  echo "--modular requires a dedicated Kind or --openshift-ci cluster without --deploy-external-argo" >&2
  exit 1
fi

if [ "$K8SAPISERVERHOST" = "" ]; then
  echo "K8SAPISERVERHOST is empty. It will use suite_test.go::Defaultk8sApiServerHost"
  echo "If the TARGET is OpenShift or RHOAI. You can use: oc whoami --show-server"
fi

if [ "${MLFLOW_ONLY}" = "true" ]; then
  run_tests_dspa_mlflow
  exit 0
fi

if [ "$SKIP_DEPLOY" = true ]; then
  echo "Skipping deployment"
else
  if [ "$TARGET" = "kind" ]; then
    if [ "$CLEAN_INFRA" = true ] ; then
        undeploy_kind_resources
    fi
    setup_kind_requirements
  elif [ "$TARGET" = "openshift-ci" ]; then
    setup_openshift_ci_requirements
  elif [ "$TARGET" = "rhoai" ]; then
    if [ "$CLEAN_INFRA" = true ] ; then
        remove_namespace_created_for_rhoai
    fi
    setup_rhoai_requirements
  fi

  # Update to remove on-board Argo Workflow Controllers for BYOArgo test cases
  if [ "$DEPLOY_EXTERNAL_ARGO" = true ]; then
    setup_external_argo
  fi
fi

if [ "$SETUP_ONLY" = true ]; then
  echo "Setup complete (--setup-only). Skipping tests."
  exit 0
fi

# Modular lifecycle tests attach to the main integration DSPA after these suites run.
if [ "$MODULAR" = true ]; then
  SKIP_CLEANUP=true
fi

run_tests
run_tests_dspa_k8s
run_tests_dspa_external_connections
run_tests_dspa_custom_service_accounts
if [ "$TARGET" = "kind" ]; then
  run_tests_dspa_postgresql
fi

if [ "$MODULAR" = true ]; then
  export KUBECONFIG="${KUBECONFIGPATH:-${KUBECONFIG:-$HOME/.kube/config}}"
  export APPLICATIONS_NAMESPACE="$OPENDATAHUB_NAMESPACE"
  export DSPANAMESPACE="$DSPA_NAMESPACE"
  export AIPIPELINES_DSPA_NAME="test-dspa"
  ( cd "$GIT_WORKSPACE" && make aipipelines-e2e-test )
fi
