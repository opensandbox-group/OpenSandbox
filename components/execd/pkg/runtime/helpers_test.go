// Copyright 2025 The OpenSandbox Authors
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
	"database/sql/driver"
	"errors"
	"io"
	"testing"
)

type stubResultSet struct {
	columns []string
	rows    [][]driver.Value
}

type stubDriver struct {
	columns          []string
	rows             [][]driver.Value
	execRowsAffected int64
	// resultSets overrides columns/rows when non-empty to exercise multiple
	// result sets and error/lifecycle paths.
	resultSets       []stubResultSet
	closeErr         error
	nextResultSetErr error

	nextResultSetCalls int
	rowsRead           int
}

type stubConn struct {
	d *stubDriver
}

func (c *stubConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not implemented") }
func (c *stubConn) Close() error                        { return nil }
func (c *stubConn) Begin() (driver.Tx, error)           { return nil, errors.New("not implemented") }

func (c *stubConn) Ping(context.Context) error {
	return nil
}

func (c *stubConn) ExecContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(c.d.execRowsAffected), nil
}

func (c *stubConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	sets := c.d.resultSets
	if len(sets) == 0 {
		sets = []stubResultSet{{columns: c.d.columns, rows: c.d.rows}}
	}
	return &stubRows{
		d:                c.d,
		sets:             sets,
		closeErr:         c.d.closeErr,
		nextResultSetErr: c.d.nextResultSetErr,
	}, nil
}

type stubRows struct {
	d                *stubDriver
	sets             []stubResultSet
	setIdx           int
	rowIdx           int
	closeErr         error
	nextResultSetErr error
}

func (r *stubRows) Columns() []string { return r.sets[r.setIdx].columns }
func (r *stubRows) Close() error      { return r.closeErr }
func (r *stubRows) Next(dest []driver.Value) error {
	rows := r.sets[r.setIdx].rows
	if r.rowIdx >= len(rows) {
		return io.EOF
	}
	row := rows[r.rowIdx]
	r.rowIdx++
	if r.d != nil {
		r.d.rowsRead++
	}
	for i, v := range row {
		dest[i] = v
	}
	return nil
}

func (r *stubRows) HasNextResultSet() bool {
	if r.setIdx+1 < len(r.sets) {
		return true
	}
	return r.nextResultSetErr != nil
}

func (r *stubRows) NextResultSet() error {
	if r.d != nil {
		r.d.nextResultSetCalls++
	}
	if r.setIdx+1 < len(r.sets) {
		r.setIdx++
		r.rowIdx = 0
		return nil
	}
	if r.nextResultSetErr != nil {
		return r.nextResultSetErr
	}
	return io.EOF
}

type stubConnector struct {
	d *stubDriver
}

func (c *stubConnector) Connect(context.Context) (driver.Conn, error) {
	return &stubConn{d: c.d}, nil
}

func (c *stubConnector) Driver() driver.Driver {
	return c
}

func (c *stubConnector) Open(string) (driver.Conn, error) {
	return &stubConn{d: c.d}, nil
}

func newStubDB(t *testing.T, d *stubDriver) *sql.DB {
	t.Helper()
	db := sql.OpenDB(&stubConnector{d: d})
	t.Cleanup(func() { _ = db.Close() })
	return db
}
