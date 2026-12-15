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
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
	corev1 "k8s.io/api/core/v1"
	apierrs "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	mlmdCredentialBinding = "datasciencepipelinesapplications.opendatahub.io/preflight-database-binding"
	mlmdCredentialReady   = "datasciencepipelinesapplications.opendatahub.io/preflight-credential-ready"
	mlmdCredentialImage   = "datasciencepipelinesapplications.opendatahub.io/preflight-database-image"
	mlmdCredentialDigests = "datasciencepipelinesapplications.opendatahub.io/preflight-database-digests"
)

var (
	mlmdGeneratedUser     = regexp.MustCompile(`^dspo_mlmd_[a-z2-7]{20}$`)
	mlmdGeneratedPassword = regexp.MustCompile(`^[A-Z2-7]{26,}$`)
	mlmdGrantSchema       = regexp.MustCompile(`^[A-Za-z0-9_$%-]{1,64}$`)
)

func mlmdCredentialPending(secret *corev1.Secret) bool {
	return secret.Annotations[mlmdCredentialBinding] != "" && secret.Annotations[mlmdCredentialReady] != "true"
}

func (r *DSPAReconciler) provisionMLMDPreflightCredential(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, profile *corev1.ConfigMap, secret *corev1.Secret, images map[string]string) (*corev1.Secret, error) {
	destination := mlmdDatabaseEndpoint(dspa)
	source, _, err := r.legacyMLMDSQLSource(ctx, dspa)
	if err != nil || source.Port != destination.Port ||
		mlmdCanonicalServiceHost(source.Host, dspa.Namespace) != mlmdCanonicalServiceHost(destination.Host, dspa.Namespace) {
		return nil, errors.New("automatic SQL provisioning requires MLMD and KFP on the same managed database")
	}
	image := images["managedDatabaseImage"]
	digests := images["managedDatabaseRuntimeDigests"]
	if image != config.ResolveImage(config.MariaDBImagePath) {
		return nil, errors.New("automatic SQL provisioning requires the bundled MariaDB image")
	}
	db, err := r.inspectMLMDManagedDatabase(ctx, dspa, image, strings.Fields(digests))
	if err != nil || db == nil {
		return nil, errors.New("could not bind SQL provisioning to the managed database")
	}
	pod, err := r.mlmdManagedDatabasePod(ctx, db)
	if err != nil {
		return nil, err
	}

	if secret == nil {
		ca := &corev1.ConfigMap{}
		if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: profile.Namespace, Name: config.OpenshiftServiceCAConfigMapName}, ca); err != nil ||
			ca.Data[config.OpenshiftServiceCAConfigMapKey] == "" {
			return nil, errors.New("the OpenShift service CA is unavailable")
		}
		if profile.UID == "" {
			return nil, errors.New("the preparation ConfigMap has no observed UID")
		}
		dsn := mysql.NewConfig()
		dsn.User = "dspo_mlmd_" + strings.ToLower(rand.Text()[:20])
		dsn.Passwd = rand.Text()
		dsn.Net, dsn.Addr, dsn.DBName, dsn.TLSConfig = "tcp", net.JoinHostPort(destination.Host, destination.Port), destination.DBName, "true"
		secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
			Name: profile.Data["preflightSecret"], Namespace: profile.Namespace,
			Labels: map[string]string{mlmdDSPAUIDLabel: string(dspa.UID)},
			Annotations: map[string]string{
				mlmdCredentialBinding: db.binding, mlmdCredentialImage: image, mlmdCredentialDigests: digests,
			},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1", Kind: "ConfigMap", Name: profile.Name, UID: profile.UID,
			}},
		}, Immutable: ptr.To(true), Data: map[string][]byte{
			"mysql-dsn": []byte(dsn.FormatDSN()), "ca.crt": []byte(ca.Data[config.OpenshiftServiceCAConfigMapKey]),
		}}
		// Persist the random login before SQL so an interrupted reconciliation
		// retries the same account and password.
		if err := r.Create(ctx, secret); err != nil {
			return nil, err
		}
	}
	if !ownsMLMDPreflightCredential(profile, secret) || secret.Annotations[mlmdCredentialBinding] != db.binding {
		return nil, errors.New("the generated credential does not match this managed database")
	}
	dsn, err := mlmdCapacityDSN(secret.Data["mysql-dsn"], destination, dspa.Namespace)
	if err != nil {
		return nil, err
	}
	statements, err := mlmdReadOnlyAccountSQL(dsn.User, dsn.Passwd, destination.DBName, source.DBName)
	if err != nil {
		return nil, err
	}
	current, err := r.mlmdManagedDatabasePod(ctx, db)
	if err != nil || current.UID != pod.UID {
		return nil, errors.New("the managed MariaDB pod changed during credential provisioning")
	}
	if err := r.execMLMDLocalSQL(ctx, current, statements); err != nil {
		return nil, err
	}
	connection, err := openMLMDMeasurementDB(dsn, secret.Data["ca.crt"])
	if err != nil {
		return nil, errors.New("could not configure TLS for the generated SQL account")
	}
	defer connection.Close()
	if err := connection.PingContext(ctx); err != nil {
		return nil, errors.New("could not verify the generated account over TLS")
	}
	updated := secret.DeepCopy()
	updated.Annotations[mlmdCredentialReady] = "true"
	if err := r.Patch(ctx, updated, client.MergeFromWithOptions(secret, client.MergeFromWithOptimisticLock{})); err != nil {
		return nil, err
	}
	return updated, nil
}

func ownsMLMDPreflightCredential(profile *corev1.ConfigMap, secret *corev1.Secret) bool {
	if profile.UID == "" || secret.Labels[mlmdDSPAUIDLabel] != profile.Labels[mlmdDSPAUIDLabel] || secret.Annotations[mlmdCredentialBinding] == "" {
		return false
	}
	for _, owner := range secret.OwnerReferences {
		if owner.APIVersion == "v1" && owner.Kind == "ConfigMap" && owner.Name == profile.Name && owner.UID == profile.UID {
			return true
		}
	}
	return false
}

func mlmdReadOnlyAccountSQL(user, password, destinationSchema, sourceSchema string) (string, error) {
	if !mlmdGeneratedUser.MatchString(user) || !mlmdGeneratedPassword.MatchString(password) ||
		!mlmdGrantSchema.MatchString(destinationSchema) || !mlmdGrantSchema.MatchString(sourceSchema) {
		return "", errors.New("invalid generated credential or schema name")
	}
	account := "'" + user + "'@'%'"
	// The MariaDB capacity check reads InnoDB tablespace metadata via PROCESS.
	query := "CREATE USER IF NOT EXISTS " + account + " IDENTIFIED BY '" + password + "' REQUIRE SSL;\n" +
		"GRANT PROCESS ON *.* TO " + account + ";\n"
	escape := strings.NewReplacer("_", "\\_", "%", "\\%")
	query += fmt.Sprintf("GRANT SELECT ON `%s`.* TO %s;\n", escape.Replace(destinationSchema), account)
	if sourceSchema != destinationSchema {
		query += fmt.Sprintf("GRANT SELECT ON `%s`.* TO %s;\n", escape.Replace(sourceSchema), account)
	}
	return query, nil
}

func (r *DSPAReconciler) execMLMDLocalSQL(ctx context.Context, pod *corev1.Pod, sql string) error {
	// Send the SQL over stdin so the password never appears in the exec URL.
	command := []string{"mariadb", "--no-defaults", "--protocol=socket", "--user=root", "--batch"}
	if err := r.execMLMDManagedMariaDB(ctx, pod, command, strings.NewReader(sql), nil); err != nil {
		return errors.New("MariaDB local account operation failed")
	}
	return nil
}

func (r *DSPAReconciler) removeMLMDPreflightCredential(ctx context.Context, dspa *dspav1.DataSciencePipelinesApplication, profile *corev1.ConfigMap) error {
	if profile.Data["preflightSecret"] == "" {
		return nil
	}
	secret := &corev1.Secret{}
	if err := r.liveReader().Get(ctx, client.ObjectKey{Namespace: profile.Namespace, Name: profile.Data["preflightSecret"]}, secret); err != nil {
		if apierrs.IsNotFound(err) {
			return nil
		}
		return err
	}
	if !ownsMLMDPreflightCredential(profile, secret) {
		return nil
	}
	db, err := r.inspectMLMDManagedDatabase(ctx, dspa, secret.Annotations[mlmdCredentialImage], strings.Fields(secret.Annotations[mlmdCredentialDigests]))
	if err != nil || db == nil || db.binding != secret.Annotations[mlmdCredentialBinding] {
		return err
	}
	dsn, err := mysql.ParseDSN(string(secret.Data["mysql-dsn"]))
	if err != nil || !mlmdGeneratedUser.MatchString(dsn.User) {
		return errors.New("invalid generated preflight user")
	}
	pod, err := r.mlmdManagedDatabasePod(ctx, db)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return r.execMLMDLocalSQL(ctx, pod, "DROP USER IF EXISTS '"+dsn.User+"'@'%';\n")
}
