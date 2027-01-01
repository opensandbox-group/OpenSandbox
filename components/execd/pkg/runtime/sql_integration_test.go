// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package runtime

import (
	"context"
	"database/sql"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// Every pooled connection must use the sandbox database, not only the one
// that was open when the pool was set up.
func TestInitDBSelectsSandboxDatabaseOnEveryConnection(t *testing.T) {
	dsn := os.Getenv("MYSQL_DSN")
	if dsn == "" {
		t.Skip("MYSQL_DSN must be set to run this test, e.g. root:@tcp(127.0.0.1:3306)/")
	}
	orig := sandboxMySQLDSN
	t.Cleanup(func() { sandboxMySQLDSN = orig })
	sandboxMySQLDSN = dsn

	c := NewController("", "")
	require.NoError(t, c.initDB())
	t.Cleanup(func() { _ = c.db.Close() })

	ctx := context.Background()
	// Hold the connection the pool opened first, so the query needs a new one.
	held, err := c.db.Conn(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { _ = held.Close() })

	var database sql.NullString
	require.NoError(t, c.db.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&database))
	require.Equal(t, "sandbox", database.String)
}
