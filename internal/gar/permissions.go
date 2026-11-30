package gar

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

func GrantReader(ctx context.Context, conn *pgx.Conn, reader string) error {
	state, err := ReadState(ctx, conn)
	if err != nil {
		return err
	}
	if state.Release == 0 {
		return errors.New("run init before granting search access")
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		role := pgx.Identifier{reader}.Sanitize()
		queries := []string{
			"GRANT USAGE ON SCHEMA gar TO " + role,
			"GRANT SELECT ON gar.search_entry, gar.dictionary TO " + role,
			"GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA gar TO " + role,
		}
		for _, query := range queries {
			if _, err := tx.Exec(ctx, query); err != nil {
				return err
			}
		}
		return nil
	})
}
