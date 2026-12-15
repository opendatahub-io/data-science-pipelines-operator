// Copyright 2026.
//
// Licensed under the Apache License, Version 2.0.

package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func (m *maintenance) verifyDumpSource(ctx context.Context, allowFence bool) error {
	var unsupported bool
	err := m.database.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM information_schema.tables
			WHERE table_schema=DATABASE()
			  AND (table_type <> 'BASE TABLE' OR engine <> 'InnoDB' OR table_name=?)
			  AND NOT (? AND table_name=? AND table_type='VIEW')
		) OR EXISTS (SELECT 1 FROM information_schema.triggers WHERE trigger_schema=DATABASE())
		  OR EXISTS (SELECT 1 FROM information_schema.routines WHERE routine_schema=DATABASE())
		  OR EXISTS (SELECT 1 FROM information_schema.events WHERE event_schema=DATABASE())`, fenceView, allowFence, fenceView).Scan(&unsupported)
	if err != nil {
		return fmt.Errorf("verify the supported MySQL backup schema: %w", err)
	}
	if unsupported {
		return errors.New("the schema contains an existing fence or objects outside the qualified InnoDB backup format")
	}
	return nil
}

func verifyBackupGrants(ctx context.Context, conn *sql.Conn, schema string, mariaDB bool) error {
	grants, err := readGrants(ctx, conn, "SHOW GRANTS FOR CURRENT_USER")
	if err != nil {
		return err
	}
	var readable bool
	for _, grant := range grants {
		privileges, scope, ok := splitGrant(grant)
		if !ok || strings.Contains(grant, " WITH GRANT OPTION") {
			return errors.New("backup account has grants outside the supported direct read-only permissions")
		}
		if scope == "*.*" && privileges == "USAGE" {
			continue
		}
		if mariaDB && scope == "`dspo_mlmd_identity`.`instances`" && privileges == "SELECT" {
			continue
		}
		if scope != quotedIdentifier(schema)+".*" {
			return errors.New("backup account has grants outside the dedicated schema")
		}
		for _, privilege := range strings.Split(privileges, ",") {
			switch strings.TrimSpace(privilege) {
			case "SELECT":
				readable = true
			case "SHOW VIEW":
			default:
				return errors.New("backup account has permissions beyond reading the schema")
			}
		}
	}
	if !readable {
		return errors.New("backup account needs SELECT on the dedicated schema")
	}
	return nil
}

func (m *maintenance) backup(ctx context.Context) (*artifact, error) {
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	if _, err := m.readSnapshot(ctx); err != nil {
		return nil, err
	}
	if err := verifyBackupGrants(ctx, m.database, m.mysql.DBName, m.usesMariaDB()); err != nil {
		return nil, err
	}
	if err := m.verifyFence(ctx); err != nil {
		return nil, err
	}
	if err := m.verifyDumpSource(ctx, true); err != nil {
		return nil, err
	}
	if err := m.store.verifyBucket(ctx); err != nil {
		return nil, err
	}
	backup, err := m.streamBackup(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.verifyFence(ctx); err != nil {
		return nil, err
	}
	return backup, nil
}

func (m *maintenance) streamBackup(ctx context.Context) (*artifact, error) {
	defaults, err := m.dumpCredentials()
	if err != nil {
		return nil, err
	}
	defer os.Remove(defaults)
	dumpCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	command, arguments := m.dumpCommand(defaults)
	cmd := exec.CommandContext(dumpCtx, command, arguments...)
	cmd.Env = append(os.Environ(), "TMPDIR="+m.scratch)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start qualified mysqldump: %w", err)
	}
	key := m.objectKey("backup.sql")
	hash := sha256.New()
	version, uploadErr := m.store.put(ctx, key, io.TeeReader(stdout, hash), -1)
	if uploadErr != nil {
		cancel()
	}
	dumpErr := cmd.Wait()
	if uploadErr != nil {
		return nil, uploadErr
	}
	if dumpErr != nil {
		return nil, fmt.Errorf("mysqldump did not finish successfully: %w", dumpErr)
	}
	checksum := fmt.Sprintf("%x", hash.Sum(nil))
	backup := artifact{VersionID: version, Digest: checksum}
	return &backup, m.verifyBackupObject(ctx, backup)
}

func (m *maintenance) verifyBackup(ctx context.Context) error {
	if !m.options.backup.valid() {
		return errors.New("the verified backup version and checksum are required")
	}
	if err := m.store.verifyBucket(ctx); err != nil {
		return err
	}
	if _, err := m.readSnapshot(ctx); err != nil {
		return err
	}
	if err := m.verifyFence(ctx); err != nil {
		return err
	}
	if m.runtimeUser != "" {
		if err := m.verifyRuntimeAccount(ctx); err != nil {
			return err
		}
	}
	return m.verifyBackupObject(ctx, m.options.backup)
}

func (m *maintenance) verifyRuntimeAccount(ctx context.Context) error {
	db, cfg, err := openMySQL(ctx, m.credentials, "runtime-dsn")
	if err != nil {
		return err
	}
	defer db.Close()
	if cfg.User != m.runtimeUser || cfg.User == m.mysql.User || cfg.User == m.MLMDReader {
		return errors.New("target runtime account does not match its distinct approved identity")
	}
	return verifyDatabase(ctx, db, cfg, m.config.ServerUUID, m.DatabaseIdentity, m.LegacyWriter)
}

func (m *maintenance) verifyBackupObject(ctx context.Context, ref artifact) error {
	backup, err := m.store.get(ctx, m.objectKey("backup.sql"), ref.VersionID)
	if err != nil {
		return err
	}
	defer backup.Close()
	verified := sha256.New()
	size, err := io.Copy(verified, backup)
	if err != nil {
		return fmt.Errorf("read back the stored MySQL backup: %w", err)
	}
	if size == 0 || ref.Digest != fmt.Sprintf("%x", verified.Sum(nil)) {
		return errors.New("stored MySQL backup checksum did not match the dump")
	}
	return nil
}

func (m *maintenance) dumpCommand(defaults string) (string, []string) {
	command := "mysqldump"
	arguments := []string{"--defaults-file=" + defaults, "--single-transaction", "--skip-lock-tables", "--skip-add-locks", "--skip-triggers", "--no-tablespaces", "--hex-blob"}
	if m.usesMariaDB() {
		command = "mariadb-dump"
	} else {
		arguments = append(arguments, "--set-gtid-purged=OFF")
	}
	return command, append(arguments, "--ignore-table="+m.mysql.DBName+"."+fenceView, m.mysql.DBName)
}

func (m *maintenance) dumpCredentials() (string, error) {
	host, port, err := net.SplitHostPort(m.mysql.Addr)
	if err != nil {
		return "", errors.New("invalid MySQL backup endpoint")
	}
	config, err := os.CreateTemp(m.scratch, "mysql-client-*.cnf")
	if err != nil {
		return "", err
	}
	var settings strings.Builder
	settings.WriteString("[client]\nprotocol=tcp\n")
	if m.usesMariaDB() {
		settings.WriteString("ssl-verify-server-cert\n")
	} else {
		settings.WriteString("ssl-mode=VERIFY_IDENTITY\n")
	}
	for name, value := range map[string]string{
		"host": host, "port": port, "user": m.mysql.User, "password": m.mysql.Passwd,
	} {
		fmt.Fprintf(&settings, "%s=%s\n", name, mysqlOption(value))
	}
	ca := filepath.Join(m.credentials, "mysql-ca.crt")
	if _, err := os.Stat(ca); err == nil {
		fmt.Fprintf(&settings, "ssl-ca=%s\n", mysqlOption(ca))
	} else if !errors.Is(err, os.ErrNotExist) {
		config.Close()
		os.Remove(config.Name())
		return "", err
	} else {
		// libmysql uses its CA file for peer verification. The maintenance
		// image supplies the system trust bundle at this location.
		settings.WriteString("ssl-ca=/etc/pki/tls/certs/ca-bundle.crt\n")
	}
	_, writeErr := io.WriteString(config, settings.String())
	if err := errors.Join(writeErr, config.Close()); err != nil {
		os.Remove(config.Name())
		return "", err
	}
	return config.Name(), nil
}

func mysqlOption(value string) string {
	escaped := strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n", "\r", "\\r", "\t", "\\t").Replace(value)
	return "\"" + escaped + "\""
}
