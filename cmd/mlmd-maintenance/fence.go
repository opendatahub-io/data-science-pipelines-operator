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
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

const maxSnapshotBytes = 1 << 20

type writerAccount struct {
	Host   string `json:"host"`
	Locked bool   `json:"locked"`
}

type fenceSnapshot struct {
	Identity   identity        `json:"identity"`
	ServerUUID string          `json:"serverUUID"`
	Accounts   []writerAccount `json:"accounts"`
}

func (m *maintenance) objectKey(name string) string {
	return "mlmd/" + m.DatabaseIdentity + "/" + m.Attempt + "/" + name
}

func (m *maintenance) acquire(ctx context.Context) error {
	// Use a dedicated connection. MySQL releases this lock when the Job
	// closes the connection or is terminated.
	var locked sql.NullInt32
	if err := m.database.QueryRowContext(ctx, "SELECT GET_LOCK(?, 0)", m.DatabaseIdentity).Scan(&locked); err != nil {
		return fmt.Errorf("acquire maintenance lock: %w", err)
	}
	if !locked.Valid || locked.Int32 != 1 {
		return errors.New("another Job owns database maintenance")
	}
	// Account names and view literals use standard SQL quote escaping.
	_, err := m.database.ExecContext(ctx, "SET SESSION sql_mode = 'NO_BACKSLASH_ESCAPES'")
	return err
}

func (m *maintenance) prepare(ctx context.Context) (*artifact, error) {
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	accounts, err := m.verifyReadiness(ctx)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(fenceSnapshot{Identity: m.identity, ServerUUID: m.config.ServerUUID, Accounts: accounts})
	if err != nil {
		return nil, err
	}
	key := m.objectKey("writer-state.json")
	version, err := m.store.put(ctx, key, bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	m.snapshot = artifact{VersionID: version, Digest: digest(data)}
	if _, err := m.readSnapshot(ctx); err != nil {
		return nil, err
	}
	return &m.snapshot, nil
}

// verifyReadiness inspects live dependencies without locking the writer or
// publishing the attempt's rollback snapshot.
func (m *maintenance) verifyReadiness(ctx context.Context) ([]writerAccount, error) {
	if err := m.store.verifyBucket(ctx); err != nil {
		return nil, err
	}
	if err := m.verifyFencePrivileges(ctx); err != nil {
		return nil, err
	}
	if err := m.verifyDumpSource(ctx, false); err != nil {
		return nil, err
	}
	if err := m.verifyReader(ctx); err != nil {
		return nil, err
	}
	if err := m.verifyBackupCredentials(ctx); err != nil {
		return nil, err
	}
	accounts, err := m.writerAccounts(ctx)
	if err != nil {
		return nil, err
	}
	if err := m.verifyWriterGrants(ctx, accounts); err != nil {
		return nil, err
	}
	return accounts, nil
}

func (m *maintenance) verifyReader(ctx context.Context) error {
	db, cfg, err := openMySQL(ctx, m.credentials, "mlmd-reader-dsn")
	if err != nil {
		return err
	}
	defer db.Close()
	if cfg.User != m.MLMDReader || cfg.User == m.mysql.User {
		return errors.New("MLMD must use an independent database account")
	}
	if err := verifyDatabase(ctx, db, cfg, m.config.MLMDServerUUID, m.MLMDIdentity, m.LegacyWriter); err != nil {
		return err
	}
	var readable bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT id FROM `Type` LIMIT 1)").Scan(&readable); err != nil {
		return fmt.Errorf("verify the MLMD account can read metadata: %w", err)
	}
	return nil
}

func (m *maintenance) verifyBackupCredentials(ctx context.Context) error {
	db, cfg, err := openMySQL(ctx, m.credentials, "mysql-backup-dsn")
	if err != nil {
		return err
	}
	defer db.Close()
	if cfg.User == m.mysql.User {
		return errors.New("backup and writer-fence accounts must be distinct")
	}
	if err := verifyDatabase(ctx, db, cfg, m.config.ServerUUID, m.DatabaseIdentity, m.LegacyWriter); err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return verifyBackupGrants(ctx, conn, cfg.DBName, m.usesMariaDB())
}

func (m *maintenance) readSnapshot(ctx context.Context) (*fenceSnapshot, error) {
	reader, err := m.store.get(ctx, m.objectKey("writer-state.json"), m.snapshot.VersionID)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, maxSnapshotBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSnapshotBytes || digest(data) != m.snapshot.Digest {
		return nil, errors.New("writer snapshot checksum did not match")
	}
	var snapshot fenceSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil {
		return nil, err
	}
	if snapshot.Identity != m.identity || snapshot.ServerUUID != m.config.ServerUUID || len(snapshot.Accounts) == 0 {
		return nil, errors.New("writer snapshot does not match this attempt and server")
	}
	return &snapshot, nil
}

func (m *maintenance) writerAccountCatalog() (table, locked string) {
	if m.usesMariaDB() {
		return "mysql.global_priv", "COALESCE(JSON_TYPE(JSON_EXTRACT(Priv, '$.account_locked')) = 'BOOLEAN' AND JSON_UNQUOTE(JSON_EXTRACT(Priv, '$.account_locked')) = 'true', FALSE)"
	}
	return "mysql.user", "account_locked = 'Y'"
}

func (m *maintenance) processList() string {
	if m.usesMariaDB() {
		return "information_schema.PROCESSLIST"
	}
	return "performance_schema.processlist"
}

func (m *maintenance) writerAccounts(ctx context.Context) ([]writerAccount, error) {
	table, locked := m.writerAccountCatalog()
	query := "SELECT Host, IF(" + locked + ", 'Y', 'N') FROM " + table + " WHERE BINARY User=? ORDER BY BINARY Host"
	rows, err := m.database.QueryContext(ctx, query, m.LegacyWriter)
	if err != nil {
		return nil, fmt.Errorf("find legacy writer accounts: %w", err)
	}
	defer rows.Close()
	var accounts []writerAccount
	for rows.Next() {
		var host, locked string
		if err := rows.Scan(&host, &locked); err != nil {
			return nil, err
		}
		if locked != "Y" && locked != "N" {
			return nil, errors.New("invalid account lock state")
		}
		accounts = append(accounts, writerAccount{Host: host, Locked: locked == "Y"})
		if len(accounts) > 1024 {
			return nil, errors.New("too many host variants for the legacy account")
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(accounts) == 0 {
		return nil, errors.New("no MySQL host accounts match the legacy writer")
	}
	return accounts, nil
}

func (m *maintenance) currentSnapshotAccounts(ctx context.Context) (*fenceSnapshot, []writerAccount, error) {
	snapshot, err := m.readSnapshot(ctx)
	if err != nil {
		return nil, nil, err
	}
	accounts, err := m.writerAccounts(ctx)
	if err != nil {
		return nil, nil, err
	}
	if len(accounts) != len(snapshot.Accounts) {
		return nil, nil, errors.New("legacy writer host variants changed since the snapshot")
	}
	for i, account := range accounts {
		if account.Host != snapshot.Accounts[i].Host {
			return nil, nil, errors.New("legacy writer host variants changed since the snapshot")
		}
	}
	return snapshot, accounts, nil
}

func (m *maintenance) verifyWriterGrants(ctx context.Context, accounts []writerAccount) error {
	for _, account := range accounts {
		grants, err := readGrants(ctx, m.database, "SHOW GRANTS FOR "+m.accountName(account.Host))
		if err != nil {
			return err
		}
		for _, grant := range grants {
			privileges, scope, ok := splitGrant(grant)
			if !ok || strings.Contains(grant, " WITH GRANT OPTION") ||
				(scope != quotedIdentifier(m.mysql.DBName)+".*" && !(scope == "*.*" && privileges == "USAGE")) {
				return errors.New("the legacy writer has privileges outside the dedicated schema")
			}
		}
	}
	return nil
}

func (m *maintenance) verifyFencePrivileges(ctx context.Context) error {
	grants, err := readGrants(ctx, m.database, "SHOW GRANTS FOR CURRENT_USER")
	if err != nil {
		return err
	}
	var process, changeAccounts, kill bool
	for _, grant := range grants {
		privileges, scope, ok := splitGrant(grant)
		if !ok || scope != "*.*" {
			continue
		}
		for _, privilege := range strings.Split(privileges, ",") {
			switch strings.TrimSpace(privilege) {
			case "PROCESS":
				process = true
			case "CREATE USER":
				changeAccounts = true
			case "CONNECTION_ADMIN", "CONNECTION ADMIN", "SUPER":
				kill = true
			case "ALL PRIVILEGES":
				process, changeAccounts, kill = true, true, true
			}
		}
	}
	if !process || !changeAccounts || !kill {
		return errors.New("fence account needs direct PROCESS, CREATE USER, and CONNECTION_ADMIN privileges")
	}
	return nil
}

func readGrants(ctx context.Context, conn *sql.Conn, query string) ([]string, error) {
	rows, err := conn.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("verify account grants: %w", err)
	}
	defer rows.Close()
	var grants []string
	for rows.Next() {
		var grant string
		if err := rows.Scan(&grant); err != nil {
			return nil, err
		}
		grants = append(grants, grant)
	}
	return grants, rows.Err()
}

func splitGrant(grant string) (string, string, bool) {
	body, ok := strings.CutPrefix(grant, "GRANT ")
	if !ok {
		return "", "", false
	}
	body, _, ok = strings.Cut(body, " TO ")
	if !ok {
		return "", "", false
	}
	return strings.Cut(body, " ON ")
}

func quotedIdentifier(value string) string {
	return "`" + strings.ReplaceAll(value, "`", "``") + "`"
}

func quotedLiteral(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func (m *maintenance) accountName(host string) string {
	return quotedLiteral(m.LegacyWriter) + "@" + quotedLiteral(host)
}

func (m *maintenance) setAccountLock(ctx context.Context, host string, locked bool) error {
	action := "UNLOCK"
	if locked {
		action = "LOCK"
	}
	if _, err := m.database.ExecContext(ctx, "ALTER USER "+m.accountName(host)+" ACCOUNT "+action); err != nil {
		return fmt.Errorf("change legacy account lock state: %w", err)
	}
	return nil
}

func (m *maintenance) fence(ctx context.Context) error {
	if err := m.acquire(ctx); err != nil {
		return err
	}
	if err := m.verifyFencePrivileges(ctx); err != nil {
		return err
	}
	snapshot, accounts, err := m.currentSnapshotAccounts(ctx)
	if err != nil {
		return err
	}
	if err := m.verifyWriterGrants(ctx, accounts); err != nil {
		return err
	}
	exists, fenced, err := m.readFence(ctx)
	if err != nil {
		return err
	}
	for i, account := range accounts {
		if !account.Locked {
			if snapshot.Accounts[i].Locked {
				return errors.New("an originally locked account was changed after preflight")
			}
			if err := m.setAccountLock(ctx, account.Host, true); err != nil {
				return err
			}
		}
	}
	if !exists || !fenced {
		if err := m.endLegacySessions(ctx); err != nil {
			return err
		}
	}
	if !exists {
		if err := m.createFence(ctx); err != nil {
			return err
		}
	}
	if err := m.verifyFence(ctx); err != nil {
		return err
	}
	return m.verifyReader(ctx)
}

func (m *maintenance) endLegacySessions(ctx context.Context) error {
	rows, err := m.database.QueryContext(ctx, "SELECT ID FROM "+m.processList()+" WHERE BINARY USER=?", m.LegacyWriter)
	if err != nil {
		return fmt.Errorf("find legacy database sessions: %w", err)
	}
	defer rows.Close()
	var sessions []uint64
	for rows.Next() {
		var id uint64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		sessions = append(sessions, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, id := range sessions {
		if _, err := m.database.ExecContext(ctx, "KILL CONNECTION "+strconv.FormatUint(id, 10)); err != nil {
			var serverError *mysql.MySQLError
			if !errors.As(err, &serverError) || serverError.Number != 1094 {
				return fmt.Errorf("close legacy database session: %w", err)
			}
		}
	}
	for {
		var connected bool
		err := m.database.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM "+m.processList()+" WHERE BINARY USER=?)", m.LegacyWriter).Scan(&connected)
		if err != nil {
			return err
		}
		if !connected {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	if len(sessions) == 0 {
		return nil
	}
	args := make([]any, len(sessions))
	for i, session := range sessions {
		args[i] = session
	}
	query := "SELECT EXISTS (SELECT 1 FROM information_schema.innodb_trx WHERE trx_mysql_thread_id IN (?" +
		strings.Repeat(",?", len(args)-1) + "))"
	for {
		var active bool
		if err := m.database.QueryRowContext(ctx, query, args...).Scan(&active); err != nil || !active {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (m *maintenance) createFence(ctx context.Context) error {
	// Use the KFP view ABI. AttemptID lets restoration distinguish this
	// attempt's view from any pre-existing fence.
	writer := quotedLiteral(m.LegacyWriter)
	table, locked := m.writerAccountCatalog()
	processList := m.processList()
	visibility := ""
	if m.usesMariaDB() {
		// Without direct PROCESS, MariaDB can hide another account's sessions.
		visibility = "(SELECT COUNT(*) = 1 AND COALESCE(MAX(Process_priv = 'Y'), FALSE) FROM mysql.user " +
			"WHERE BINARY CONCAT(User, '@', Host) = BINARY CURRENT_USER()) AND "
	}
	statement := "CREATE SQL SECURITY DEFINER VIEW " + fenceView + " AS SELECT " +
		quotedLiteral(m.Namespace) + " AS Namespace, " +
		quotedLiteral(m.API) + " AS OldAPI, " +
		quotedLiteral(m.APIUID) + " AS OldAPIUID, " +
		quotedLiteral(m.Scheduler) + " AS Scheduler, " +
		quotedLiteral(m.SchedulerUID) + " AS SchedulerUID, " +
		quotedLiteral(m.Attempt) + " AS AttemptID, " +
		visibility + "EXISTS (SELECT 1 FROM " + table + " WHERE BINARY User=" + writer + ") " +
		"AND NOT EXISTS (SELECT 1 FROM " + table + " WHERE BINARY User=" + writer + " AND NOT (" + locked + ")) " +
		"AND EXISTS (SELECT 1 FROM " + processList + " WHERE ID=CONNECTION_ID()) " +
		"AND NOT EXISTS (SELECT 1 FROM " + processList + " WHERE BINARY USER=" + writer + ") AS WritersFenced"
	if _, err := m.database.ExecContext(ctx, statement); err != nil {
		return fmt.Errorf("publish the KFP writer fence: %w", err)
	}
	return nil
}

func (m *maintenance) readFence(ctx context.Context) (exists, fenced bool, err error) {
	var actual identity
	err = m.database.QueryRowContext(ctx, "SELECT Namespace, OldAPI, OldAPIUID, Scheduler, SchedulerUID, AttemptID, WritersFenced FROM "+fenceView).
		Scan(&actual.Namespace, &actual.API, &actual.APIUID, &actual.Scheduler, &actual.SchedulerUID, &actual.Attempt, &fenced)
	if err != nil {
		var serverError *mysql.MySQLError
		if errors.As(err, &serverError) && serverError.Number == 1146 {
			return false, false, nil
		}
		return false, false, fmt.Errorf("read the KFP writer fence: %w", err)
	}
	actual.DatabaseIdentity = m.DatabaseIdentity
	actual.LegacyWriter = m.LegacyWriter
	actual.MLMDReader, actual.MLMDIdentity = m.MLMDReader, m.MLMDIdentity
	if actual != m.identity {
		return false, false, errors.New("the KFP writer fence belongs to a different attempt")
	}
	return true, fenced, nil
}

func (m *maintenance) verifyFence(ctx context.Context) error {
	exists, fenced, err := m.readFence(ctx)
	if err != nil {
		return err
	}
	if !exists || !fenced {
		return errors.New("the live MySQL writer fence did not verify")
	}
	return nil
}

func (m *maintenance) restore(ctx context.Context) error {
	if err := m.acquire(ctx); err != nil {
		return err
	}
	if err := m.verifyFencePrivileges(ctx); err != nil {
		return err
	}
	snapshot, accounts, err := m.currentSnapshotAccounts(ctx)
	if err != nil {
		return err
	}
	if err := m.verifyWriterGrants(ctx, accounts); err != nil {
		return err
	}
	exists, _, err := m.readFence(ctx)
	if err != nil {
		return err
	}
	if exists {
		if _, err := m.database.ExecContext(ctx, "DROP VIEW "+fenceView); err != nil {
			return fmt.Errorf("remove the attempt's writer fence: %w", err)
		}
	}
	for i, account := range accounts {
		if account.Locked != snapshot.Accounts[i].Locked {
			if err := m.setAccountLock(ctx, account.Host, snapshot.Accounts[i].Locked); err != nil {
				return err
			}
		}
	}
	restored, err := m.writerAccounts(ctx)
	if err != nil {
		return err
	}
	if len(restored) != len(snapshot.Accounts) {
		return errors.New("restored writer accounts do not match the snapshot")
	}
	for i, account := range restored {
		if account != snapshot.Accounts[i] {
			return errors.New("restored writer accounts do not match the snapshot")
		}
	}
	return m.verifyReader(ctx)
}
