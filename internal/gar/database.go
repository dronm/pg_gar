package gar

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

//go:embed sql/*.sql
var scripts embed.FS

const lockID int64 = 0x70675f676172

type State struct {
	Release   int64
	Regions   []string
	AppliedAt time.Time
}

func CreateDatabase(ctx context.Context, cfg *pgx.ConnConfig) error {
	admin := cfg.Copy()
	admin.Database = "postgres"
	conn, err := pgx.ConnectConfig(ctx, admin)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	_, err = conn.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{cfg.Database}.Sanitize()+" TEMPLATE template0 ENCODING 'UTF8'")
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42P04" {
		return nil
	}
	return err
}

func Lock(ctx context.Context, conn *pgx.Conn) error {
	var locked bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", lockID).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return errors.New("another pg-gar operation is running")
	}
	return nil
}

func runScript(ctx context.Context, tx pgx.Tx, file string) error {
	body, err := scripts.ReadFile("sql/" + file)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, string(body), pgx.QueryExecModeSimpleProtocol)
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	return nil
}

func Migrate(ctx context.Context, conn *pgx.Conn) error {
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			CREATE SCHEMA IF NOT EXISTS gar;
			CREATE TABLE IF NOT EXISTS gar.schema_migrations (
				name text PRIMARY KEY,
				applied_at timestamptz NOT NULL DEFAULT now()
			)
		`, pgx.QueryExecModeSimpleProtocol)
		if err != nil {
			return err
		}

		entries, err := scripts.ReadDir("sql")
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if name[0] < '0' || name[0] > '9' {
				continue
			}
			var applied bool
			err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM gar.schema_migrations WHERE name = $1)", name).Scan(&applied)
			if err != nil {
				return err
			}
			if applied {
				continue
			}
			if err := runScript(ctx, tx, name); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, "INSERT INTO gar.schema_migrations (name) VALUES ($1)", name); err != nil {
				return err
			}
		}
		return nil
	})
}

func ReadState(ctx context.Context, conn *pgx.Conn) (State, error) {
	var state State
	var exists bool
	if err := conn.QueryRow(ctx, "SELECT to_regclass('gar.state') IS NOT NULL").Scan(&exists); err != nil || !exists {
		return state, err
	}
	err := conn.QueryRow(ctx, "SELECT release, regions, applied_at FROM gar.state WHERE singleton").
		Scan(&state.Release, &state.Regions, &state.AppliedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return state, err
}

func Regions(input string) ([]string, error) {
	seen := make(map[string]bool)
	var regions []string
	for _, value := range strings.Split(input, ",") {
		region := strings.TrimSpace(value)
		if !regionPattern.MatchString(region) {
			return nil, fmt.Errorf("invalid region %q (expected a two-digit GAR region code)", region)
		}
		if !seen[region] {
			seen[region] = true
			regions = append(regions, region)
		}
	}
	slices.Sort(regions)
	return regions, nil
}
