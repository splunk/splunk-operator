/*
Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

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

package majorupgradeadapter

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	mvutypes "github.com/splunk/splunk-operator/pkg/postgresql/cluster/core/types/major_version_upgrade"
	pginfra "github.com/splunk/splunk-operator/pkg/postgresql/shared/infrastructure/postgres"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrepareControlRolePreservesSafetyCheckBeforePasswordRefresh(t *testing.T) {
	queryErr := errors.New("catalog unavailable")
	for _, test := range []struct {
		name string
		safe bool
		err  error
	}{
		{name: "query failure", err: queryErr}, {name: "unsafe role"}, {name: "safe existing role", safe: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn := &cutoverSQLTestConn{preflightSQLTestConn: preflightSQLTestConn{execErrors: []error{&pgconn.PgError{Code: "42710"}}}, query: func(string, []any) ([][]any, error) { return [][]any{{test.safe}}, test.err }}
			id := cutoverIdentity{Role: `control"role`, Password: `pa'ss\word`, AttemptID: "attempt-1"}
			err := prepareControlRole(t.Context(), conn, id)
			if !test.safe {
				require.ErrorIs(t, err, mvutypes.ErrUpgradeFlowFailed)
				require.Len(t, conn.execs, 1, "failed safety observations must not refresh credentials or add grants")
				if test.err != nil {
					require.ErrorIs(t, err, queryErr)
					assert.NotContains(t, err.Error(), "unexpected capabilities")
				} else {
					assert.ErrorContains(t, err, "unexpected capabilities")
				}
				return
			}
			require.NoError(t, err)
			require.Len(t, conn.execs, 3)
			assertUpgradePasswordStatements(t, conn.execs[:2], id.Password)
			assert.Equal(t, `GRANT pg_read_all_stats TO "control""role"`, conn.execs[2])
		})
	}
}

func assertUpgradePasswordStatements(t *testing.T, statements []string, password string) {
	t.Helper()
	for _, statement := range statements {
		require.NotContains(t, statement, password)
		require.NotContains(t, statement, quoteSQLStringLiteral(password))
		require.Contains(t, statement, " PASSWORD E'SCRAM-SHA-256$4096:")
	}
}

// This DSN must point to a disposable superuser database whose TCP HBA rules
// require SCRAM. The test sets MD5 only on its own preparation connection.
func TestUpgradePasswordsAgainstSCRAMPostgres(t *testing.T) {
	dsn := os.Getenv("SPLUNK_OPERATOR_TEST_POSTGRES_SCRAM_DSN")
	if dsn == "" {
		t.Skip("set SPLUNK_OPERATOR_TEST_POSTGRES_SCRAM_DSN to a disposable PostgreSQL server with SCRAM-only TCP authentication")
	}
	config, err := pgx.ParseConfig(dsn)
	require.NoError(t, err)
	require.NotEmpty(t, config.Host)
	require.NotContains(t, config.Host, "/", "this test must authenticate over TCP")
	admin, err := pgx.ConnectConfig(t.Context(), config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close(context.Background()) })
	var onlySCRAM bool
	require.NoError(t, admin.QueryRow(t.Context(), `SELECT COALESCE(bool_and(auth_method = 'scram-sha-256'), false) FROM pg_hba_file_rules WHERE type LIKE 'host%'`).Scan(&onlySCRAM))
	require.True(t, onlySCRAM, "the disposable server must require SCRAM for TCP connections")
	_, err = admin.Exec(t.Context(), "SET password_encryption = 'md5'")
	require.NoError(t, err)
	for _, test := range []struct {
		name    string
		prepare func(context.Context, pginfra.Conn, string, string) error
	}{
		{"control", func(ctx context.Context, conn pginfra.Conn, role, password string) error {
			return prepareControlRole(ctx, conn, cutoverIdentity{Role: role, Password: password, AttemptID: "scram-test"})
		}},
		{"replication", ensureReplicationRole},
	} {
		t.Run(test.name, func(t *testing.T) {
			role := fmt.Sprintf("bg_scram_%s_%d", test.name, time.Now().UnixNano())
			quotedRole := pginfra.QuoteIdentifier(role)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_, cleanupErr := admin.Exec(ctx, "DROP ROLE IF EXISTS "+quotedRole)
				assert.NoError(t, cleanupErr)
			})
			for _, password := range []string{`pa'ss\word`, `new'pa\ss`} {
				require.NoError(t, test.prepare(t.Context(), livePreflightSQLConn{admin}, role, password))
				var storedPassword, encoding string
				require.NoError(t, admin.QueryRow(t.Context(), "SELECT rolpassword FROM pg_authid WHERE rolname = $1", role).Scan(&storedPassword))
				require.True(t, strings.HasPrefix(storedPassword, "SCRAM-SHA-256$"), "upgrade credentials must use SCRAM even when the preparation connection defaults to MD5")
				require.NoError(t, admin.QueryRow(t.Context(), "SHOW password_encryption").Scan(&encoding))
				assert.Equal(t, "md5", encoding, "preparation must not change the session encoding")
				cfg := config.Copy()
				cfg.User, cfg.Password = role, password+"-wrong"
				unexpected, err := pgx.ConnectConfig(t.Context(), cfg)
				if unexpected != nil {
					_ = unexpected.Close(t.Context())
				}
				require.Error(t, err, "a fresh wrong-password probe must fail; trust authentication cannot prove this regression")
				cfg.Password = password
				conn, err := pgx.ConnectConfig(t.Context(), cfg)
				require.NoError(t, err, "the prepared identity must authenticate through a SCRAM HBA rule")
				require.NoError(t, conn.Close(t.Context()))
			}
		})
	}
}

func TestUpgradePasswordRejectsUnexpectedInputWithoutDisclosure(t *testing.T) {
	for _, password := range []string{"", "dummy\x00secret", "dummyésecret"} {
		conn := &preflightSQLTestConn{}
		for _, err := range []error{ensureReplicationRole(t.Context(), conn, "test_replication", password), prepareControlRole(t.Context(), conn, cutoverIdentity{Role: "test_control", Password: password})} {
			require.Error(t, err)
			if password != "" {
				assert.NotContains(t, err.Error(), password)
			}
		}
		assert.Empty(t, conn.execs)
	}
}

// The verifier was independently calculated from RFC 7677 section 3 and
// checked against its published client proof and server signature.
func TestUpgradePasswordVerifierMatchesRFC7677(t *testing.T) {
	salt, err := base64.StdEncoding.DecodeString("W22ZaJ0SNY7soEsUEjb6gQ==")
	require.NoError(t, err)
	literal, err := upgradePasswordLiteralFromSalt("pencil", salt)
	require.NoError(t, err)
	assert.Equal(t, "E'SCRAM-SHA-256$4096:W22ZaJ0SNY7soEsUEjb6gQ==$WG5d8oPm3OtcPnkdi4Uo7BkeZkBFzpcXkuLmtbsT4qY=:wfPLwcE6nTWhTAmQ7tl2KeoiWGPlZqQxSrmfPwDl2dU='", literal)
}
