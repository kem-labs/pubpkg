package sqlstore

import (
	"context"
	"database/sql"
	"io/fs"
	"strconv"
	"strings"
	"sync"
)

// dialect holds what differs between the databases the store runs on. The
// statements in this package are written once, in the subset of SQL that
// SQLite and PostgreSQL share, with "?" for parameters.
type dialect struct {
	name string

	// numbered: parameters are written $1, $2, ... instead of ?.
	numbered bool

	// greatest is the function that returns the larger of two values.
	greatest string

	// like is the operator that matches a pattern without regard to case.
	like string

	// fullText selects how package search is stored and queried: "fts5" or
	// "tsvector".
	fullText string

	// migrations holds "migrations/<version>_<name>.sql".
	migrations fs.FS

	// migrationsTable creates the table that records applied migrations.
	migrationsTable string

	// lockWrites, when set, is run first in every write transaction. It
	// must make the transaction wait for every other write transaction, so
	// that a check followed by a write cannot race. SQLite needs nothing:
	// its write transactions already hold the database's one write lock.
	lockWrites string

	// isForeignKey reports whether err says that a referenced row is
	// missing.
	isForeignKey func(err error) bool
}

var rebound sync.Map // query with ? -> query with $n

// rebind rewrites a statement's ? parameters for the dialect. No statement
// in this package has a question mark inside a string literal.
func (d *dialect) rebind(query string) string {
	if !d.numbered || !strings.Contains(query, "?") {
		return query
	}
	if q, ok := rebound.Load(query); ok {
		return q.(string)
	}
	var b strings.Builder
	b.Grow(len(query) + 16)
	n := 0
	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			n++
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(n))
			continue
		}
		b.WriteByte(query[i])
	}
	out := b.String()
	rebound.Store(query, out)
	return out
}

// conn is a database handle that rebinds statements for its dialect.
type conn struct {
	raw *sql.DB
	d   *dialect
}

func (c *conn) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return c.raw.QueryContext(ctx, c.d.rebind(query), args...)
}

func (c *conn) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return c.raw.QueryRowContext(ctx, c.d.rebind(query), args...)
}

func (c *conn) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return c.raw.ExecContext(ctx, c.d.rebind(query), args...)
}

// txn is a transaction that rebinds statements for its dialect.
type txn struct {
	raw *sql.Tx
	d   *dialect
}

func (t *txn) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return t.raw.QueryContext(ctx, t.d.rebind(query), args...)
}

func (t *txn) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return t.raw.QueryRowContext(ctx, t.d.rebind(query), args...)
}

func (t *txn) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return t.raw.ExecContext(ctx, t.d.rebind(query), args...)
}

// begin starts a write transaction: one that waits for every other write
// transaction, on any connection and in any process, before it reads.
func (c *conn) begin(ctx context.Context) (*txn, error) {
	raw, err := c.raw.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if c.d.lockWrites != "" {
		if _, err := raw.ExecContext(ctx, c.d.lockWrites); err != nil {
			raw.Rollback()
			return nil, err
		}
	}
	return &txn{raw: raw, d: c.d}, nil
}
