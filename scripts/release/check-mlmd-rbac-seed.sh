#!/usr/bin/env bash
set -euo pipefail

# Include serving DSPAs independently of the operator's supported version list.
dspas=$(kubectl get datasciencepipelinesapplications.opendatahub.io --all-namespaces -o json)
deployments=$(kubectl get deployments.apps --all-namespaces -o json)

blockers=$(
  printf '%s\n' "$dspas" "$deployments" | jq -rs '
    (.[1].items | INDEX(.metadata.namespace + "/" + .metadata.name)) as $deployments
    | [.[0].items[]
       | .metadata as $dspa
       | $deployments[$dspa.namespace + "/ds-pipeline-" + $dspa.name] as $api
       | select(any($api.metadata.ownerReferences[]?;
                    .kind == "DataSciencePipelinesApplication" and .uid == $dspa.uid))
       | select(any(($api.spec.replicas // 1), ($api.status.replicas // 0),
                    ($api.status.availableReplicas // 0); . > 0))
       | select(any(.status.conditions[]?;
                    .type == "MLMDWriteGrantSeeded" and .status == "True"
                    and .observedGeneration == $dspa.generation) | not)
       | $dspa.namespace + "/" + $dspa.name]
    | sort[]'
)

if [[ -n "$blockers" ]]; then
  printf 'Keep the MLMD RBAC rollout in seed. Serving DSPAs without a current verified write grant:\n%s\n' "$blockers" >&2
  exit 1
fi
