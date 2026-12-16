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
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
)

func (db *DBConnection) setupPostgreSQL(database *dspav1.Database) error {
	if database.MariaDB != nil && database.MariaDB.Deploy {
		return errors.New("spec.database.mariaDB.deploy must be false when externalDB.engine is postgresql")
	}
	if db.Host == "" || strings.ContainsAny(db.Host, "/,\\ \t\r\n\x00") {
		return errors.New("spec.database.externalDB.host must specify a single PostgreSQL hostname or IP address")
	}
	if strings.TrimSpace(db.Username) == "" || strings.ContainsRune(db.Username, 0) {
		return errors.New("spec.database.externalDB.username must specify a PostgreSQL user")
	}
	if strings.TrimSpace(db.DBName) == "" || strings.ContainsRune(db.DBName, 0) {
		return errors.New("spec.database.externalDB.pipelineDBName must specify a PostgreSQL database")
	}

	db.Engine = dspav1.DatabaseEnginePostgreSQL
	setStringDefault("5432", &db.Port)
	port, err := strconv.ParseUint(db.Port, 10, 16)
	if err != nil || port == 0 {
		return errors.New("spec.database.externalDB.port must be an integer from 1 to 65535")
	}
	db.Port = strconv.FormatUint(port, 10)

	db.Schema = database.ExternalDB.Schema
	setStringDefault("public", &db.Schema)
	if strings.TrimSpace(db.Schema) == "" || len(db.Schema) > 63 || strings.ContainsRune(db.Schema, 0) || db.Schema == "$user" {
		return errors.New("spec.database.externalDB.schema must specify a PostgreSQL schema name of up to 63 bytes")
	}

	options := map[string]string{"sslmode": "verify-full"}
	if database.CustomExtraParams != nil {
		var custom map[string]*string
		if err := json.Unmarshal([]byte(*database.CustomExtraParams), &custom); err != nil || custom == nil {
			return errors.New("spec.database.customExtraParams must be a JSON object with string values")
		}
		for key, entry := range custom {
			if entry == nil {
				return fmt.Errorf("spec.database.customExtraParams value for %q must be a string", key)
			}
			value := *entry
			switch key {
			case "sslmode":
				switch value {
				case "verify-full", "disable":
				default:
					return errors.New("spec.database.customExtraParams.sslmode must be verify-full or disable for PostgreSQL")
				}
			case "connect_timeout":
				if _, err := strconv.ParseUint(value, 10, 31); err != nil {
					return errors.New("spec.database.customExtraParams.connect_timeout must be a nonnegative number of seconds")
				}
			case "application_name":
				if strings.ContainsRune(value, 0) {
					return errors.New("spec.database.customExtraParams.application_name cannot contain a NUL character")
				}
			default:
				return fmt.Errorf("spec.database.customExtraParams contains unsupported PostgreSQL parameter %q", key)
			}
			options[key] = value
		}
	}

	db.PostgreSQLOptions = options
	return nil
}

func (p *DSPAParams) setAPIServerPostgreSQLConfig() error {
	db := p.DBConnection
	options := maps.Clone(db.PostgreSQLOptions)
	options["search_path"] = pgx.Identifier{db.Schema}.Sanitize()
	if options["sslmode"] == "verify-full" {
		options["sslrootcert"] = "system"
		if p.CustomCABundle != nil {
			options["sslrootcert"] = p.PiplinesCABundleMountPath
		}
	}
	extraParams, err := json.Marshal(options)
	if err != nil {
		return err
	}

	connection := map[string]string{
		"Host":   db.Host,
		"Port":   db.Port,
		"User":   db.Username,
		"DBName": db.DBName,
	}
	configJSON := map[string]any{"SkipDatabaseCreation": true, "ExtraParams": json.RawMessage(extraParams)}
	env := map[string]string{
		"DBDRIVERNAME": "pgx",
		"DBCONFIG_POSTGRESQLCONFIG_SKIPDATABASECREATION": "true",
		"DBCONFIG_POSTGRESQLCONFIG_EXTRAPARAMS":          strings.ReplaceAll(string(extraParams), "$", "$$"),
	}
	for key, value := range connection {
		configJSON[key] = value
		// Escape dollar signs so Kubernetes passes literal connection settings.
		env["DBCONFIG_POSTGRESQLCONFIG_"+strings.ToUpper(key)] = strings.ReplaceAll(value, "$", "$$")
	}
	encoded, err := json.Marshal(configJSON)
	if err != nil {
		return err
	}
	p.APIServerPostgreSQLConfigJSON = string(encoded)
	p.APIServerPostgreSQLEnv = env
	return nil
}

func postgreSQLHealthCheckConfig(db DBConnection, password string, options map[string]string, caCerts [][]byte) (*pgx.ConnConfig, error) {
	params := url.Values{
		"host":                 {db.Host},
		"port":                 {db.Port},
		"user":                 {db.Username},
		"password":             {password},
		"dbname":               {db.DBName},
		"sslmode":              {options["sslmode"]},
		"sslrootcert":          {""},
		"sslcert":              {""},
		"sslkey":               {""},
		"sslnegotiation":       {"postgres"},
		"target_session_attrs": {"any"},
	}
	if params.Get("sslmode") == "verify-full" && len(caCerts) == 0 {
		params.Set("sslrootcert", "system")
	}
	connectTimeout := options["connect_timeout"]
	if connectTimeout == "" {
		connectTimeout = "0"
	}
	params.Set("connect_timeout", connectTimeout)

	cfg, err := pgx.ParseConfig("postgresql://?" + params.Encode())
	if err != nil {
		// Driver configuration errors can embed the DSN.
		return nil, errors.New("could not configure PostgreSQL connection or TLS trust")
	}
	if cfg.TLSConfig != nil {
		cfg.TLSConfig.MinVersion = tls.VersionTLS12
	}
	if params.Get("sslmode") == "verify-full" && len(caCerts) > 0 {
		// Match the API server's trust when it uses the mounted CA bundle.
		cfg.TLSConfig.RootCAs = x509.NewCertPool()
		for _, pem := range caCerts {
			if !cfg.TLSConfig.RootCAs.AppendCertsFromPEM(pem) {
				return nil, errors.New("PostgreSQL TLS configuration contains an invalid CA certificate")
			}
		}
	}
	// Keep the probe independent of any session settings inherited by the operator.
	cfg.RuntimeParams = map[string]string{"search_path": pgx.Identifier{db.Schema}.Sanitize()}
	if name := options["application_name"]; name != "" {
		cfg.RuntimeParams["application_name"] = name
	}
	return cfg, nil
}

func checkPostgreSQL(db DBConnection, password string, options map[string]string, caCerts [][]byte, timeout time.Duration) error {
	cfg, err := postgreSQLHealthCheckConfig(db, password, options, caCerts)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return postgreSQLConnectionError(err, db.DBName)
	}
	defer conn.Close(ctx)

	const query = `SELECT pg_catalog.has_schema_privilege(oid, 'USAGE'),
		pg_catalog.has_schema_privilege(oid, 'CREATE'),
		pg_catalog.current_setting('transaction_read_only') = 'on'
		FROM pg_catalog.pg_namespace WHERE nspname::text = $1`
	var canUseSchema, canCreateInSchema, readOnly bool
	err = conn.QueryRow(ctx, query, db.Schema).Scan(&canUseSchema, &canCreateInSchema, &readOnly)
	if err := postgreSQLSchemaCheckResult(db, canUseSchema, canCreateInSchema, err); err != nil {
		return err
	}
	if readOnly {
		return fmt.Errorf("PostgreSQL session for database %q is read-only and must allow writes", db.DBName)
	}
	return nil
}

func postgreSQLSchemaCheckResult(db DBConnection, canUseSchema, canCreateInSchema bool, err error) error {
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return fmt.Errorf("PostgreSQL schema %q does not exist in database %q", db.Schema, db.DBName)
	case err != nil:
		const message = "could not check PostgreSQL schema %q in database %q"
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
			return fmt.Errorf(message+" (SQLSTATE %s)", db.Schema, db.DBName, pgErr.Code)
		}
		if cause := postgreSQLTransportCause(err); cause != nil {
			return fmt.Errorf(message+": %w", db.Schema, db.DBName, cause)
		}
		return fmt.Errorf(message, db.Schema, db.DBName)
	case !canUseSchema:
		return fmt.Errorf("PostgreSQL role requires USAGE on schema %q in database %q", db.Schema, db.DBName)
	case !canCreateInSchema:
		return fmt.Errorf("PostgreSQL role requires CREATE on schema %q in database %q", db.Schema, db.DBName)
	default:
		return nil
	}
}

func postgreSQLConnectionError(err error, database string) error {
	const message = "could not connect to PostgreSQL database %q"
	if errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err) {
		return fmt.Errorf("PostgreSQL connection to database %q timed out", database)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch {
		case strings.HasPrefix(pgErr.Code, "28"):
			return errors.New("PostgreSQL authentication failed")
		case pgErr.Code == "3D000":
			return fmt.Errorf("PostgreSQL database %q does not exist", database)
		case pgErr.Code == "42501":
			return fmt.Errorf("PostgreSQL role cannot connect to database %q", database)
		default:
			return fmt.Errorf(message+" (SQLSTATE %s)", database, pgErr.Code)
		}
	}
	// pgx can surface TLS handshake errors during the PostgreSQL startup write.
	errText := err.Error()
	if strings.Contains(errText, "tls: protocol version not supported") ||
		strings.Contains(errText, "tls: server selected unsupported protocol version") {
		return errors.New("PostgreSQL TLS protocol version mismatch. The endpoint must support TLS 1.2 or newer.")
	}
	var certErr *tls.CertificateVerificationError
	// pgx reports a server's refusal to negotiate TLS as an untyped error.
	if errors.As(err, &certErr) || strings.Contains(errText, "tls error:") {
		return errors.New("PostgreSQL TLS negotiation or certificate verification failed")
	}
	if cause := postgreSQLTransportCause(err); cause != nil {
		return fmt.Errorf(message+": %w", database, cause)
	}
	return fmt.Errorf(message, database)
}

// Extract the transport error without including pgx's connection or query context in status.
func postgreSQLTransportCause(err error) error {
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled, io.EOF, io.ErrUnexpectedEOF, net.ErrClosed} {
		if errors.Is(err, cause) {
			return cause
		}
	}
	if netErr, ok := errors.AsType[*net.OpError](err); ok {
		return netErr
	}
	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok {
		return dnsErr
	}
	return nil
}
