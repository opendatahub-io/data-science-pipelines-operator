/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"io"
	"net"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/go-sql-driver/mysql"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const managedMariaDBDataMount = "/var/lib/mysql"

func (r *DSPAReconciler) measureMLMDManagedCapacity(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, api *appsv1.Deployment, data map[string]string, secret *corev1.Secret) (available, sourceBytes uint64, reason string, err error) {
	database := mlmdDatabaseEndpoint(dspa)
	apiEnv := mlmdLiteralEnv(api.Spec.Template.Spec.Containers, mlmdAPIContainer)
	legacyWriter := apiEnv["DBCONFIG_MYSQLCONFIG_USER"]
	destination, err := mlmdCapacityDSN(secret.Data["mysql-dsn"], database, dspa.Namespace, legacyWriter)
	if err != nil || legacyWriter == "" || destination.Addr != net.JoinHostPort(database.Host, database.Port) {
		return 0, 0, "PreflightCredentialsUnavailable", errors.New("the dedicated destination credential must use the exact managed database DNS endpoint")
	}

	source, writer, err := r.legacyMLMDSQLSource(ctx, dspa)
	if err != nil {
		return 0, 0, "MLMDSourceCapacityUnavailable", err
	}
	sourceConfig := destination
	if sourceDSN := secret.Data["mlmd-mysql-dsn"]; len(sourceDSN) > 0 {
		sourceConfig, err = mlmdCapacityDSN(sourceDSN, source, dspa.Namespace, writer, legacyWriter)
		if err != nil {
			return 0, 0, "PreflightCredentialsUnavailable", err
		}
	} else if sourceConfig.User == writer ||
		mlmdCanonicalServiceHost(source.Host, dspa.Namespace) != mlmdCanonicalServiceHost(database.Host, dspa.Namespace) ||
		source.Port != database.Port {
		return 0, 0, "PreflightCredentialsUnavailable", errors.New("a separate source SQL credential is required")
	}
	sourceBytes, err = mlmdSchemaAllocatedBytes(ctx, sourceConfig, secret.Data["ca.crt"], source.DBName)
	if err != nil {
		return 0, 0, "MLMDSourceCapacityUnavailable", err
	}

	db, err := r.inspectMLMDManagedDatabase(ctx, dspa, data["managedDatabaseImage"], strings.Fields(data["managedDatabaseRuntimeDigests"]))
	if err != nil || db == nil {
		return 0, 0, "ManagedDatabaseCapacityUnavailable", errors.New("cannot verify the managed database storage")
	}
	pod, err := r.mlmdManagedDatabasePod(ctx, db)
	if err != nil {
		return 0, 0, "ManagedDatabaseCapacityUnavailable", err
	}
	destinationDB, err := openMLMDMeasurementDB(destination, secret.Data["ca.crt"])
	if err != nil {
		return 0, 0, "ManagedDatabaseCapacityUnavailable", err
	}
	defer destinationDB.Close()
	var dataDir string
	if err := destinationDB.QueryRowContext(ctx, "SELECT @@datadir").Scan(&dataDir); err != nil ||
		!mlmdDataDirUsesMount(pod, dataDir) {
		return 0, 0, "ManagedDatabaseCapacityUnavailable", errors.New("MariaDB data directory is outside the verified PVC mount")
	}
	available, err = r.mlmdMariaDBFreeBytes(ctx, pod)
	if err != nil {
		return 0, 0, "ManagedDatabaseCapacityUnavailable", err
	}
	current := &corev1.Pod{}
	if err := r.liveReader().Get(ctx, client.ObjectKeyFromObject(pod), current); err != nil ||
		current.UID != pod.UID || current.DeletionTimestamp != nil ||
		!podContainerUsesDigest(current, "mariadb", db.runtimeDigests...) {
		return 0, 0, "ManagedDatabaseCapacityUnavailable", errors.New("the MariaDB pod changed during measurement")
	}
	return available, sourceBytes, "", nil
}

func (r *DSPAReconciler) legacyMLMDSQLSource(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication) (DBConnection, string, error) {
	metadata := &appsv1.Deployment{}
	key := client.ObjectKey{Namespace: dspa.Namespace, Name: "ds-pipeline-metadata-grpc-" + dspa.Name}
	if err := r.liveReader().Get(ctx, key, metadata); err != nil || !ownedByThisDSPA(metadata, dspa) || !legacyAPIAvailable(metadata) {
		return DBConnection{}, "", errors.New("cannot verify the MLMD Deployment")
	}
	env := mlmdLiteralEnv(metadata.Spec.Template.Spec.Containers, "container")
	source := DBConnection{Host: env["MYSQL_HOST"], Port: env["MYSQL_PORT"], DBName: env["MYSQL_DATABASE"]}
	if source.Host == "" || source.Port == "" || source.DBName == "" {
		return DBConnection{}, "", errors.New("the MLMD SQL endpoint is missing")
	}
	writer := env["MYSQL_USER"]
	if writer == "" {
		writer = env["DBCONFIG_USER"]
	}
	return source, writer, nil
}

func (r *DSPAReconciler) mlmdManagedDatabasePod(ctx context.Context, db *mlmdManagedDatabaseState) (*corev1.Pod, error) {
	ready, err := r.readyMLMDManagedDatabasePods(ctx, db)
	if err != nil || len(ready) != 1 {
		return nil, errors.New("expected exactly one verified MariaDB pod")
	}
	pods, err := r.liveMLMDDeploymentPods(ctx, db.deployment)
	if err != nil || len(pods) != 1 || pods[0].UID != ready[0] ||
		!podContainerUsesDigest(&pods[0], "mariadb", db.runtimeDigests...) ||
		!mlmdMariaDBDataUsesClaim(&pods[0], db.deployment.Name) {
		return nil, errors.New("cannot verify the MariaDB data mount")
	}
	return &pods[0], nil
}

func mlmdCapacityDSN(raw []byte, expected DBConnection, namespace string, writers ...string) (*mysql.Config, error) {
	cfg, err := mysql.ParseDSN(strings.TrimSpace(string(raw)))
	if err != nil || cfg.Net != "tcp" || cfg.TLSConfig != "true" || cfg.AllowFallbackToPlaintext ||
		cfg.User == "" || cfg.Passwd == "" || cfg.DBName != expected.DBName || slices.Contains(writers, cfg.User) ||
		cfg.MultiStatements || cfg.InterpolateParams || len(cfg.Params) != 0 {
		return nil, errors.New("capacity measurement needs a dedicated SQL account with verified TLS")
	}
	host, port, err := net.SplitHostPort(cfg.Addr)
	if err != nil || port != expected.Port ||
		mlmdCanonicalServiceHost(host, namespace) != mlmdCanonicalServiceHost(expected.Host, namespace) {
		return nil, errors.New("capacity credential endpoint does not match the source Deployment")
	}
	return cfg, nil
}

func mlmdCanonicalServiceHost(host, namespace string) string {
	if !strings.Contains(host, ".") {
		return host + "." + namespace + ".svc.cluster.local"
	}
	if strings.HasSuffix(host, "."+namespace+".svc") {
		return host + ".cluster.local"
	}
	return host
}

func openMLMDMeasurementDB(cfg *mysql.Config, ca []byte) (*sql.DB, error) {
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	if len(ca) != 0 && !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid SQL CA bundle")
	}
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return nil, err
	}
	cfg.TLS = &tls.Config{RootCAs: roots, ServerName: host, MinVersion: tls.VersionTLS12}
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, err
	}
	return sql.OpenDB(connector), nil
}

func mlmdSchemaAllocatedBytes(ctx context.Context, cfg *mysql.Config, ca []byte, schema string) (uint64, error) {
	db, err := openMLMDMeasurementDB(cfg, ca)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var allocated uint64
	err = db.QueryRowContext(ctx, `SELECT COALESCE(SUM(COALESCE(DATA_LENGTH,0) + COALESCE(INDEX_LENGTH,0)),0)
		FROM information_schema.TABLES WHERE BINARY TABLE_SCHEMA=BINARY ?`, schema).Scan(&allocated)
	if err != nil || allocated == 0 {
		return 0, errors.New("could not read the MLMD schema allocation")
	}
	return allocated, nil
}

func mlmdMariaDBDataUsesClaim(pod *corev1.Pod, claim string) bool {
	for _, container := range pod.Spec.Containers {
		if container.Name != "mariadb" {
			continue
		}
		for _, mount := range container.VolumeMounts {
			if mount.MountPath == managedMariaDBDataMount && mount.SubPath == "" && mount.SubPathExpr == "" {
				return slices.ContainsFunc(pod.Spec.Volumes, func(volume corev1.Volume) bool {
					return volume.Name == mount.Name && volume.PersistentVolumeClaim != nil &&
						volume.PersistentVolumeClaim.ClaimName == claim
				})
			}
		}
	}
	return false
}

func mlmdDataDirUsesMount(pod *corev1.Pod, dataDir string) bool {
	dataDir = path.Clean(dataDir)
	if dataDir != managedMariaDBDataMount && !strings.HasPrefix(dataDir, managedMariaDBDataMount+"/") {
		return false
	}
	for _, container := range pod.Spec.Containers {
		if container.Name != "mariadb" {
			continue
		}
		for _, mount := range container.VolumeMounts {
			mountPath := path.Clean(mount.MountPath)
			if strings.HasPrefix(mountPath, managedMariaDBDataMount+"/") &&
				(dataDir == mountPath || strings.HasPrefix(dataDir, mountPath+"/")) {
				return false
			}
		}
		return true
	}
	return false
}

func (r *DSPAReconciler) mlmdMariaDBFreeBytes(ctx context.Context, pod *corev1.Pod) (uint64, error) {
	var output bytes.Buffer
	if err := r.execMLMDManagedMariaDB(ctx, pod, []string{"df", "-P", "-B1", managedMariaDBDataMount}, nil, &output); err != nil {
		return 0, err
	}
	return parseMLMDAvailableBytes(output.String())
}

func (r *DSPAReconciler) execMLMDManagedMariaDB(ctx context.Context, pod *corev1.Pod, command []string, input io.Reader, output io.Writer) error {
	if r.mlmdRESTConfig == nil {
		return errors.New("Kubernetes exec transport is unavailable")
	}
	kube, err := kubernetes.NewForConfig(r.mlmdRESTConfig)
	if err != nil {
		return err
	}
	url := kube.CoreV1().RESTClient().Post().Namespace(pod.Namespace).Resource("pods").Name(pod.Name).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: "mariadb", Command: command, Stdin: input != nil, Stdout: output != nil, Stderr: true,
		}, scheme.ParameterCodec).URL()
	executor, err := remotecommand.NewSPDYExecutor(r.mlmdRESTConfig, "POST", url)
	if err != nil {
		return err
	}
	return executor.StreamWithContext(ctx, remotecommand.StreamOptions{Stdin: input, Stdout: output, Stderr: io.Discard})
}

func parseMLMDAvailableBytes(output string) (uint64, error) {
	lines := strings.Split(strings.TrimSpace(output), "\n")
	if len(lines) == 2 {
		fields := strings.Fields(lines[1])
		if len(fields) == 6 && fields[5] == managedMariaDBDataMount {
			if available, err := strconv.ParseUint(fields[3], 10, 64); err == nil && available != 0 {
				return available, nil
			}
		}
	}
	return 0, errors.New("could not read free bytes on the MariaDB data mount")
}
