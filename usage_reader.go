package main

import (
	"context"
	"encoding/gob"
	"errors"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/markhuangai/cpa-plugin-model-router/internal/legacyreader"
	"github.com/mattn/go-sqlite3"
)

var (
	errReaderStart  = errors.New("cannot start isolated legacy reader")
	errReaderStream = errors.New("isolated legacy reader interrupted")
)

func createReaderDirectory(parent string) (string, error) {
	dir := filepath.Join(parent, "model-router-reader-"+diagnosticOperationID())
	if err := createRecoveryDirectory(dir); err != nil {
		return "", err
	}
	if err := privateRecoveryDir(dir); err != nil {
		return "", errors.Join(err, os.Remove(dir))
	}
	return dir, nil
}

func readIsolated(ctx context.Context, path string, visit func(usageQuery) error) (result error) {
	if len(readerBinary) == 0 {
		return errReaderStart
	}
	dir, err := createReaderDirectory(os.TempDir())
	if err != nil {
		return errors.Join(errReaderStart, err)
	}
	defer func() { result = errors.Join(result, os.Remove(dir)) }()
	name := filepath.Join(dir, "reader.exe")
	defer func() {
		if e := os.Remove(name); e != nil && !errors.Is(e, os.ErrNotExist) {
			result = errors.Join(result, e)
		}
	}()
	if err = os.WriteFile(name, readerBinary, 0700); err != nil {
		return errors.Join(errReaderStart, err)
	}
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(child, name)
	cmd.Env = []string{}
	input, err := cmd.StdinPipe()
	if err != nil {
		return errors.Join(errReaderStart, err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		return errors.Join(errReaderStart, err, input.Close())
	}
	if err = cmd.Start(); err != nil {
		return errors.Join(errReaderStart, err)
	}
	defer func() {
		// Stop a producer blocked in a pipe if validation or a destination write failed.
		if result != nil {
			cancel()
		}
		closeErr := input.Close()
		waitErr := cmd.Wait()
		if result == nil && (closeErr != nil || waitErr != nil) {
			result = errors.Join(errReaderStream, closeErr, waitErr)
		}
	}()
	send, receive := gob.NewEncoder(input), gob.NewDecoder(output)
	if err := send.Encode(sqliteReadOnlyDSN(path)); err != nil {
		return errors.Join(errReaderStream, err)
	}
	q := usageQuery(func(sql string, n int, row func([]any) error) error {
		if err := send.Encode(legacyreader.Request{SQL: sql, Columns: n}); err != nil {
			return errors.Join(errReaderStream, err)
		}
		for {
			var resp legacyreader.Response
			if err := receive.Decode(&resp); err != nil {
				return errors.Join(errReaderStream, err)
			}
			if resp.Code != 0 {
				return sqlite3.Error{Code: sqlite3.ErrNo(resp.Code & 255), ExtendedCode: sqlite3.ErrNoExtended(resp.Code)}
			}
			if resp.Row == nil {
				return nil
			}
			if len(resp.Row) != n {
				return errReaderStream
			}
			// Gob decodes a zero-length BLOB as a typed nil slice. SQLite
			// would bind that as NULL, which is a distinct settings value.
			for i, v := range resp.Row {
				if b, ok := v.([]byte); ok && b == nil {
					resp.Row[i] = []byte{}
				}
			}
			if err := row(resp.Row); err != nil {
				return err
			}
		}
	})
	mode, err := q.singleton("PRAGMA journal_mode", 1)
	if err != nil {
		return err
	}
	if mode[0] != "wal" {
		return errLegacyJournal
	}
	return visit(q)
}
