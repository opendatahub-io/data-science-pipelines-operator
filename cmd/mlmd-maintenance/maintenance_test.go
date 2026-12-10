// Copyright 2026.
//
// Licensed under the Apache License, Version 2.0.

package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMaintenanceMySQLBackupRestore(t *testing.T) {
	testMaintenanceBackupRestore(t, "MLMD_TEST_MYSQL_DSN", "MLMD_TEST_MYSQL_CA", false)
}

func TestMaintenanceMariaDBBackupRestore(t *testing.T) {
	testMaintenanceBackupRestore(t, "MLMD_TEST_MARIADB_DSN", "MLMD_TEST_MARIADB_CA", true)
}

func testMaintenanceBackupRestore(t *testing.T, dsnVariable, caVariable string, mariaDB bool) {
	t.Helper()
	dsn := os.Getenv(dsnVariable)
	if dsn == "" {
		t.Skipf("set %s and %s for a disposable loopback server", dsnVariable, caVariable)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	directory := t.TempDir()
	ca, err := os.ReadFile(os.Getenv(caVariable))
	require.NoError(t, err)
	writeFixture(t, directory, "mysql-ca.crt", ca)
	cfg, err := mysql.ParseDSN(dsn)
	require.NoError(t, err)
	host, _, err := net.SplitHostPort(cfg.Addr)
	require.NoError(t, err)
	require.True(t, net.ParseIP(host).IsLoopback(), "fixture must target loopback")
	writeFixture(t, directory, "admin-dsn", []byte(dsn))
	admin, _, err := openMySQL(ctx, directory, "admin-dsn")
	require.NoError(t, err)
	defer admin.Close()

	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	fixturePassword := "Fixture1!" + uuid.NewString()
	schema, metadata, restored := "dspo_source_"+suffix, "dspo_metadata_"+suffix, "dspo_restored_"+suffix
	writer, reader, backupUser, fenceUser := "writer_"+suffix, "reader_"+suffix, "backup_"+suffix, "fence_"+suffix
	verifier := "verifier_" + suffix
	for _, db := range []string{schema, metadata, restored} {
		execFixture(t, admin, "CREATE DATABASE "+quotedIdentifier(db))
		defer execFixture(t, admin, "DROP DATABASE "+quotedIdentifier(db))
	}
	for _, user := range []string{writer, reader, backupUser, fenceUser, verifier} {
		execFixture(t, admin, "CREATE USER "+quotedLiteral(user)+"@'%' IDENTIFIED BY "+quotedLiteral(fixturePassword))
		defer execFixture(t, admin, "DROP USER "+quotedLiteral(user)+"@'%'")
	}
	execFixture(t, admin, "CREATE USER "+quotedLiteral(writer)+"@'192.0.2.1' IDENTIFIED BY "+quotedLiteral(fixturePassword)+" ACCOUNT LOCK")
	defer execFixture(t, admin, "DROP USER "+quotedLiteral(writer)+"@'192.0.2.1'")
	execFixture(t, admin, "GRANT SELECT, INSERT, UPDATE ON "+quotedIdentifier(schema)+".* TO "+quotedLiteral(writer)+"@'%'")
	execFixture(t, admin, "GRANT SELECT ON "+quotedIdentifier(metadata)+".* TO "+quotedLiteral(reader)+"@'%'")
	execFixture(t, admin, "GRANT SELECT, SHOW VIEW ON "+quotedIdentifier(schema)+".* TO "+quotedLiteral(backupUser)+"@'%'")
	execFixture(t, admin, "GRANT SELECT ON "+quotedIdentifier(schema)+".* TO "+quotedLiteral(verifier)+"@'%'")
	maintenancePrivileges := "PROCESS, CREATE USER, CONNECTION_ADMIN, SHOW_ROUTINE"
	if mariaDB {
		maintenancePrivileges = "PROCESS, CREATE USER, CONNECTION ADMIN"
	}
	execFixture(t, admin, "GRANT "+maintenancePrivileges+" ON *.* TO "+quotedLiteral(fenceUser)+"@'%'")
	execFixture(t, admin, "GRANT SELECT, CREATE VIEW, SHOW VIEW, DROP, TRIGGER, EVENT ON "+quotedIdentifier(schema)+".* TO "+quotedLiteral(fenceUser)+"@'%'")
	execFixture(t, admin, "GRANT SELECT ON mysql.user TO "+quotedLiteral(fenceUser)+"@'%'")
	if mariaDB {
		execFixture(t, admin, "GRANT SELECT ON mysql.* TO "+quotedLiteral(fenceUser)+"@'%'")
	} else {
		execFixture(t, admin, "GRANT SELECT ON performance_schema.processlist TO "+quotedLiteral(fenceUser)+"@'%'")
	}
	execFixture(t, admin, "CREATE TABLE "+quotedIdentifier(schema)+".run_details (id INT PRIMARY KEY, state VARCHAR(32)) ENGINE=InnoDB")
	execFixture(t, admin, "CREATE TABLE "+quotedIdentifier(schema)+".tasks (id INT PRIMARY KEY, run_id INT) ENGINE=InnoDB")
	execFixture(t, admin, "CREATE TABLE "+quotedIdentifier(metadata)+".`Type` (id INT PRIMARY KEY) ENGINE=InnoDB")
	execFixture(t, admin, "INSERT INTO "+quotedIdentifier(schema)+".run_details VALUES (1, 'Succeeded')")
	execFixture(t, admin, "INSERT INTO "+quotedIdentifier(schema)+".tasks VALUES (1, 1)")
	execFixture(t, admin, "INSERT INTO "+quotedIdentifier(metadata)+".`Type` VALUES (1)")

	var server, metadataServer, version string
	if mariaDB {
		require.NoError(t, admin.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version))
		require.True(t, qualifiedMariaDBVersion(version))
		execFixture(t, admin, "CREATE DATABASE IF NOT EXISTS dspo_mlmd_identity")
		execFixture(t, admin, "CREATE TABLE IF NOT EXISTS dspo_mlmd_identity.instances (schema_name VARCHAR(64) PRIMARY KEY, instance_id CHAR(64) NOT NULL)")
		for _, db := range []string{schema, metadata} {
			execFixture(t, admin, "INSERT INTO dspo_mlmd_identity.instances VALUES ("+quotedLiteral(db)+", "+quotedLiteral(digest([]byte(db)))+")")
			defer execFixture(t, admin, "DELETE FROM dspo_mlmd_identity.instances WHERE schema_name="+quotedLiteral(db))
		}
		for _, user := range []string{reader, backupUser, fenceUser, verifier} {
			execFixture(t, admin, "GRANT SELECT ON dspo_mlmd_identity.instances TO "+quotedLiteral(user)+"@'%'")
		}
		server, metadataServer = mariaDBIdentityPrefix+digest([]byte(schema)), mariaDBIdentityPrefix+digest([]byte(metadata))
	} else {
		require.NoError(t, admin.QueryRowContext(ctx, "SELECT @@server_uuid, VERSION()").Scan(&server, &version))
		metadataServer = server
	}
	t.Logf("MySQL %s", version)
	if want := os.Getenv("MLMD_TEST_MYSQL_VERSION_PREFIX"); want != "" && !mariaDB {
		require.True(t, strings.HasPrefix(version, want), "test must use the requested MySQL series")
	}
	dbCriteria := configuration{ServerUUID: server, MLMDServerUUID: metadataServer, RetentionSeconds: 3600}
	for key, account := range map[string]struct{ user, database string }{
		"mysql-fence-dsn": {fenceUser, schema}, "mysql-backup-dsn": {backupUser, schema},
		"mlmd-reader-dsn": {reader, metadata}, "writer-dsn": {writer, schema}, "mysql-dsn": {verifier, schema},
	} {
		target := cfg.Clone()
		target.User, target.Passwd, target.DBName = account.user, fixturePassword, account.database
		writeFixture(t, directory, key, []byte(target.FormatDSN()))
	}

	opts := options{
		identity: identity{
			Attempt: suffix, Namespace: "qualification", API: "legacy-api", APIUID: "legacy-api-uid",
			Scheduler: "legacy-scheduler", SchedulerUID: "legacy-scheduler-uid", LegacyWriter: writer, MLMDReader: reader,
			DatabaseIdentity: digest([]byte(cfg.Addr + "/" + schema)), MLMDIdentity: digest([]byte(cfg.Addr + "/" + metadata)),
		},
		credentials: directory, scratch: directory, result: filepath.Join(directory, "result.json"),
		minimumRetention: time.Minute,
	}
	store, realStorage := maintenanceTestStore(t, directory, &dbCriteria)
	execute := func(action string) (result, error) {
		if realStorage {
			image := os.Getenv("MLMD_TEST_EXECUTOR_IMAGE")
			args := qualificationArgs(action, opts)
			var err error
			if image == "" {
				err = run(ctx, args)
			} else {
				if err := os.Remove(opts.result); !errors.Is(err, os.ErrNotExist) {
					require.NoError(t, err)
				}
				engine := os.Getenv("MLMD_TEST_CONTAINER_ENGINE")
				if engine == "" {
					engine = "docker"
				}
				dockerArgs := []string{"run", "--rm", "--pull=never", "--network=host", "--read-only",
					"--user=" + strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid()),
					"--volume=" + directory + ":" + directory + ":Z"}
				if engine == "podman" {
					dockerArgs = append(dockerArgs, "--userns=keep-id")
				}
				dockerArgs = append(dockerArgs, image)
				command := exec.CommandContext(ctx, engine, append(dockerArgs, args...)...)
				output, runErr := command.CombinedOutput()
				if runErr != nil {
					err = fmt.Errorf("maintenance image: %w: %s", runErr, output)
				}
			}
			if err != nil {
				return result{}, err
			}
			out, err := os.ReadFile(opts.result)
			if err != nil {
				return result{}, err
			}
			var report result
			err = json.Unmarshal(out, &report)
			return report, err
		}
		key := "mysql-fence-dsn"
		if action == "backup" {
			key = "mysql-backup-dsn"
		}
		db, scope, err := openMySQL(ctx, directory, key)
		if err != nil {
			return result{}, err
		}
		defer db.Close()
		conn, err := db.Conn(ctx)
		if err != nil {
			return result{}, err
		}
		defer conn.Close()
		if err := verifyDatabase(ctx, conn, scope, server, opts.DatabaseIdentity, writer); err != nil {
			return result{}, err
		}
		op := &maintenance{options: opts, config: dbCriteria, database: conn, mysql: scope, store: store}
		return op.execute(ctx, action)
	}

	report, err := execute("backup-readiness")
	require.NoError(t, err)
	require.Equal(t, "backup-ready", report.Status)
	require.Nil(t, report.Artifact)

	report, err = execute("check")
	require.NoError(t, err)
	require.Equal(t, "prepared", report.Status)
	require.NotNil(t, report.Artifact)
	require.True(t, report.Artifact.valid())
	opts.snapshot = *report.Artifact
	originalSnapshot := opts.snapshot
	opts.snapshot.Digest = strings.Repeat("0", 64)
	_, err = execute("fence")
	require.ErrorContains(t, err, "snapshot checksum")
	opts.snapshot = originalSnapshot

	legacy, _, err := openMySQL(ctx, directory, "writer-dsn")
	require.NoError(t, err)
	defer legacy.Close()
	tx, err := legacy.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() {
		if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			t.Errorf("rollback legacy writer transaction: %v", err)
		}
	}()
	_, err = tx.ExecContext(ctx, "UPDATE run_details SET state='Uncommitted' WHERE id=1")
	require.NoError(t, err)

	report, err = execute("fence")
	require.NoError(t, err)
	require.Equal(t, "fenced", report.Status)
	require.Error(t, tx.Commit(), "the fenced writer must lose its transaction")
	require.Eventually(t, func() bool { return legacy.PingContext(ctx) != nil }, 3*time.Second, 100*time.Millisecond)
	var fenced bool
	require.NoError(t, admin.QueryRowContext(ctx, "SELECT WritersFenced FROM "+quotedIdentifier(schema)+"."+fenceView).Scan(&fenced))
	require.True(t, fenced)
	_, err = execute("fence")
	require.NoError(t, err, "retrying the same fence must be safe")

	report, err = execute("backup")
	require.NoError(t, err)
	require.Equal(t, "backed-up", report.Status)
	require.NotNil(t, report.Artifact)
	require.True(t, report.Artifact.valid())
	opts.backup = *report.Artifact
	if realStorage {
		report, err := execute("verify-backup")
		require.NoError(t, err)
		require.Equal(t, "backup-verified", report.Status)

		report, err = execute("verify-database")
		require.NoError(t, err)
		require.Equal(t, "database-verified", report.Status)

		t.Run("rejects insufficient stored retention", func(t *testing.T) {
			profile, err := os.ReadFile(filepath.Join(directory, "profile.json"))
			require.NoError(t, err)
			minimumRetention := opts.minimumRetention
			t.Cleanup(func() {
				opts.minimumRetention = minimumRetention
				writeFixture(t, directory, "profile.json", profile)
			})

			// Set a valid requirement for future artifacts that is longer
			// than the existing versions' retention.
			opts.minimumRetention = 2 * time.Duration(dbCriteria.RetentionSeconds) * time.Second
			verificationProfile := dbCriteria
			verificationProfile.RetentionSeconds *= 3
			data, err := json.Marshal(verificationProfile)
			require.NoError(t, err)
			writeFixture(t, directory, "profile.json", data)
			_, err = execute("verify-backup")
			require.ErrorContains(t, err, "could not verify artifact retention")
		})
	}
	body, err := store.get(ctx, "mlmd/"+opts.DatabaseIdentity+"/"+opts.Attempt+"/backup.sql", opts.backup.VersionID)
	require.NoError(t, err)
	backup, err := io.ReadAll(body)
	require.NoError(t, err)
	require.NoError(t, body.Close())
	require.Equal(t, opts.backup.Digest, digest(backup))
	require.NotContains(t, string(backup), fenceView)

	// Restore precisely the version the executor produced into a clean schema.
	adminScope := cfg.Clone()
	adminScope.DBName = restored
	restoreOperation := &maintenance{options: opts, config: dbCriteria, mysql: adminScope}
	clientFile, err := restoreOperation.dumpCredentials()
	require.NoError(t, err)
	defer os.Remove(clientFile)
	restoreClient := "mysql"
	if mariaDB {
		restoreClient = "mariadb"
	}
	restore := exec.CommandContext(ctx, restoreClient, "--defaults-file="+clientFile, restored)
	restore.Stdin = bytes.NewReader(backup)
	output, err := restore.CombinedOutput()
	require.NoError(t, err, "%s", output)
	var state string
	require.NoError(t, admin.QueryRowContext(ctx, "SELECT state FROM "+quotedIdentifier(restored)+".run_details WHERE id=1").Scan(&state))
	require.Equal(t, "Succeeded", state)
	var tasks int
	require.NoError(t, admin.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+quotedIdentifier(restored)+".tasks WHERE run_id=1").Scan(&tasks))
	require.Equal(t, 1, tasks)

	report, err = execute("restore-fence")
	require.NoError(t, err)
	require.Equal(t, "restored", report.Status)
	_, err = execute("fence")
	require.NoError(t, err)
	// Leave the database as an interrupted restore would after dropping the
	// fence view but before restoring the writer account locks.
	execFixture(t, admin, "DROP VIEW "+quotedIdentifier(schema)+"."+fenceView)
	require.Error(t, legacy.PingContext(ctx), "the original writer account is still locked")
	report, err = execute("restore-fence")
	require.NoError(t, err)
	require.Equal(t, "restored", report.Status)
	require.NoError(t, legacy.PingContext(ctx))
	table, accountLocked := restoreOperation.writerAccountCatalog()
	var locked bool
	query := "SELECT (" + accountLocked + ") FROM " + table + " WHERE User=? AND Host=?"
	require.NoError(t, admin.QueryRowContext(ctx, query, writer, "%").Scan(&locked))
	require.False(t, locked, "unlock the host account that was unlocked before fencing")
	require.NoError(t, admin.QueryRowContext(ctx, query, writer, "192.0.2.1").Scan(&locked))
	require.True(t, locked, "keep an originally locked host account locked")
	_, err = execute("restore-fence")
	require.NoError(t, err, "repeat restoration safely")
}

func maintenanceTestStore(t *testing.T, directory string, profile *configuration) (objectStore, bool) {
	t.Helper()
	profile.S3Endpoint = os.Getenv("MLMD_TEST_S3_ENDPOINT")
	if profile.S3Endpoint == "" {
		require.Empty(t, os.Getenv("MLMD_TEST_EXECUTOR_IMAGE"), "image qualification requires real S3")
		t.Log("using in-memory storage; S3 behavior is not qualified by this run")
		return &fixtureStore{objects: make(map[string][]byte)}, false
	}
	profile.S3Bucket = os.Getenv("MLMD_TEST_S3_BUCKET")
	profile.S3Region = os.Getenv("MLMD_TEST_S3_REGION")
	writeFixture(t, directory, "s3-access-key", []byte(os.Getenv("MLMD_TEST_S3_ACCESS_KEY")))
	writeFixture(t, directory, "s3-secret-key", []byte(os.Getenv("MLMD_TEST_S3_SECRET_KEY")))
	if root := os.Getenv("MLMD_TEST_S3_CA"); root != "" {
		ca, err := os.ReadFile(root)
		require.NoError(t, err)
		writeFixture(t, directory, "s3-ca.crt", ca)
	}
	data, err := json.Marshal(profile)
	require.NoError(t, err)
	writeFixture(t, directory, "profile.json", data)
	store, err := newS3Store(directory, *profile)
	require.NoError(t, err)
	return store, true
}

func qualificationArgs(action string, opts options) []string {
	return []string{action,
		"--credentials=" + opts.credentials, "--scratch=" + opts.scratch, "--result=" + opts.result,
		"--attempt=" + opts.Attempt, "--database-identity=" + opts.DatabaseIdentity, "--namespace=" + opts.Namespace,
		"--api=" + opts.API, "--api-uid=" + opts.APIUID, "--scheduler=" + opts.Scheduler, "--scheduler-uid=" + opts.SchedulerUID,
		"--legacy-writer=" + opts.LegacyWriter, "--mlmd-reader=" + opts.MLMDReader, "--mlmd-database-identity=" + opts.MLMDIdentity,
		"--minimum-retention=" + opts.minimumRetention.String(), "--snapshot-version=" + opts.snapshot.VersionID,
		"--snapshot-sha256=" + opts.snapshot.Digest, "--backup-version=" + opts.backup.VersionID,
		"--backup-sha256=" + opts.backup.Digest,
	}
}

func writeFixture(t *testing.T, dir, name string, contents []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), contents, 0600))
}

func execFixture(t *testing.T, db *sql.DB, statement string) {
	t.Helper()
	_, err := db.ExecContext(context.Background(), statement)
	require.NoError(t, err)
}

type fixtureStore struct {
	objects map[string][]byte
}

func (s *fixtureStore) verifyBucket(_ context.Context) error { return nil }

func (s *fixtureStore) put(_ context.Context, key string, reader io.Reader, _ int64) (string, error) {
	if _, exists := s.objects[key]; exists {
		return "", errors.New("fixture object already exists")
	}
	object, err := io.ReadAll(reader)
	if err != nil {
		return "", err
	}
	s.objects[key] = object
	return "fixture-version", nil
}

func (s *fixtureStore) get(_ context.Context, key, version string) (io.ReadCloser, error) {
	object, exists := s.objects[key]
	if !exists || version != "fixture-version" {
		return nil, errors.New("fixture object version does not exist")
	}
	return io.NopCloser(bytes.NewReader(object)), nil
}
