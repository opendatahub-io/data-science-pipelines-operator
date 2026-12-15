/*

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
	cryptoTls "crypto/tls"
	"crypto/x509"
	"database/sql"
	b64 "encoding/base64"
	"fmt"

	"time"

	"errors"

	"os"

	"encoding/json"

	"github.com/go-logr/logr"
	"github.com/go-sql-driver/mysql"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/opendatahub-io/data-science-pipelines-operator/controllers/config"
)

const dbSecret = "mariadb/generated-secret/secret.yaml.tmpl"

var mariadbTemplates = []string{
	"mariadb/default/deployment.yaml.tmpl",
	"mariadb/default/pvc.yaml.tmpl",
	"mariadb/default/service.yaml.tmpl",
	"mariadb/default/mariadb-sa.yaml.tmpl",
	"mariadb/default/networkpolicy.yaml.tmpl",
	"mariadb/default/tls-config.yaml.tmpl",
}

// tLSClientConfig creates and returns a TLS client configuration that includes
// a set of custom CA certificates for secure communication. It reads CA
// certificates from the environment variable `SSL_CERT_FILE` if it is set,
// and appends any additional certificates passed as input.
//
// Parameters:
//
//	pems [][]byte: PEM-encoded certificates to be appended to the
//	root certificate pool.
//
// Returns:
//
//	*cryptoTls.Config: A TLS configuration with the certificates set to the updated
//	certificate pool.
//	error: An error if there is a failure in parsing any of the provided PEM
//	certificates, or nil if successful.
func tLSClientConfig(pems [][]byte) (*cryptoTls.Config, error) {
	rootCertPool := x509.NewCertPool()

	if f := os.Getenv("SSL_CERT_FILE"); f != "" {
		data, err := os.ReadFile(f)
		if err == nil {
			rootCertPool.AppendCertsFromPEM(data)
		}
	}

	for _, pem := range pems {
		if ok := rootCertPool.AppendCertsFromPEM(pem); !ok {
			return nil, fmt.Errorf("error parsing CA Certificate, ensure provided certs are in valid PEM format")
		}
	}

	tlsConfig := &cryptoTls.Config{
		RootCAs: rootCertPool,
	}
	return tlsConfig, nil
}

func createMySQLConfig(user, password string, mysqlServiceHost string,
	mysqlServicePort string, dbName string, mysqlExtraParams map[string]string) *mysql.Config {

	params := map[string]string{
		"charset":   "utf8",
		"parseTime": "True",
		"loc":       "Local",
	}

	for k, v := range mysqlExtraParams {
		params[k] = v
	}

	return &mysql.Config{
		User:                 user,
		Passwd:               password,
		Net:                  "tcp",
		Addr:                 fmt.Sprintf("%s:%s", mysqlServiceHost, mysqlServicePort),
		Params:               params,
		DBName:               dbName,
		AllowNativePasswords: true,
		// Defense-in-depth: explicitly disable dangerous driver options.
		// These are re-applied after FormatDSN+ParseDSN normalization in
		// ConnectAndQueryDatabase to ensure they cannot be overridden.
		AllowAllFiles:            false,
		AllowCleartextPasswords:  false,
		AllowOldPasswords:        false,
		AllowFallbackToPlaintext: false,
	}
}

var ConnectAndQueryDatabase = func(
	host string,
	log logr.Logger,
	port, username, password, dbname, tls string,
	dbConnectionTimeout time.Duration,
	pemCerts [][]byte,
	extraParams map[string]string) (bool, error) {

	mysqlConfig := createMySQLConfig(
		username,
		password,
		host,
		port,
		"",
		extraParams,
	)

	// Create a context with a timeout
	ctx, cancel := context.WithTimeout(context.Background(), dbConnectionTimeout)
	defer cancel()

	var tlsConfig *cryptoTls.Config
	switch tls {
	case "false", "":
		log.Info("WARNING: database TLS is disabled; the database connection is not encrypted")
	case "true":
		var err error
		tlsConfig, err = tLSClientConfig(pemCerts)
		if err != nil {
			log.Info(fmt.Sprintf("Encountered error when processing custom ca bundle, Error: %v", err))
			return false, err
		}
	case "skip-verify", "preferred":
		log.Info("WARNING: database TLS mode does not provide reliable security; use tls=true with a trusted CA bundle")
		tlsConfig = &cryptoTls.Config{InsecureSkipVerify: true}
	default:
		log.Info("WARNING: database TLS mode is not recognized; the database connection may not be encrypted")
	}

	// Only register a custom TLS config for the verified "true" mode.
	if tlsConfig != nil {
		err := mysql.RegisterTLSConfig("custom", tlsConfig)
		if err != nil {
			return false, err
		}
		mysqlConfig.TLSConfig = "custom"
		delete(mysqlConfig.Params, "tls") // prevent Params["tls"] from overwriting TLSConfig during normalization
	}

	// Normalize the config: FormatDSN+ParseDSN extracts driver-recognized
	// keys (tls, timeout, readTimeout, collation, etc.) from the Params map
	// into their corresponding Config struct fields. Without this, NewConnector
	// would leave them in Params and handleParams would send them as invalid
	// SET statements to MariaDB. Only true server-side variables (like
	// sql_mode) remain in Params after normalization.
	normalized, err := mysql.ParseDSN(mysqlConfig.FormatDSN())
	if err != nil {
		return false, err
	}
	normalized.AllowAllFiles = false
	normalized.AllowCleartextPasswords = false
	normalized.AllowOldPasswords = false
	normalized.AllowFallbackToPlaintext = false

	connector, err := mysql.NewConnector(normalized)
	if err != nil {
		return false, err
	}
	db := sql.OpenDB(connector)
	defer db.Close()

	testStatement := "SELECT 1;"
	_, err = db.QueryContext(ctx, testStatement)
	if err != nil {
		return false, err
	}
	return true, nil
}

func (r *DSPAReconciler) isDatabaseAccessible(dsp *dspav1.DataSciencePipelinesApplication,
	params *DSPAParams) (bool, error) {
	log := r.Log.WithValues("namespace", dsp.Namespace).WithValues("dspa_name", dsp.Name)

	if params.DatabaseHealthCheckDisabled(dsp) {
		infoMessage := "Database health check disabled, assuming database is available and ready."
		log.V(1).Info(infoMessage)
		return true, nil
	}

	log.Info("Performing Database Health Check")
	databaseSpecified := dsp.Spec.Database != nil
	usingExternalDB := params.UsingExternalDB(dsp)
	usingMariaDB := !databaseSpecified || dsp.Spec.Database.MariaDB != nil
	if !usingMariaDB && !usingExternalDB {
		errorMessage := "could not connect to database: unsupported type"
		log.Info(errorMessage)
		return false, errors.New(errorMessage)
	}

	decodePass, _ := b64.StdEncoding.DecodeString(params.DBConnection.Password)
	dbConnectionTimeout := config.GetDurationConfigWithDefault(config.DBConnectionTimeoutConfigName, config.DefaultDBConnectionTimeout)
	if params.DBConnection.Engine == dspav1.DatabaseEnginePostgreSQL {
		err := checkPostgreSQL(params.DBConnection, string(decodePass), params.DBConnection.PostgreSQLOptions, params.APICustomPemCerts, dbConnectionTimeout)
		return err == nil, err
	}

	var extraParamsJson map[string]string
	err := json.Unmarshal([]byte(params.DBConnection.ExtraParams), &extraParamsJson)
	if err != nil {
		log.Info(fmt.Sprintf("Could not parse tls config in ExtraParams, if setting CustomExtraParams, ensure the JSON string is well-formed. Error: %v", err))
		return false, err
	}

	// tls can be true, false, skip-verify, or preferred.
	// we default to true if it's an externalDB, false otherwise
	// (if not specified via CustomExtraParams)
	tls := "false"
	if usingExternalDB {
		tls = "true"
	}

	// Override tls with the value in ExtraParams, if specified
	// If users have specified a CustomExtraParams field, have to
	// check for "tls" existence because users may choose to  leave
	// out the "tls" param
	if val, ok := extraParamsJson["tls"]; ok {
		tls = val
	}

	log.V(1).Info(fmt.Sprintf("Attempting Database Heath Check connection (with timeout: %s)", dbConnectionTimeout))

	dbHealthCheckPassed, err := ConnectAndQueryDatabase(
		params.DBConnection.Host,
		log,
		params.DBConnection.Port,
		params.DBConnection.Username,
		string(decodePass),
		params.DBConnection.DBName,
		tls,
		dbConnectionTimeout,
		params.APICustomPemCerts,
		extraParamsJson)

	if err != nil {
		log.Info(fmt.Sprintf("Unable to connect to Database: %v", err))
		return false, err
	}

	if dbHealthCheckPassed {
		log.Info("Database Health Check Successful")
	}

	return dbHealthCheckPassed, err
}

func (r *DSPAReconciler) ReconcileDatabase(ctx context.Context, dsp *dspav1.DataSciencePipelinesApplication,
	params *DSPAParams) error {

	log := r.Log.WithValues("namespace", dsp.Namespace).WithValues("dspa_name", dsp.Name)
	databaseSpecified := dsp.Spec.Database != nil
	// DB field can be specified as an empty obj, confirm that subfields are also specified
	// By default if Database is empty, we deploy mariadb
	externalDBSpecified := params.UsingExternalDB(dsp)
	mariaDBSpecified := dsp.Spec.Database.MariaDB != nil
	defaultDBRequired := !databaseSpecified || (!externalDBSpecified && !mariaDBSpecified)

	deployMariaDB := mariaDBSpecified && dsp.Spec.Database.MariaDB.Deploy
	// Default DB is currently MariaDB as well, but storing these bools seperately in case that changes
	deployDefaultDB := !databaseSpecified || defaultDBRequired

	externalDBCredentialsProvided := externalDBSpecified && (dsp.Spec.Database.ExternalDB.PasswordSecret != nil)
	mariaDBCredentialsProvided := mariaDBSpecified && (dsp.Spec.Database.MariaDB.PasswordSecret != nil)
	databaseCredentialsProvided := externalDBCredentialsProvided || mariaDBCredentialsProvided

	// If external db is specified, it takes precedence
	if externalDBSpecified {
		log.Info("Using externalDB, bypassing database deployment.")
	} else if deployMariaDB || deployDefaultDB {
		if !databaseCredentialsProvided {
			err := r.Apply(dsp, params, dbSecret)
			if err != nil {
				return err
			}
		}
		log.Info("Applying mariaDB resources.")
		for _, template := range mariadbTemplates {
			err := r.Apply(dsp, params, template)
			if err != nil {
				return err
			}
		}
		// If no database was not specified, deploy mariaDB by default.
		// Update the CR with the state of mariaDB to accurately portray
		// desired state.
		if !databaseSpecified {
			dsp.Spec.Database = &dspav1.Database{}
		}
		if !databaseSpecified || defaultDBRequired {
			dsp.Spec.Database.MariaDB = params.MariaDB.DeepCopy()
			dsp.Spec.Database.MariaDB.Deploy = true
			if err := r.Update(ctx, dsp); err != nil {
				return err
			}
		}
	} else {
		log.Info("No externalDB detected, and mariaDB disabled. " +
			"skipping Application of DB Resources")
		return nil
	}
	log.Info("Finished applying Database Resources")

	return nil
}
