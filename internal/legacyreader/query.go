// Package legacyreader streams SQLite values without losing their storage classes.
package legacyreader

import (
	"context"
	"database/sql"
)

type Request struct {
	SQL     string
	Columns int
}

// A nil row terminates a query, with the extended SQLite code on failure.
type Response struct {
	Row  []any
	Code int
}

func Query(ctx context.Context, tx *sql.Tx) func(string, int, func([]any) error) error {
	return func(query string, n int, visit func([]any) error) error {
		rows, err := tx.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		values, ptrs := make([]any, n), make([]any, n)
		for i := range values {
			ptrs[i] = &values[i]
		}
		for rows.Next() {
			if err = rows.Scan(ptrs...); err != nil {
				return err
			}
			if err = visit(values); err != nil {
				return err
			}
		}
		return rows.Err()
	}
}
