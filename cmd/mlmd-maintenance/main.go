// Copyright 2026.
//
// Licensed under the Apache License, Version 2.0.

package main

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-sql-driver/mysql"
)

const fenceView = "mlmd_cutover_fence"

var safeName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)

type identity struct {
	Attempt          string `json:"attemptID"`
	DatabaseIdentity string `json:"databaseIdentity"`
	Namespace        string `json:"namespace"`
	API              string `json:"api"`
	APIUID           string `json:"apiUID"`
	Scheduler        string `json:"scheduler"`
	SchedulerUID     string `json:"schedulerUID"`
	LegacyWriter     string `json:"legacyWriter"`
	MLMDReader       string `json:"mlmdReader"`
	MLMDIdentity     string `json:"mlmdDatabaseIdentity"`
}

type options struct {
	identity
	credentials      string
	scratch          string
	installRunner    bool
	runtimeUser      string
	result           string
	snapshot         artifact
	backup           artifact
	minimumRetention time.Duration
}

type configuration struct {
	ServerUUID       string `json:"serverUUID"`
	MLMDServerUUID   string `json:"mlmdServerUUID"`
	S3Endpoint       string `json:"s3Endpoint"`
	S3Region         string `json:"s3Region"`
	S3Bucket         string `json:"s3Bucket"`
	RetentionSeconds int64  `json:"retentionSeconds"`
}

type maintenance struct {
	options
	config   configuration
	database *sql.Conn
	mysql    *mysql.Config
	store    objectStore
}

type artifact struct {
	VersionID string `json:"versionID"`
	Digest    string `json:"digest"`
}

type result struct {
	Version          int       `json:"version"`
	Status           string    `json:"status"`
	AttemptID        string    `json:"attemptID"`
	DatabaseIdentity string    `json:"databaseIdentity"`
	Artifact         *artifact `json:"artifact,omitempty"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("a maintenance action is required")
	}
	action := args[0]
	if action == "migration-result" {
		return runMigration(ctx, args[1:])
	}
	if action == "probe" {
		return runProbe(ctx, args[1:])
	}
	if action == "verify-target" {
		return verifyTargetDatabase(ctx, args[1:])
	}
	switch action {
	case "check", "backup-readiness", "fence", "backup", "verify-backup", "verify-database", "restore-fence":
	default:
		return errors.New("unrecognized maintenance action")
	}
	opts := options{}
	flags := flag.NewFlagSet(action, flag.ContinueOnError)
	flags.StringVar(&opts.credentials, "credentials", "", "protected input directory")
	flags.StringVar(&opts.scratch, "scratch", "", "private scratch directory")
	flags.StringVar(&opts.result, "result", "", "Job result path")
	flags.BoolVar(&opts.installRunner, "install-runner", false, "install the migration result runner in scratch")
	flags.StringVar(&opts.runtimeUser, "runtime-user", "", "expected independent target workload account")
	flags.StringVar(&opts.Attempt, "attempt", "", "cutover attempt identity")
	flags.StringVar(&opts.DatabaseIdentity, "database-identity", "", "database identity digest")
	flags.StringVar(&opts.Namespace, "namespace", "", "source project")
	flags.StringVar(&opts.API, "api", "", "source API Deployment")
	flags.StringVar(&opts.APIUID, "api-uid", "", "source API Deployment UID")
	flags.StringVar(&opts.Scheduler, "scheduler", "", "source scheduler Deployment")
	flags.StringVar(&opts.SchedulerUID, "scheduler-uid", "", "source scheduler Deployment UID")
	flags.StringVar(&opts.LegacyWriter, "legacy-writer", "", "dedicated legacy MySQL account")
	flags.StringVar(&opts.MLMDReader, "mlmd-reader", "", "independent MLMD MySQL account")
	flags.StringVar(&opts.MLMDIdentity, "mlmd-database-identity", "", "MLMD database identity digest")
	flags.StringVar(&opts.snapshot.VersionID, "snapshot-version", "", "original fence snapshot version")
	flags.StringVar(&opts.snapshot.Digest, "snapshot-sha256", "", "original fence snapshot checksum")
	flags.StringVar(&opts.backup.VersionID, "backup-version", "", "verified backup version")
	flags.StringVar(&opts.backup.Digest, "backup-sha256", "", "verified backup checksum")
	flags.DurationVar(&opts.minimumRetention, "minimum-retention", 0, "minimum time to retain the rollback artifacts")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	if flags.NArg() != 0 || opts.credentials == "" || opts.scratch == "" || opts.result == "" ||
		opts.minimumRetention <= 0 || !validDigest(opts.DatabaseIdentity) || !validDigest(opts.MLMDIdentity) ||
		opts.LegacyWriter == opts.MLMDReader {
		return errors.New("invalid maintenance inputs")
	}
	for _, name := range []string{opts.Attempt, opts.Namespace, opts.API, opts.APIUID, opts.Scheduler, opts.SchedulerUID, opts.LegacyWriter, opts.MLMDReader} {
		if !safeName.MatchString(name) {
			return errors.New("invalid maintenance identity")
		}
	}
	if action != "check" && action != "backup-readiness" && action != "verify-database" && !opts.snapshot.valid() {
		return errors.New("the original fence snapshot is required")
	}

	op, closeOperation, err := openMaintenance(ctx, opts, action)
	if err != nil {
		return err
	}
	defer closeOperation()
	report, err := op.execute(ctx, action)
	if err != nil {
		return fmt.Errorf("%s: %w", action, err)
	}
	if opts.installRunner {
		data, err := os.ReadFile("/bin/mlmd-maintenance")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(opts.scratch, "mlmd-maintenance"), data, 0700); err != nil {
			return err
		}
	}
	data, err := json.Marshal(report)
	if err != nil {
		return err
	}
	return os.WriteFile(opts.result, append(data, '\n'), 0600)
}

func (op *maintenance) execute(ctx context.Context, action string) (result, error) {
	var err error
	report := result{Version: 1, AttemptID: op.Attempt, DatabaseIdentity: op.DatabaseIdentity}
	switch action {
	case "backup-readiness":
		_, err = op.verifyReadiness(ctx)
		report.Status = "backup-ready"
	case "check":
		report.Artifact, err = op.prepare(ctx)
		report.Status = "prepared"
	case "fence":
		err = op.fence(ctx)
		report.Status = "fenced"
	case "backup":
		report.Artifact, err = op.backup(ctx)
		report.Status = "backed-up"
	case "verify-backup":
		err = op.verifyBackup(ctx)
		report.Status = "backup-verified"
	case "verify-database":
		report.Status = "database-verified"
	case "restore-fence":
		err = op.restore(ctx)
		report.Status = "restored"
	default:
		err = errors.New("unrecognized maintenance action")
	}
	return report, err
}

func openMaintenance(ctx context.Context, opts options, action string) (*maintenance, func(), error) {
	var settings configuration
	data, err := os.ReadFile(filepath.Join(opts.credentials, "profile.json"))
	if err != nil {
		return nil, nil, fmt.Errorf("read maintenance profile: %w", err)
	}
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, nil, errors.New("invalid maintenance profile JSON")
	}
	if settings.ServerUUID == "" || settings.MLMDServerUUID == "" || settings.RetentionSeconds > 31536000 ||
		time.Duration(settings.RetentionSeconds)*time.Second <= opts.minimumRetention {
		return nil, nil, errors.New("profile must pin both database instances and retain artifacts past the pre-write deadline")
	}
	var store objectStore
	if action != "verify-database" {
		s3, err := newS3Store(opts.credentials, settings)
		if err != nil {
			return nil, nil, err
		}
		if action == "verify-backup" {
			s3.minimumReadRetention = opts.minimumRetention
		}
		store = s3
	}
	dsnName := "mysql-fence-dsn"
	if action == "backup" {
		dsnName = "mysql-backup-dsn"
	}
	if action == "verify-backup" || action == "verify-database" {
		dsnName = "mysql-dsn"
	}
	database, cfg, err := openMySQL(ctx, opts.credentials, dsnName)
	if err != nil {
		return nil, nil, err
	}
	conn, err := database.Conn(ctx)
	if err != nil {
		database.Close()
		return nil, nil, fmt.Errorf("open verified MySQL connection: %w", err)
	}
	closeOperation := func() {
		conn.Close()
		database.Close()
	}
	if err := verifyDatabase(ctx, conn, cfg, settings.ServerUUID, opts.DatabaseIdentity, opts.LegacyWriter); err != nil {
		closeOperation()
		return nil, nil, err
	}
	return &maintenance{options: opts, config: settings, database: conn, mysql: cfg, store: store}, closeOperation, nil
}

func openMySQL(ctx context.Context, directory, file string) (*sql.DB, *mysql.Config, error) {
	data, err := os.ReadFile(filepath.Join(directory, file))
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", file, err)
	}
	cfg, err := mysql.ParseDSN(strings.TrimSpace(string(data)))
	if err != nil || cfg.Net != "tcp" || !safeName.MatchString(cfg.DBName) || !safeName.MatchString(cfg.User) ||
		cfg.Passwd == "" || cfg.TLSConfig != "true" || cfg.AllowFallbackToPlaintext || cfg.MultiStatements ||
		cfg.InterpolateParams || len(cfg.Params) != 0 {
		return nil, nil, fmt.Errorf("%s must use a dedicated TCP account and verified TLS", file)
	}
	host, _, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return nil, nil, fmt.Errorf("%s must specify a host and port", file)
	}
	roots, err := trustRoots(filepath.Join(directory, "mysql-ca.crt"))
	if err != nil {
		return nil, nil, err
	}
	cfg.TLS = &tls.Config{RootCAs: roots, ServerName: host, MinVersion: tls.VersionTLS12}
	cfg.Timeout = 10 * time.Second
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid connection settings in %s", file)
	}
	db := sql.OpenDB(connector)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, nil, fmt.Errorf("connect using %s: %w", file, err)
	}
	return db, cfg, nil
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const mariaDBIdentityPrefix = "mariadb:"

func verifyDatabase(ctx context.Context, db queryer, cfg *mysql.Config, server, identity, legacyWriter string) error {
	if expected, mariaDB := strings.CutPrefix(server, mariaDBIdentityPrefix); mariaDB {
		if !validDigest(expected) {
			return errors.New("invalid MariaDB instance identity in protected profile")
		}
		var actual, version, actualDB, account string
		var pageSize int
		err := db.QueryRowContext(ctx, "SELECT (SELECT instance_id FROM dspo_mlmd_identity.instances WHERE BINARY schema_name=BINARY DATABASE()), VERSION(), DATABASE(), CURRENT_USER(), @@innodb_page_size").
			Scan(&actual, &version, &actualDB, &account, &pageSize)
		if err != nil {
			return fmt.Errorf("verify MariaDB database identity: %w", err)
		}
		user, _, _ := strings.Cut(account, "@")
		if actual != expected || actualDB != cfg.DBName || user != cfg.User || user == legacyWriter ||
			!qualifiedMariaDBVersion(version) || pageSize < 16<<10 {
			return errors.New("MariaDB instance, schema, account, version, or page size does not match the protected profile")
		}
	} else {
		var actualServer, version, actualDB, account string
		if err := db.QueryRowContext(ctx, "SELECT @@server_uuid, VERSION(), DATABASE(), CURRENT_USER()").
			Scan(&actualServer, &version, &actualDB, &account); err != nil {
			return fmt.Errorf("verify MySQL database identity: %w", err)
		}
		user, _, _ := strings.Cut(account, "@")
		if actualServer != server || actualDB != cfg.DBName || user != cfg.User || user == legacyWriter ||
			(!strings.HasPrefix(version, "8.0.") && !strings.HasPrefix(version, "8.4.")) {
			return errors.New("MySQL server, database, or maintenance account does not match the protected profile")
		}
	}
	if identity != "" && digest([]byte(cfg.Addr+"/"+cfg.DBName)) != identity {
		return errors.New("MySQL endpoint and schema do not match the recorded DSPA database")
	}
	return nil
}

func qualifiedMariaDBVersion(version string) bool {
	version = strings.TrimPrefix(version, "5.5.5-")
	number, vendor, _ := strings.Cut(version, "-")
	if !strings.Contains(strings.ToLower(vendor), "mariadb") {
		return false
	}
	series, patch, _ := strings.Cut(strings.TrimPrefix(number, "10."), ".")
	patchVersion, err := strconv.Atoi(patch)
	return strings.HasPrefix(number, "10.") && err == nil && patchVersion >= 0 &&
		(series == "11" || series == "5" && patchVersion >= 2)
}

func (m *maintenance) usesMariaDB() bool {
	return strings.HasPrefix(m.config.ServerUUID, mariaDBIdentityPrefix)
}

func trustRoots(extraCA string) (*x509.CertPool, error) {
	roots, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("load system trust: %w", err)
	}
	pem, err := os.ReadFile(extraCA)
	if errors.Is(err, os.ErrNotExist) {
		return roots, nil
	}
	if err != nil || !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("cannot load trust bundle %s", filepath.Base(extraCA))
	}
	return roots, nil
}

func digest(data []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256(data))
}

func validDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func (a artifact) valid() bool {
	return a.VersionID != "" && a.VersionID != "null" && len(a.VersionID) <= 1024 && validDigest(a.Digest)
}
