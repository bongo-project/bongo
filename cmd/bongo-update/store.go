package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// store is what the handler and the rollup job need from the database.
type store interface {
	// Record notes that an instance was seen on day with version. Recording
	// the same triple twice is not an error.
	Record(ctx context.Context, day, version, id string) error
	// Rollup counts every day before today into daily_counts, deletes those
	// days' IDs, deletes instances last seen before active and counts for days
	// before cutoff, in one transaction.
	Rollup(ctx context.Context, today, active, cutoff string) error
}

// versionCount is an aggregate for one version. It never carries an ID.
type versionCount struct {
	Version   string
	Instances int64
	New       int64
}

// countReader is the read side the metrics handler needs.
type countReader interface {
	// CountsOnDay returns the rolled-up counts of day, ordered by version.
	CountsOnDay(ctx context.Context, day string) ([]versionCount, error)
	// ActiveSince returns the distinct instances last seen on or after day,
	// by their latest version, ordered by version. New is not filled.
	ActiveSince(ctx context.Context, day string) ([]versionCount, error)
}

// pgStore is the PostgreSQL implementation.
type pgStore struct {
	pool *pgxpool.Pool
}

// errDatabaseConfig is returned for a DSN that does not parse. Its text is
// fixed: the parser's own message can carry parts of the DSN.
var errDatabaseConfig = errors.New("database configuration is invalid")

// openStore builds the pool (connections are made lazily) from dsn.
func openStore(dsn string) (*pgStore, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errDatabaseConfig
	}
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		return nil, errDatabaseConfig
	}
	return &pgStore{pool: pool}, nil
}

// Close releases the pool.
func (s *pgStore) Close() { s.pool.Close() }

// EnsureSchema creates the tables when they are missing.
func (s *pgStore) EnsureSchema(ctx context.Context) error {
	for _, q := range []string{createSeen, createDailyCounts, addNewInstances, createInstances} {
		if _, err := s.pool.Exec(ctx, q); err != nil {
			return fmt.Errorf("create schema: %w", err)
		}
	}
	return nil
}

// Record implements store. The day's seen row and the instance row are
// written together.
func (s *pgStore) Record(ctx context.Context, day, version, id string) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, insertSeen, day, version, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, upsertInstance, day, version, id)
		return err
	})
	if err != nil {
		return fmt.Errorf("record seen: %w", err)
	}
	return nil
}

// Rollup implements store. Instances expire after the days are counted, so
// the new-instance join still finds the rows it needs.
func (s *pgStore) Rollup(ctx context.Context, today, active, cutoff string) error {
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		for _, q := range []struct {
			sql, arg string
		}{{rollupSQL, today}, {expireInstancesSQL, active}, {retentionSQL, cutoff}} {
			if _, err := tx.Exec(ctx, q.sql, q.arg); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("rollup: %w", err)
	}
	return nil
}

// CountsOnDay implements countReader.
func (s *pgStore) CountsOnDay(ctx context.Context, day string) ([]versionCount, error) {
	rows, err := s.pool.Query(ctx, selectDay, day)
	if err != nil {
		return nil, fmt.Errorf("counts on day: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (versionCount, error) {
		var c versionCount
		err := r.Scan(&c.Version, &c.Instances, &c.New)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("counts on day: %w", err)
	}
	return out, nil
}

// ActiveSince implements countReader.
func (s *pgStore) ActiveSince(ctx context.Context, day string) ([]versionCount, error) {
	rows, err := s.pool.Query(ctx, selectActive, day)
	if err != nil {
		return nil, fmt.Errorf("active instances: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (versionCount, error) {
		var c versionCount
		err := r.Scan(&c.Version, &c.Instances)
		return c, err
	})
	if err != nil {
		return nil, fmt.Errorf("active instances: %w", err)
	}
	return out, nil
}

// describeErr is the only text about a database error that reaches a log:
// the SQLSTATE when there is one, otherwise a fixed phrase. Driver messages
// can name the host, user and database, so they are never logged.
func describeErr(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return "sqlstate " + pe.Code
	}
	return "database error"
}

// errNotReachable is the fixed startup failure; it carries no driver text.
var errNotReachable = errors.New("database is not reachable")

// waitForSchema retries EnsureSchema until it works or total elapses.
func waitForSchema(ctx context.Context, s *pgStore, every, total time.Duration) error {
	deadline := time.Now().Add(total)
	for {
		attemptCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := s.EnsureSchema(attemptCtx)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil || time.Now().Add(every).After(deadline) {
			return errNotReachable
		}
		select {
		case <-ctx.Done():
			return errNotReachable
		case <-time.After(every):
		}
	}
}
