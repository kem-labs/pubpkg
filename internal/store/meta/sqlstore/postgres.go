package sqlstore

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" driver
)

//go:embed postgres/migrations/*.sql
var postgresFiles embed.FS

// writeLock is the key of the advisory lock that write transactions take.
// Advisory locks are per database, so two pubpkg installations in one
// PostgreSQL server do not wait for each other. The value spells "pubpkg".
const writeLock = 0x7075626b6767

var postgresDialect = dialect{
	name:       "postgres",
	numbered:   true,
	greatest:   "GREATEST",
	like:       "ILIKE",
	fullText:   "tsvector",
	migrations: mustSub(postgresFiles, "postgres"),
	migrationsTable: `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER NOT NULL PRIMARY KEY,
		name       TEXT    NOT NULL,
		applied_at BIGINT  NOT NULL
	)`,
	// Transactions that check and then write (is this version new? does
	// this package have an owner?) run one at a time, as they do on SQLite.
	// Publishing is rare next to reading, and reads never wait for it.
	lockWrites: fmt.Sprintf(`SELECT pg_advisory_xact_lock(%d)`, int64(writeLock)),
	isForeignKey: func(err error) bool {
		var pg *pgconn.PgError
		return errors.As(err, &pg) && pg.Code == "23503"
	},
}

// PostgresOptions tunes the connection pool. Zero values mean the defaults.
type PostgresOptions struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
}

// OpenPostgres connects to the PostgreSQL database that dsn names, either a
// postgres:// URL or a "key=value" connection string, and applies any pending
// schema migrations. The database must exist and use UTF-8.
func OpenPostgres(ctx context.Context, dsn string, opts PostgresOptions) (*Store, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, errors.New("meta/sqlstore: the PostgreSQL connection string is empty")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("meta/sqlstore: %s", redact(err, dsn))
	}
	if opts.MaxOpenConns <= 0 {
		opts.MaxOpenConns = 20
	}
	if opts.MaxIdleConns <= 0 {
		opts.MaxIdleConns = min(opts.MaxOpenConns, 5)
	}
	if opts.ConnMaxLifetime <= 0 {
		opts.ConnMaxLifetime = 30 * time.Minute
	}
	db.SetMaxOpenConns(opts.MaxOpenConns)
	db.SetMaxIdleConns(opts.MaxIdleConns)
	db.SetConnMaxLifetime(opts.ConnMaxLifetime)

	// The migrations table is created outside the write lock, and two
	// processes starting together could both try; one of them then fails
	// on the table's name. Taking the lock for the session first avoids it.
	lock, err := db.Conn(ctx)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("meta/sqlstore: connecting to PostgreSQL: %s", redact(err, dsn))
	}
	defer lock.Close()
	if _, err := lock.ExecContext(ctx, `SELECT pg_advisory_lock($1)`, int64(writeLock)+1); err != nil {
		db.Close()
		return nil, fmt.Errorf("meta/sqlstore: %s", redact(err, dsn))
	}
	defer lock.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock($1)`, int64(writeLock)+1)

	s, err := open(ctx, db, &postgresDialect)
	if err != nil {
		return nil, fmt.Errorf("meta/sqlstore: opening the PostgreSQL database: %s", redact(err, dsn))
	}
	return s, nil
}

// redact returns err's message without the password of the connection
// string, which drivers have been known to echo.
func redact(err error, dsn string) string {
	msg := err.Error()
	if u, perr := url.Parse(dsn); perr == nil && u.User != nil {
		if pw, ok := u.User.Password(); ok && pw != "" {
			msg = strings.ReplaceAll(msg, pw, "***")
			msg = strings.ReplaceAll(msg, url.QueryEscape(pw), "***")
		}
	}
	for _, field := range strings.Fields(dsn) {
		if pw, ok := strings.CutPrefix(field, "password="); ok && pw != "" {
			msg = strings.ReplaceAll(msg, pw, "***")
		}
	}
	return msg
}
