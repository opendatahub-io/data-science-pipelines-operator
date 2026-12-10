# Legacy MLMD upgrade preflight

DSPO holds a detected legacy DSPA on its existing operands while it runs read-only preflight. Preflight leaves public access and scheduling available. DSPO reports readiness through `status.mlmdUpgrade`. A successful check stays at `DrainBoundaryUnqualified` until it can verify the release RBAC transition and the OpenShift qualification receipt.

## Operator-managed MariaDB

The managed path keeps the existing DSPA, Service, Deployment, and bound PVC. Qualify the exact bundled MariaDB image and the resulting backup and restore before enabling cutover. Maintenance supports qualified MariaDB 10.5.2 or newer in the 10.5 series and MariaDB 10.11. Both require InnoDB pages of at least 16 KiB. DSPO does not upgrade the database engine as part of this workflow.

DSPO discovers the Deployment image and platform manifests for generated profiles. For an administrator-managed profile, set `managedDatabaseImage` in the protected preparation ConfigMap to the digest-pinned reference in the managed Deployment. For a multi-platform image, set `managedDatabaseRuntimeDigests` to the whitespace-separated, release-verified child manifest digests for supported platforms. Verify the digest relationship using the pinned registry index during qualification. For a single-manifest image, leave that field empty. DSPO verifies the running pods and binds the approved digest set to the live Service, Deployment, bound PVC, and upgrade attempt. Keep the effective managed MariaDB image in ordinary DSPO reconciliation pinned to the same digest.

Source preflight can run with the legacy exec readiness probe. After preflight and drain qualification, DSPO switches the existing Deployment to TCP readiness before it starts maintenance. The bundled Deployment uses the Recreate strategy for its PVC, so this probe change can briefly interrupt database connections. DSPO waits for the rollout and the Service endpoints before continuing. The TCP probe keeps the database available to authorized workloads after the legacy writer is fenced.

Provide verified TLS and narrowly scoped access from the existing operator namespace to this DSPA's database for its MLMD Jobs. Include candidate API access in the qualified candidate policy and the database ingress policy. Limit both paths to the verified cutover workload identities. Enable MariaDB metadata lock instrumentation for the pinned KFP CLI as part of database qualification.

For each MariaDB schema in the maintenance profile, the database administrator must provision a unique 64-character lowercase hexadecimal instance ID in `dspo_mlmd_identity.instances`. The table is in a separate administrator-controlled schema, with `schema_name` as the primary key and `instance_id` as a required value. Give accounts verified by the maintenance commands only `SELECT` on that table. Leave the original writer without access to the identity schema. Use the existing `serverUUID` and `mlmdServerUUID` fields with values `mariadb:<instance ID>` for MariaDB endpoints. The MySQL profile continues to use server UUIDs. For MariaDB, the fence account needs direct `PROCESS`, account-management and connection-termination privileges, plus `SELECT` on `mysql.*` so MariaDB permits `SHOW GRANTS` for the legacy account. The digest-pinned maintenance image must provide `mariadb-dump` with TLS hostname verification, and its backup must pass the existing restore qualification.

If the CLI cannot measure the legacy tasks table's allocation independently, add the measured `legacyTasksBytes` to the preparation profile. DSPO carries the same value through source preflight and migration. Keep the target runtime account distinct from the legacy writer, the MLMD reader, and maintenance accounts. After cutover, DSPO uses the protected target credential for the API while leaving the managed database Deployment and PVC under the original DSPA.

## Prepare a DSPA

For an existing managed MariaDB DSPA, DSPO creates the `mlmd-upgrade-<DSPA UID>` ConfigMap in its own namespace and records the source and target images and freshly measured capacity. The UID binds the profile to one installation even if a DSPA is recreated with the same name. DSPO also accepts existing administrator-managed preparation profiles. External databases still use administrator-managed profiles.

For the bundled MariaDB with KFP and MLMD on the same server, DSPO creates the immutable `mlmd-preflight-<DSPA UID>` Secret in its own namespace. It provisions a dedicated TLS-only account over the verified MariaDB pod’s local administrative socket. DSPO grants SELECT on the KFP and MLMD schemas and PROCESS for InnoDB tablespace metadata. It verifies the new login against the managed Service DNS name and the OpenShift service CA. Retries reuse the same account and password, and DSPO removes its account on DSPA deletion when the bound database is still present.

For a custom MariaDB image, a separate source server, or a database without local administrative access, supply the immutable Secret with `mysql-dsn` and, if needed, `mlmd-mysql-dsn` and `ca.crt`. DSPO can use an existing dedicated read-only account. It preserves pre-existing Secrets and reports `PreflightCredentialsUnavailable` when it cannot provision or verify access.

DSPO measures available bytes on the PVC-backed MariaDB data mount. Source preflight remains read-only and the legacy API keeps serving. DSPO leaves the preparation ConfigMap stable during drain and collects a fresh budget before authorizing migration writes. The migration CLI uses the refreshed budget before writing.

Administrator-managed profiles use these fields.

| ConfigMap data key | Value |
| --- | --- |
| `sourceImage` | The existing legacy KFP API container image reference. |
| `sourceImageDigest` | The digest of the qualified running legacy API image. Required when `sourceImage` uses a tag. |
| `targetImage` | A digest-pinned target KFP API image with `mlmd-migrate validate --source-only`. Match the operator's target API digest when it is configured by digest. |
| `mlmdAddress` | The legacy MLMD Service DNS name and TLS port. DSPO checks it against the running API configuration and the DSPA-owned Service and Deployment. |
| `preflightSecret` | Name of the Secret in the operator namespace that holds the read-only credentials. |
| `availableBytes` | Measured free bytes on the destination MySQL volume. |
| `mlmdDatabaseBytes` | Measured bytes for the source MLMD database. |

Store the read-only datasource as `mysql-dsn` in the Secret. Its MySQL host, port, and schema must match the DSPA's external database. Use `tls=true` with plaintext fallback disabled. DSPO reports `PreflightTLSRequired` if the DSN allows an unverified connection. Include `ca.crt` if the endpoints need a custom trust bundle and `mlmd-headers` when the MLMD endpoint requires headers. The header file uses one `name: value` entry per line. Keep the profile and credentials out of project namespaces.

The released 3.6 MLMD NetworkPolicy allows direct callers in the DSPA namespace. Source preflight requires the administrator to provide controlled ingress from the operator's preflight Job to that Service while keeping existing runtime access. Before starting the Job, DSPO checks the running API digest and records the API and scheduler UIDs and desired replica counts. It leaves the scheduler running.

Legacy cutover requires an existing DSPA-owned scheduler Deployment and enabled `spec.scheduledWorkflow.deploy`. A scheduler at zero replicas satisfies the Deployment requirement. If preflight reports `SchedulerDeploymentRequired`, enable scheduler deployment if it is disabled. If the Deployment is missing, restore it from the qualified released source configuration while ordinary operand reconciliation is paused. DSPO rechecks both prerequisites on subsequent preflight reconciles.

For an ambiguous installation, DSPO runs `validate --source-only` without an MLMD address and expects `status: classified`. A schema-only profile needs `targetImage` and `preflightSecret`. A consistent native schema can release the hold when no live legacy API is present. An incomplete migration or missing source that still needs migration stays held for recovery. For source preflight with an MLMD address, DSPO expects `status: validated` after the source and capacity checks pass.

DSPO records the preflight attempt before it creates the Job. The Job runs in the operator namespace without a Kubernetes service-account token. Check the Job referenced in DSPA status for detailed preflight errors. Only bounded, sanitized state is published to the DSPA. Correct a failed preparation by updating the profile or Secret, which triggers a new attempt.

## Defer before cutover

An authorized DSPA editor can set `datasciencepipelinesapplications.opendatahub.io/defer-mlmd-upgrade=true` to defer a held or draining DSPA. Wait for the legacy Route to resume before requesting Stop. Removing the label resumes preflight after any committed restoration finishes. If schedule state changed during drain, DSPO restores legacy access and keeps the scheduler at zero until both schedule stores again match the saved baseline. The saved replica count survives that recovery.

## Release-controlled drain readiness

Use the release-managed [seed overlay](../config/overlays/rhoai-mlmd-rbac/seed/kustomization.yaml) to deploy DSPO and set `mlmd-upgrade-rbac` to `seed` in the protected operator namespace. Wait for `MLMDWriteGrantSeeded=True` at the current generation on every affected DSPA, including peers that need no migration. Check access using a principal that has only the replacement grant before deploying the [enforce overlay](../config/overlays/rhoai-mlmd-rbac/enforce/kustomization.yaml). It removes API write verbs from the shared aggregate while retaining DSPA and pipeline permissions. DSPO verifies the resulting `admin` and `edit` ClusterRoles before starting any drain.

Run the cluster-wide readiness check immediately before applying the enforce overlay. It includes still-serving DSPAs with an unsupported `spec.dspVersion` and lists blockers by namespace and name. Keep the rollout in seed until the reported DSPAs have verified replacement access or their APIs have stopped serving.

```sh
bash scripts/release/check-mlmd-rbac-seed.sh &&
  kubectl apply -k config/overlays/rhoai-mlmd-rbac/enforce
```

The release qualification must prove that the unchanged legacy runtime can report and that new submissions are denied through alternate APIs, Kubernetes resource access and existing connections. Publish the immutable receipt `mlmd-drain-qualified-<DSPA UID>` in the protected DSPO namespace after that proof. Set `trafficFingerprint` from `status.mlmdUpgrade.trafficFingerprint` for the topology exercised. Also include `inputFingerprint`, `sourceAPIUID`, `schedulerUID`, `qualificationRun`, a digest-pinned DSPO `maintenanceImage`, and `checkServiceAccount` and `checkServiceAccountUID`. Give the check account the KFP CLI's Workflow and ScheduledWorkflow inventory permissions. Requalify if platform controls such as admission rules, router behavior, or cluster network policy change. DSPO detects changes in the project's Services, Routes, NetworkPolicies and namespace identity. A missing, replaced or mismatched receipt prevents drain or triggers legacy restoration.

Qualify project API write denial with the largest distinct set of subjects in `admin` and `edit` RoleBindings that the release intends to support. Record the subject count, completed review count, and duration from the DSPO debug log while a peer DSPA reconciles. The RoleBinding lookup and all four SubjectAccessReviews per subject share a five-second deadline. If the sweep times out, the reconcile error reports where it stopped. Treat an incomplete sweep as a failed qualification and use the measured workload to evaluate a bounded deadline before enabling unattended drain for that topology.

Before switching the public Route, DSPO requires `persistenceAgent.deploy` and `scheduledWorkflow.deploy` for legacy migration. An existing scheduler at zero replicas is eligible. Supply the immutable cutover profile and credentials described below before drain. The bounded `backup-readiness` Job verifies the source accounts, backup database access, and bucket versioning and Object Lock without recording the rollback snapshot. Until the Job succeeds, the legacy Route keeps serving. Inspect the Job in the operator namespace if readiness is blocked. Object upload and exact-version readback are verified during the subsequent backup steps.

Once qualified, DSPO serves the maintenance response on the public Route, verifies the write boundary, pauses the scheduler and monitors existing runs. The reversible slice records `DrainVerified` after final validation. The legacy API remains available for internal reporting and no migration writes are authorized at that checkpoint.

DSPO verifies the public Route certificate against system trust and the platform-provided `odh-trusted-ca-bundle` ConfigMap in the protected operator namespace. For a private ingress CA, provide its PEM certificates in that bundle before drain. DSPO verifies the legacy endpoint before switching the Route and checks the maintenance response after switching. If the Route probe fails during drain or restoration, inspect the reconcile error for the phase and cause. Repair ingress trust in the operator namespace if needed, then allow DSPO to retry with the updated bundle.

Qualify a project with one DSPA and Kubernetes validating admission policies enabled. Include `trustedWorkflowWriters` in the receipt as whitespace-separated Kubernetes service-account usernames. Use only identities proven necessary to the released runtime, and verify that project users cannot act as them. Leave the DSPO manager identity out of this list so DSPO can exercise the denial with a dry-run Workflow create. DSPO applies the policy only to the migrating project, checks that admission denies the dry-run, and removes the policy during deferral or DSPA deletion. It restricts Workflow, CronWorkflow, WorkflowEventBinding, and ScheduledWorkflow create and update. Include the actual runtime reports, direct access and established connections in OpenShift qualification.

## Prepare legacy shutdown, fencing, and backup

Before drain, provide an immutable `mlmd-cutover-<DSPA UID>` ConfigMap in the operator namespace. Set `inputFingerprint` to the successful preflight fingerprint, `image` to the qualified maintenance image digest, `secret` to its immutable credentials Secret, and `restoreQualification` to the recorded restore qualification for this image and storage. Set `prewriteSeconds` to the qualified execution budget in seconds. Set `legacyWriter` and `mlmdReader` to the separate MySQL usernames configured in the released API and MLMD Deployments. Set `mlmdDatabaseIdentity` to the SHA-256 of the MLMD deployment's `host:port/schema`. DSPO verifies the live Deployment settings against these values. Use a distinct immutable preflight Secret for the KFP fence check and grant its Job identity read access to the source Deployments, their Pods and Workflows.

Use an executor image that supports `backup-readiness`. Build it with the release-approved digest of a MySQL client image that supplies `mysqldump` and a system CA bundle.

```sh
make podman-build-mlmd-maintenance \
  MLMD_MYSQL_CLIENT_IMAGE="$MYSQL_CLIENT_IMAGE_BY_DIGEST" \
  MLMD_MAINTENANCE_IMG="$MAINTENANCE_IMAGE_TAG"
```

The prepared credentials Secret supplies these files.

| File | Contents |
| --- | --- |
| `profile.json` | `serverUUID` and `mlmdServerUUID` from the approved MySQL servers, an HTTPS `s3Endpoint`, `s3Region`, `s3Bucket`, and `retentionSeconds` longer than the pre-write budget. Enable versioning, Object Lock, and SSE-S3 on the bucket. |
| `mysql-fence-dsn` | The dedicated TLS MySQL maintenance account. It needs direct `PROCESS`, `CREATE USER`, and `CONNECTION_ADMIN`, read access to `mysql.user` and `performance_schema.processlist`, and privileges to inspect schema objects and create, read, and drop the fence view in the source schema. |
| `mysql-backup-dsn` | A separate `tls=true` read-only account with `SELECT` and `SHOW VIEW` on the dedicated KFP schema. |
| `mlmd-reader-dsn` | The `tls=true` account used by the deployed MLMD service. The account must remain able to read its metadata after the legacy writer is fenced. |
| `mysql-ca.crt`, `s3-ca.crt` | Additional CA certificates when the endpoints use private trust. |
| `s3-access-key`, `s3-secret-key` | Credentials scoped to inspection of the backup bucket and upload and retrieval of immutable versions under the migration prefix. |

The image provides `/bin/mlmd-maintenance` with the fixed `backup-readiness`, `check`, `fence`, `backup`, and `restore-fence` actions. It receives attempt and source identities, protected credentials at `/credentials`, and scratch space at `/scratch`. Each action writes a version-1 JSON result to `/dev/termination-log` with `attemptID`, `databaseIdentity`, and `status`.

| Action | Required result and evidence |
| --- | --- |
| `check` | Return `prepared` and `artifact` with `versionID` and SHA-256 `digest`. Verify the database, independent MLMD reader, and backup destination. Save the original MySQL account and fence state in an immutable artifact before any change. |
| `fence` | Return `fenced` after verifying the saved snapshot, locking the dedicated legacy writer, closing its sessions, and publishing the KFP writer fence. DSPO verifies the fence separately using KFP `--gate-only`. |
| `backup` | Return `backed-up` and a versioned artifact with SHA-256 digest after rechecking the fence and verifying the stored backup can be read. Exclude the fence view from the backup. |
| `restore-fence` | Return `restored` after verifying the saved snapshot and restoring the exact original account and fence state. The action must be safe to repeat after a failed or interrupted fence Job. |

DSPO records `StoppingLegacy` before scaling the saved Deployment to zero. It waits for the Deployment to observe the scale change and for its Pods to stop before committing a fence Job. Deferral or a pre-write failure waits for any outstanding maintenance Job, restores database access when fencing was attempted, and returns the API to its original replica count. An automatic rollback holds the same profile from retrying until the release owner supplies a newly qualified profile.

Include `writerIsolationQualification` in the immutable drain receipt before enabling pre-write cutover. The referenced qualification must cover direct MySQL access and prove that the platform prevents unauthorized use of the legacy credentials, including by replacement or force-deleted workloads. These controls must remain in force while the rollback Job runs. DSPO checks the live drain boundary and verifies that the original writer and any replacement are stopped before starting database rollback. If DSPO cannot verify isolation, it blocks rollback, keeps maintenance active, and reports `WriterIsolationUnverified`. A prior failed rollback may already have changed the fence or account locks. After MySQL recovery, DSPO verifies the original API Deployment separately. If it is missing or changed, DSPO reports `LegacyAPIRecoveryRequired` and keeps maintenance active for administrator recovery.

For a terminally failed `restore-fence` Job, a release administrator with Job patch access in the protected operator namespace can request one retry for the same pre-write attempt. Apply the updated DSPA CRD before using this recovery procedure. Inspect the Job and its Pod logs and resolve the failure. Use the original Job name and UID from `status.mlmdUpgrade.attempt.prewrite.job` and keep the Job for evidence.

```sh
oc -n "$DSPO_NAMESPACE" annotate job "$ROLLBACK_JOB" \
  "datasciencepipelinesapplications.opendatahub.io/retry-mlmd-rollback=$ROLLBACK_JOB_UID"
```

DSPO records the retry under `status.mlmdUpgrade.attempt.prewrite.restoreRetry`. It waits for the failed Job's Pods to stop and rechecks writer isolation and the pinned restore inputs before launching the retry. It resumes legacy API restoration only after a verified result. A missing or replaced Job, a completed Job with an unverified result, or a failed retry leaves maintenance active for administrator recovery. After write authorization, follow forward recovery.

`BackupVerified` records evidence for the migration phase. DSPO restores legacy service at the pre-write deadline if authorization has yet to commit.

## Prepare migration and native validation

The first supported cutover uses a dedicated, single-user DSPA with a public Route, pod-to-pod TLS, and prepared MySQL. Qualify the whole cutover with the released source operands and the exact target API, driver, launcher, persistence agent, scheduler, and maintenance image digests. Include a peer DSPA serving normally during the cutover.

Provide the target qualification and full image set before drain. DSPO compares the qualified digest for each operand with the operator release image when configured by digest. Ordinary reconciliation must select those same digests from operator defaults or DSPA image overrides. Supply explicit digest-pinned settings when defaults are tags. DSPO checks this again before authorizing writes. The qualified profile stays pinned for the active attempt.

Add the following fields to the protected immutable cutover ConfigMap before DSPO stops the source API.

| Fields | Required preparation |
| --- | --- |
| `targetQualification`, `sourceMode` | The recorded OpenShift qualification and `single-user`. Cover candidate isolation, authorized runtime reporting, authenticated public access and denial, and the namespace controls that protect the API service account and target credential. |
| `preparationResourceVersion`, `persistenceImage`, `schedulerImage`, `driverImage`, `launcherImage` | The resource version of the source preflight ConfigMap and the approved target runtime image digests. |
| `migrationSecret`, `migrationSecretUID` | An immutable operator-namespace Secret with `mysql-dsn` for the dedicated migration account, `runtime-dsn` for pre-write verification of the separate runtime account, and `s3-access-key` and `s3-secret-key` scoped to read the exact snapshot and backup versions and inspect bucket configuration. Optional files are `ca.crt`, `s3-ca.crt`, and `mlmd-headers`. The migration process has no access to runtime, fence-admin, or backup-upload credentials. |
| `runtimeUsername`, `runtimeSecret`, `runtimeSecretUID`, `runtimePasswordKey` | The native API's dedicated MySQL username and immutable password Secret in the DSPA namespace. The password must match `runtime-dsn`. Platform controls must prevent project actors from reading, mounting, or replacing this Secret. The binding remains active after `Complete`. |
| `candidateNetworkPolicy`, `candidateNetworkPolicyUID` | A qualified policy selecting `app=mlmd-candidate-<attempt ID>`, with restricted ingress and egress. Include this and all other effective policies in the drain receipt. Allow the protected probe and qualified reporting callers. Prove that project Pods cannot use either runtime alias or the private Service, and that both candidate and canonical target Pods are denied MLMD egress. |
| `probeSecret`, `probeSecretUID` | An immutable operator-namespace Secret with `fixture.json`, `ca.crt`, `token`, and `denied-token`. Use a protected probe identity for positive reads and a separate authenticated identity without API read access for the denial check. Credentials must remain valid through reopening. |
| `approvedSkips` | An optional comma-separated allowlist of exact `kind/reason` pairs from the qualified KFP report. An empty value allows zero skipped records. |

The fixture's `reads` array supplies four kinds of historical evidence, `run`, `task`, `artifact`, and `lineage`. Each entry supplies `sourcePath` and `targetPath` under `/apis/` and two same-length field lists, `sourceFields` and `targetFields`. Use comparable values from the released source and target responses. Where an ID changes format, provide verified `sourceExpected` and `targetExpected` values for each selected field. For example, the released Run API exposes task input and output artifact IDs that can be matched to their native artifact and lineage records. Field paths are dot-separated and can select an array element by `key=value`. DSPO captures a digest before stopping the source, then checks it against the candidate, the restarted candidate, and the canonical API. Use known representative records from the installed DSPA. The fixture's `smokeRun` is a valid KFP CreateRun payload for a dedicated experiment and produces a native artifact. The protected smoke Job uses the check service account to inspect Workflow reporting and claims the submission before sending it. A replacement Pod can only look up the run already claimed.

DSPO reopens the exact backup and fence snapshot and requires remaining retention beyond the migration Job budget. It verifies the destination account bindings and rechecks the writer fence. It then commits `Migrating` on the resource version used to check deferral and deletion. After that commit, preserve the fence, snapshot, and backup and recover forward. If the original migration report is missing or the Job outcome is uncertain, leave maintenance active for administrator recovery. A retry that reports only native row counts lacks the skip evidence needed to reopen.

Apply the updated DSPA CRD before rolling out the DSPO controller that writes `status.mlmdUpgrade.attempt.postwrite.approvedInputs`. At write authorization, DSPO records fingerprints of the full DSPA spec and the preflight ConfigMap's `data` and `binaryData`, together with the ConfigMap UID. A metadata-only ConfigMap edit can proceed. An exact reversion of the approved spec or data can resume an active attempt while its other safety checks still pass. Keep the original ConfigMap in place. DSPO backfills older checkpoints only while the original DSPA generation and ConfigMap resource version still match. A committed reopening closure requires forward recovery.

DSPO exposes the canonical target after the MLMD-free restart, native smoke, historical and schedule checks pass. It verifies the owned scheduler Deployment and its qualified image before restoring submission permissions and the saved scale, including zero. It verifies authenticated public access before recording `Complete`. If access verification fails or DSPO detects an unqualified API image during reopening, it returns the Route to maintenance and pauses submissions while retaining the native database. Keep the cutover profile, runtime Secret, and completion evidence available. Any future credential rotation must preserve the verified database binding.

After `Complete`, ordinary reconciliation preserves the scheduler Deployment's live replica count, including administrator changes. If the Deployment is recreated for the same DSPA and database, DSPO initializes it with the saved pre-cutover count, including zero.

After `Complete` is committed, DSPO retains a sanitized migration receipt in the immutable `mlmd-migration-result-<attempt ID>` ConfigMap in the operator namespace. It then sets a one-day TTL on the successful migration Job. Kubernetes measures that time from when the Job finished, so the Job and its Pods may expire immediately after a long cutover. Keep the receipt with the other recovery evidence. Failed Jobs and Jobs without verifiable results stay available for recovery.

DSPO records a five-minute verification deadline before opening the public Route. The budget includes Route convergence, Job creation and execution, and reading the result. It survives operator restarts. If verification is still inconclusive at expiry, DSPO reports `ReopenVerificationExpired` and restores maintenance and DSPA-specific submission restrictions for forward recovery. It restores the namespace-wide admission guard only after verifying that the namespace still belongs to a single DSPA. Use the operator logs to diagnose probe failures.

### Rotate the runtime password after cutover

Apply the updated DSPA CRD before using runtime credential rotation.

After `Complete`, a release administrator can approve a new immutable password Secret in the DSPA namespace for the existing runtime account. Give it a different name from the active Secret to trigger a rollout. Use the same password key as `runtimePasswordKey` in the cutover profile and protect it with the same namespace controls as the current Secret. If the database supports overlapping passwords for this account, keep the current password valid during verification and rollout. Otherwise, coordinate the change with a service interruption.

Create an immutable Secret named `mlmd-runtime-rotation-<DSPA UID>` in the operator namespace with these fields. Use the actual database endpoint, schema, and dedicated runtime username from the approved binding.

| Field | Value |
| --- | --- |
| Annotation `datasciencepipelinesapplications.opendatahub.io/dspa-name` | DSPA name |
| Annotation `datasciencepipelinesapplications.opendatahub.io/dspa-namespace` | DSPA namespace |
| Data key `secretName` | Replacement password Secret name |
| Data key `secretUID` | Replacement password Secret `metadata.uid` |
| Data key `mysql-dsn` | A TCP DSN for the same runtime account with the replacement password and `tls=true` |

DSPO verifies the replacement against the database identity and CA in the original maintenance Secret. It records the verified name and UID in `status.mlmdUpgrade.attempt.postwrite.runtimeCredential` and rolls the API Deployment using the new Secret. If verification fails, the existing binding remains active. Inspect the `mlmd-runtime-*` Job in the operator namespace, resolve the issue, and create a new request Secret with a new UID. Successful verification is valid for five minutes before activation. The request Secret can be removed once the new binding appears in status.

Keep the previous password and Secret until the replacement is serving. Finish one rotation before requesting another. The status checkpoint confirms that DSPO accepted the binding. The Deployment can still be serving the previous revision at that point.

1. Confirm that `status.mlmdUpgrade.attempt.postwrite.runtimeCredential` contains the replacement Secret's name and UID.
2. Set `DSPA_NAME`, `DSPA_NAMESPACE`, `RUNTIME_SECRET_NAME`, and `RUNTIME_PASSWORD_KEY` for this rotation. Check that the Deployment's Pod template uses the replacement in both database password references and in the `cutover-db` volume before waiting for rollout completion. If the check fails, allow DSPO to reconcile and try again.

   ```sh
   deployment="deployment/ds-pipeline-$DSPA_NAME"
   oc -n "$DSPA_NAMESPACE" get "$deployment" -o json |
     jq -e --arg name "$RUNTIME_SECRET_NAME" --arg key "$RUNTIME_PASSWORD_KEY" '
       .spec.template.spec as $pod
       | ([$pod.containers[].env[]?
           | select(.name == "DBCONFIG_PASSWORD" or .name == "DBCONFIG_MYSQLCONFIG_PASSWORD")
           | .valueFrom.secretKeyRef]
          | length == 2 and all(.name == $name and .key == $key))
       and any($pod.volumes[]?; .name == "cutover-db" and .secret.secretName == $name
         and any(.secret.items[]?; .key == $key and .path == "password"))
     ' && oc -n "$DSPA_NAMESPACE" rollout status "$deployment"
   ```

3. Confirm the Pod template still points to the replacement and perform an authenticated API read that queries the database, such as listing pipeline runs. Then revoke the previous password and retire its Secret. Preserve the immutable cutover profile and original maintenance evidence for future verification.

If rollout fails after DSPO activates the replacement, switch back through the same verification process. While the previous password and immutable Secret are still valid, replace the operator-namespace request Secret with a new immutable object containing the previous Secret's name and UID and its DSN. Wait for DSPO to record that binding, then repeat the Deployment and API checks before retiring the failed replacement. If the previous credential is already unusable, prepare another valid credential for the approved runtime account and submit it through the same process.

### Qualify backup and restore

Run the packaged executor against a disposable MySQL 8.0 instance exposed on loopback and an isolated S3 test bucket configured as above. Set `MLMD_TEST_MYSQL_DSN`, `MLMD_TEST_MYSQL_CA`, `MLMD_TEST_MYSQL_VERSION_PREFIX=8.0.`, `MLMD_TEST_S3_ENDPOINT`, `MLMD_TEST_S3_REGION`, `MLMD_TEST_S3_BUCKET`, `MLMD_TEST_S3_ACCESS_KEY`, `MLMD_TEST_S3_SECRET_KEY`, and `MLMD_TEST_S3_CA` for private trust. Set `MLMD_TEST_EXECUTOR_IMAGE` to the built image and `MLMD_TEST_CONTAINER_ENGINE=podman` when using the build target above.

```sh
go test ./cmd/mlmd-maintenance -run '^TestMaintenanceMySQLBackupRestore$' -count=1 -v
```

The test verifies that fencing terminates the legacy writer's in-flight transaction. With S3 configured, it runs the backup and database verification commands with a separate read-only MySQL account and checks that the verifier rejects insufficient remaining retention. It restores the exact backup version into a clean schema, compares run and task data, and checks that rollback restores both the originally locked and unlocked accounts. Record the image digest and fixture versions. Use the released 3.6 DSPA and the approved storage in downstream qualification before publishing `restoreQualification`.
