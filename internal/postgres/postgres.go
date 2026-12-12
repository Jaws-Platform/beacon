// Package postgres is Beacon's only SQL. It implements the control package's
// store on the existing beacon_local schema: the same rows, locks, lock order
// and append-only event history as the v0.9 controller, with no migrations.
package postgres

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jaws-Platform/beacon/internal/control"
)

//go:embed schema/local_schema.sql
var localSchema string

// privateRelease is the schema compatibility manifest of the managed
// installation this controller is released with.
//
//go:embed schema/private_schema_release.json
var privateRelease []byte

// schemaRanges lists the schema versions each build serves. Build 2 serves
// schema 2 only.
var schemaRanges = map[int][2]int{1: {1, 2}, 2: {2, 2}}

func managedBuild() (int, error) {
	var release struct {
		Build json.Number `json:"build"`
	}
	if err := json.Unmarshal(privateRelease, &release); err != nil {
		return 0, errors.New("Private Beacon requires an installed schema compatibility manifest")
	}
	build, err := strconv.Atoi(release.Build.String())
	if _, known := schemaRanges[build]; err != nil || !known {
		return 0, errors.New("Unrecognized Beacon schema build")
	}
	return build, nil
}

// DSN accepts only a PostgreSQL URL on IPv4 loopback with an explicit port and
// database, and pins the connection options.
func DSN(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgresql" && u.Scheme != "postgres") || u.Hostname() != "127.0.0.1" ||
		u.Port() == "" || u.Fragment != "" {
		return "", errors.New("BEACON_DATABASE_URL requires an explicit IPv4 loopback URL and port")
	}
	if u.Path == "" || u.RawQuery != "" || u.ForceQuery {
		return "", errors.New("BEACON_DATABASE_URL requires a database path and no query parameters")
	}
	u.RawQuery = "connect_timeout=3&sslmode=disable"
	return u.String(), nil
}

// Store is a bounded connection pool.
type Store struct{ pool *pgxpool.Pool }

// Open connects and verifies the database is reachable.
func Open(ctx context.Context, dsn string) (*Store, error) {
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("BEACON_DATABASE_URL is not a valid PostgreSQL URL")
	}
	config.MaxConns = 8
	config.MaxConnIdleTime = 5 * time.Minute
	// Ignore libpq environment overrides of the validated destination.
	config.ConnConfig.Fallbacks = nil
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to PostgreSQL: %w", err)
	}
	return &Store{pool}, nil
}

func (s *Store) Close() { s.pool.Close() }

func (s *Store) Write(ctx context.Context, fn func(control.Tx) error) error {
	return s.run(ctx, pgx.TxOptions{}, fn)
}

func (s *Store) Read(ctx context.Context, fn func(control.Tx) error) error {
	return s.run(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly}, fn)
}

func (s *Store) run(ctx context.Context, options pgx.TxOptions, fn func(control.Tx) error) error {
	transaction, err := s.pool.BeginTx(ctx, options)
	if err != nil {
		return err
	}
	// Rollback after a commit is a no-op; it also releases a failed transaction.
	defer transaction.Rollback(context.WithoutCancel(ctx))
	if err := fn(tx{transaction}); err != nil {
		return safe(err)
	}
	return safe(transaction.Commit(ctx))
}

// safe reduces a server error to its SQLSTATE. Server messages can quote
// statement parameters, and stored envelopes must never reach a log.
func safe(err error) error {
	var server *pgconn.PgError
	if errors.As(err, &server) {
		return fmt.Errorf("PostgreSQL refused the statement (SQLSTATE %s)", server.Code)
	}
	return err
}

// InitializeLocal creates or upgrades the unmanaged local schema.
func (s *Store) InitializeLocal(ctx context.Context) error {
	transaction, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer transaction.Rollback(context.WithoutCancel(ctx))
	if _, err := transaction.Conn().PgConn().Exec(ctx, localSchema).ReadAll(); err != nil {
		return err
	}
	return transaction.Commit(ctx)
}

// LegacySnapshotStaged reports whether a frozen legacy snapshot names the project.
func (s *Store) LegacySnapshotStaged(ctx context.Context, project string) (staged bool, err error) {
	err = s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM beacon_legacy.snapshot WHERE singleton AND projects ? $1)`,
		project).Scan(&staged)
	return staged, err
}

// VerifyManaged checks that this connection is the restricted runtime role,
// which can neither change the schema nor rewrite history, and that the
// managed schema version is one this build serves. It returns the build.
func (s *Store) VerifyManaged(ctx context.Context) (int, error) {
	var runtime, createObjects, changeHistory bool
	var versions []int
	build, err := managedBuild()
	if err != nil {
		return 0, err
	}
	transaction, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return 0, err
	}
	defer transaction.Rollback(context.WithoutCancel(ctx))
	err = transaction.QueryRow(ctx, `
		SELECT current_user = 'beacon_runtime',
		       has_schema_privilege('beacon_local', 'CREATE'),
		       has_table_privilege('beacon_local.events', 'UPDATE,DELETE,TRUNCATE')`).Scan(&runtime, &createObjects, &changeHistory)
	if err != nil {
		return 0, err
	}
	if !runtime || createObjects || changeHistory {
		return 0, errors.New("Private Beacon requires the restricted PostgreSQL runtime role")
	}
	rows, err := transaction.Query(ctx, `SELECT version::int FROM beacon_local.schema_version WHERE singleton`)
	if err != nil {
		return 0, err
	}
	if versions, err = pgx.CollectRows(rows, pgx.RowTo[int]); err != nil {
		return 0, err
	}
	if len(versions) != 1 {
		return 0, errors.New("Managed Beacon schema version is missing")
	}
	supported := schemaRanges[build]
	if versions[0] < supported[0] || versions[0] > supported[1] {
		return 0, fmt.Errorf("Beacon build %d cannot serve schema %d; supported range %d–%d",
			build, versions[0], supported[0], supported[1])
	}
	return build, nil
}
