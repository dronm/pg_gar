package gar

import (
	"archive/zip"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
)

type Import struct {
	Release int64
	From    int64
	Regions []string
	Archive string
}

func (i Import) full() bool { return i.From == 0 }

var primaryKeys = map[string][]string{
	"object_version":    {"kind", "region", "row_id"},
	"hierarchy_version": {"division", "region", "row_id"},
	"dictionary":        {"kind", "id"},
}

var importTables = []string{"object_version", "hierarchy_version", "dictionary"}

func Apply(ctx context.Context, conn *pgx.Conn, job Import) error {
	if job.Release <= 0 || len(job.Regions) == 0 || job.From < 0 || (!job.full() && job.From >= job.Release) {
		return errors.New("invalid import release, predecessor or region list")
	}

	state, err := ReadState(ctx, conn)
	if err != nil {
		return err
	}

	if state.Release == job.Release && slices.Equal(job.Regions, state.Regions) {
		log.Printf("release %d is already applied", job.Release)
		return nil
	}
	if job.full() && job.Release < state.Release {
		return fmt.Errorf("snapshot release %d predates installed release %d", job.Release, state.Release)
	}
	if !job.full() && (state.Release != job.From || !slices.Equal(job.Regions, state.Regions)) {
		return fmt.Errorf("delta %d requires release %d for regions %v, found release %d for %v",
			job.Release, job.From, job.Regions, state.Release, state.Regions)
	}

	archive, err := zip.OpenReader(job.Archive)
	if err != nil {
		return fmt.Errorf("open GAR ZIP: %w", err)
	}
	defer archive.Close()
	if err := verifyVersion(&archive.Reader, job.Release); err != nil {
		return err
	}
	entries, err := selectEntries(&archive.Reader, job.Regions, job.full())
	if err != nil {
		return err
	}

	mode := "delta"
	if job.full() {
		mode = "full"
	}
	var count int64
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if err := createStaging(ctx, tx); err != nil {
			return err
		}
		for _, file := range entries {
			rows, err := copyEntry(ctx, tx, file)
			if err != nil {
				return fmt.Errorf("%s: %w", file.Name, err)
			}
			count += rows
			log.Printf("read %s (%d rows)", file.Name, rows)
		}

		if job.full() {
			if _, err := tx.Exec(ctx, "TRUNCATE gar.object_version, gar.hierarchy_version, gar.dictionary"); err != nil {
				return err
			}
		}

		var changed int64
		if count > 0 {
			for _, table := range importTables {
				modified, err := mergeTable(ctx, tx, table, job.full())
				if err != nil {
					return fmt.Errorf("merge %s: %w", table, err)
				}
				changed += modified
			}
		}
		if changed > 0 || job.full() {
			if err := runScript(ctx, tx, "rebuild.sql"); err != nil {
				return err
			}
			if err := validateSearch(ctx, tx, job); err != nil {
				return err
			}
		}

		_, err := tx.Exec(ctx, `
			INSERT INTO gar.state (release, regions) VALUES ($1, $2)
			ON CONFLICT (singleton) DO UPDATE SET
				release = EXCLUDED.release, regions = EXCLUDED.regions, applied_at = now()
		`, job.Release, job.Regions)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO gar.import_log (release, mode, regions, imported_rows) VALUES ($1, $2, $3, $4)
		`, job.Release, mode, job.Regions, count)
		return err
	})
	if err == nil {
		log.Printf("applied %s release %d for regions %v (%d source rows)", mode, job.Release, job.Regions, count)
	}
	return err
}

func createStaging(ctx context.Context, tx pgx.Tx) error {
	for _, table := range importTables {
		_, err := tx.Exec(ctx, fmt.Sprintf(
			"CREATE TEMP TABLE stage_%s (LIKE gar.%s INCLUDING CONSTRAINTS) ON COMMIT DROP", table, table))
		if err != nil {
			return err
		}
	}
	return nil
}

func copyEntry(ctx context.Context, tx pgx.Tx, file archiveEntry) (int64, error) {
	stream, err := file.Open()
	if err != nil {
		return 0, err
	}
	defer stream.Close()

	source := &rows{ctx: ctx, dec: xml.NewDecoder(stream), entry: file}
	return tx.CopyFrom(ctx, pgx.Identifier{"stage_" + file.table}, tableColumns[file.table], source)
}

func mergeTable(ctx context.Context, tx pgx.Tx, table string, full bool) (int64, error) {
	columns := tableColumns[table]
	list := strings.Join(columns, ", ")
	query := fmt.Sprintf("INSERT INTO gar.%s AS stored (%s) SELECT %s FROM stage_%s", table, list, list, table)
	if !full {
		keys := primaryKeys[table]
		assignments := make([]string, 0, len(columns)-len(keys))
		var oldValues, newValues []string
		for _, column := range columns {
			if !slices.Contains(keys, column) {
				assignments = append(assignments, fmt.Sprintf("%s = EXCLUDED.%s", column, column))
				oldValues = append(oldValues, "stored."+column)
				newValues = append(newValues, "EXCLUDED."+column)
			}
		}
		query += fmt.Sprintf(" ON CONFLICT (%s) DO UPDATE SET %s WHERE (%s) IS DISTINCT FROM (%s)",
			strings.Join(keys, ", "), strings.Join(assignments, ", "),
			strings.Join(oldValues, ", "), strings.Join(newValues, ", "))
	}
	tag, err := tx.Exec(ctx, query)
	if err != nil || tag.RowsAffected() == 0 {
		return tag.RowsAffected(), err
	}
	_, err = tx.Exec(ctx, "ANALYZE gar."+table)
	return tag.RowsAffected(), err
}

func validateSearch(ctx context.Context, tx pgx.Tx, job Import) error {
	if job.full() {
		var missing []string
		err := tx.QueryRow(ctx, `
			SELECT ARRAY(
				SELECT r.code FROM unnest($1::text[]) AS r(code)
				WHERE NOT EXISTS (
					SELECT 1 FROM gar.search_entry s
					WHERE s.region = r.code AND s.division = 'adm' AND s.kind = 'address'
				)
			)
		`, job.Regions).Scan(&missing)
		if err != nil {
			return err
		}
		if len(missing) != 0 {
			return fmt.Errorf("no administrative address tree for regions %v", missing)
		}
	}

	var unresolved int64
	err := tx.QueryRow(ctx, `
		SELECT count(*)
		FROM current_object AS o
		WHERE NOT EXISTS (
			SELECT 1 FROM gar.search_entry AS s
			WHERE s.division = 'adm' AND s.kind = o.kind AND s.object_id = o.object_id
		)
	`).Scan(&unresolved)
	if err != nil {
		return err
	}
	if unresolved > 0 {
		log.Printf("%d active objects omitted from administrative search due to missing address paths or house numbers", unresolved)
	}

	_, err = tx.Exec(ctx, "ANALYZE gar.search_entry")
	return err
}
