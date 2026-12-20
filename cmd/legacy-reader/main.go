// The helper owns a single read-only transaction outside CPA's POSIX lock domain.
package main

import (
	"context"
	"database/sql"
	"encoding/gob"
	"errors"
	"io"
	"os"

	"github.com/markhuangai/cpa-plugin-model-router/internal/legacyreader"
	"github.com/mattn/go-sqlite3"
)

func main() {
	if serve() != nil {
		os.Exit(1)
	}
}

func serve() (result error) {
	in, out := gob.NewDecoder(os.Stdin), gob.NewEncoder(os.Stdout)
	var dsn string
	if err := in.Decode(&dsn); err != nil {
		return err
	}
	// Consume the first request before replying, even if SQLite fails to open.
	// Otherwise the parent can see a broken pipe instead of the SQLite code.
	var req legacyreader.Request
	if err := in.Decode(&req); err != nil {
		return err
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return finishQuery(out, err)
	}
	defer func() { result = errors.Join(result, db.Close()) }()
	tx, err := db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return finishQuery(out, err)
	}
	defer func() { result = errors.Join(result, tx.Rollback()) }()
	if _, err := tx.Exec("PRAGMA trusted_schema=OFF; PRAGMA query_only=ON"); err != nil {
		return finishQuery(out, err)
	}
	query := legacyreader.Query(context.Background(), tx)
	for {
		err := query(req.SQL, req.Columns, func(v []any) error {
			return out.Encode(legacyreader.Response{Row: v})
		})
		if err := finishQuery(out, err); err != nil {
			return err
		}
		if err := in.Decode(&req); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
	}
}

func finishQuery(out *gob.Encoder, err error) error {
	var end legacyreader.Response
	if err != nil {
		var sqlite sqlite3.Error
		if !errors.As(err, &sqlite) || sqlite.ExtendedCode == 0 {
			return err
		}
		end.Code = int(sqlite.ExtendedCode)
	}
	return out.Encode(end)
}
