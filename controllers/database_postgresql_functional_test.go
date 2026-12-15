//go:build test_all || test_functional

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
	"crypto/rand"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	dspav1 "github.com/opendatahub-io/data-science-pipelines-operator/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPostgreSQLSchemaPrivileges(t *testing.T) {
	dsn := os.Getenv("DSPO_TEST_POSTGRES_ADMIN_DSN")
	if dsn == "" {
		t.Skip("set DSPO_TEST_POSTGRES_ADMIN_DSN to run against a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cfg, err := pgx.ParseConfig(dsn)
	require.NoError(t, redactPostgreSQLTestParseError(err), "could not parse DSPO_TEST_POSTGRES_ADMIN_DSN")
	admin, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)

	suffix := rand.Text()[:26]
	roleName := "dspo_probe_" + suffix
	databaseName := "dspo_pipeline_" + suffix
	schemaName := "Pipeline_" + suffix
	role := pgx.Identifier{roleName}.Sanitize()
	database := pgx.Identifier{databaseName}.Sanitize()
	schema := pgx.Identifier{schemaName}.Sanitize()
	password := rand.Text()
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := admin.Exec(cleanupCtx, "DROP DATABASE IF EXISTS "+database)
		assert.NoError(t, err)
		_, err = admin.Exec(cleanupCtx, "DROP ROLE IF EXISTS "+role)
		assert.NoError(t, err)
		assert.NoError(t, admin.Close(cleanupCtx))
	})
	// rand.Text uses only ASCII letters and digits, so the password is safe as a SQL literal.
	_, err = admin.Exec(ctx, "CREATE ROLE "+role+" LOGIN NOSUPERUSER NOCREATEDB PASSWORD '"+password+"'")
	require.NoError(t, err)
	_, err = admin.Exec(ctx, "CREATE DATABASE "+database)
	require.NoError(t, err)

	pipelineCfg := cfg.Copy()
	pipelineCfg.Database = databaseName
	pipelineAdmin, err := pgx.ConnectConfig(ctx, pipelineCfg)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		assert.NoError(t, pipelineAdmin.Close(cleanupCtx))
	})
	_, err = pipelineAdmin.Exec(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)

	db := DBConnection{
		Host: cfg.Host, Port: strconv.Itoa(int(cfg.Port)), Username: roleName,
		DBName: databaseName, Schema: schemaName,
	}
	options := map[string]string{"sslmode": "disable"}
	t.Run("omitted schema", func(t *testing.T) {
		var canCreate bool
		err := pipelineAdmin.QueryRow(ctx, "SELECT pg_catalog.has_schema_privilege($1::name, 'public', 'CREATE')", roleName).Scan(&canCreate)
		require.NoError(t, err)
		if canCreate {
			t.Skip("requires PostgreSQL 15+ default privileges on public")
		}

		probe := db
		require.NoError(t, probe.setupPostgreSQL(&dspav1.Database{ExternalDB: &dspav1.ExternalDB{}}))
		require.Equal(t, "public", probe.Schema)
		require.ErrorContains(t, checkPostgreSQL(probe, password, options, nil, 5*time.Second), `requires CREATE on schema "public"`)

		_, err = pipelineAdmin.Exec(ctx, "GRANT CREATE ON SCHEMA public TO "+role)
		require.NoError(t, err)
		require.NoError(t, checkPostgreSQL(probe, password, options, nil, 5*time.Second))
	})

	for _, tt := range []struct {
		name  string
		grant string
		want  string
	}{
		{name: "missing schema", want: "does not exist"},
		{name: "CREATE only", grant: "CREATE", want: "requires USAGE"},
		{name: "USAGE only", grant: "USAGE", want: "requires CREATE"},
		{name: "both privileges", grant: "USAGE, CREATE"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			probe := db
			if tt.grant == "" {
				probe.Schema += "_missing"
			} else {
				_, err := pipelineAdmin.Exec(ctx, "REVOKE ALL ON SCHEMA "+schema+" FROM "+role)
				require.NoError(t, err)
				_, err = pipelineAdmin.Exec(ctx, "GRANT "+tt.grant+" ON SCHEMA "+schema+" TO "+role)
				require.NoError(t, err)
			}
			err := checkPostgreSQL(probe, password, options, nil, 5*time.Second)
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.want)
		})
	}

	t.Run("wrong password", func(t *testing.T) {
		err := checkPostgreSQL(db, "wrong-"+password, options, nil, 5*time.Second)
		require.EqualError(t, err, "PostgreSQL authentication failed")
	})

	t.Run("verified TLS", func(t *testing.T) {
		caFile := os.Getenv("DSPO_TEST_POSTGRES_CA_FILE")
		if caFile == "" {
			t.Skip("set DSPO_TEST_POSTGRES_CA_FILE to test a TLS-enabled PostgreSQL server with a certificate for 127.0.0.1 only")
		}
		ca, err := os.ReadFile(caFile)
		require.NoError(t, err)
		tlsOptions := map[string]string{"sslmode": "verify-full"}
		require.NoError(t, checkPostgreSQL(db, password, tlsOptions, [][]byte{ca}, 5*time.Second))

		t.Run("untrusted CA", func(t *testing.T) {
			err := checkPostgreSQL(db, password, tlsOptions, nil, 5*time.Second)
			require.EqualError(t, err, "PostgreSQL TLS negotiation or certificate verification failed")
		})
		t.Run("hostname mismatch", func(t *testing.T) {
			probe := db
			probe.Host = "localhost"
			err := checkPostgreSQL(probe, password, tlsOptions, [][]byte{ca}, 5*time.Second)
			require.EqualError(t, err, "PostgreSQL TLS negotiation or certificate verification failed")
		})
	})

	t.Run("read-only session with both schema privileges", func(t *testing.T) {
		_, err := pipelineAdmin.Exec(ctx, "GRANT USAGE, CREATE ON SCHEMA "+schema+" TO "+role)
		require.NoError(t, err)
		_, err = admin.Exec(ctx, "ALTER ROLE "+role+" SET default_transaction_read_only = on")
		require.NoError(t, err)
		err = checkPostgreSQL(db, password, options, nil, 5*time.Second)
		require.ErrorContains(t, err, "read-only")
	})
}

// Preserve the parse error's reason without logging connection settings.
func redactPostgreSQLTestParseError(err error) error {
	if err == nil {
		return nil
	}
	parseErr, ok := errors.AsType[*pgconn.ParseConfigError](err)
	if !ok {
		return errors.New("invalid PostgreSQL connection settings")
	}
	redacted := *parseErr
	redacted.ConnString = "<redacted>"
	message := redacted.Error()
	if cause := redacted.Unwrap(); cause != nil {
		reason, found := strings.CutSuffix(message, " ("+cause.Error()+")")
		if !found {
			return errors.New("invalid PostgreSQL connection settings")
		}
		message = reason
	}
	return errors.New(message)
}

func TestPostgreSQLTestParseErrorRedaction(t *testing.T) {
	_, err := pgx.ParseConfig("postgresql://localhost/db?password=test-password&connect_timeout=invalid-value")
	require.Error(t, err)
	diagnostic := redactPostgreSQLTestParseError(err)
	require.ErrorContains(t, diagnostic, "invalid connect_timeout")
	assert.NotContains(t, diagnostic.Error(), "test-password")
	assert.NotContains(t, diagnostic.Error(), "invalid-value")
}
