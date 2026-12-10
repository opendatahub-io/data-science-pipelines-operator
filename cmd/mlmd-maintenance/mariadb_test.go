package main

import (
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"github.com/stretchr/testify/require"
)

func TestMariaDBMaintenanceSelectsQualifiedDialect(t *testing.T) {
	require.True(t, qualifiedMariaDBVersion("5.5.5-10.11.12-MariaDB"))
	require.True(t, qualifiedMariaDBVersion("5.5.5-10.5.2-MariaDB"))
	require.True(t, qualifiedMariaDBVersion("10.5.29-MariaDB-log"))
	require.False(t, qualifiedMariaDBVersion("10.5.1-MariaDB"))
	require.False(t, qualifiedMariaDBVersion("10.5.invalid-MariaDB"))
	require.False(t, qualifiedMariaDBVersion("10.6.1-MariaDB"))
	require.False(t, qualifiedMariaDBVersion("10.11.12-Other"))
	m := &maintenance{config: configuration{ServerUUID: "mariadb:" + strings.Repeat("a", 64)}, mysql: &mysql.Config{DBName: "pipelines"}}
	table, locked := m.writerAccountCatalog()
	require.Equal(t, "mysql.global_priv", table)
	require.Contains(t, locked, "JSON_EXTRACT")
	require.Equal(t, "information_schema.PROCESSLIST", m.processList())

	binary, args := m.dumpCommand("/private/client.cnf")
	require.Equal(t, "mariadb-dump", binary)
	require.Equal(t, "--defaults-file=/private/client.cnf", args[0])
	require.NotContains(t, args, "--set-gtid-purged=OFF")
	require.Contains(t, args, "--ignore-table=pipelines."+fenceView)
	m.config.ServerUUID = "mysql-server"
	binary, args = m.dumpCommand("/private/client.cnf")
	require.Equal(t, "mysqldump", binary)
	require.Contains(t, args, "--set-gtid-purged=OFF")
}
