package main

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
)

// A damaged b-tree may return readable keys out of order, or stop at a
// corrupt page. Neither a key inversion nor an error makes an already
// returned row bad. Walk both ends and probe disjoint ranges with SQLite,
// not a page parser. Any structural anomaly permanently leaves unknown
// completeness, even when a later statement returns without an error.
type recoveryRange struct{ lo, hi int64 }

func recoverTable(ctx context.Context, tx *sql.Tx, table string, cols []string, salvage bool, visit func(int64, []any) error) (bool, error) {
	type scanResult struct {
		first, last              int64
		seen, corrupt, unordered bool
	}
	base := "SELECT rowid," + strings.Join(cols, ",") + " FROM " + table + " NOT INDEXED"
	scan := func(r recoveryRange, descending, whole bool) (res scanResult, ret error) {
		order := "ASC"
		if descending {
			order = "DESC"
		}
		var rows *sql.Rows
		var err error
		if whole {
			// A plain cursor must not use an artificial lower/upper seek to
			// enter a tree whose search keys may already be out of order.
			rows, err = tx.QueryContext(ctx, base+" ORDER BY rowid "+order)
		} else {
			rows, err = tx.QueryContext(ctx, base+" WHERE rowid>=? AND rowid<=? ORDER BY rowid "+order, r.lo, r.hi)
		}
		if err != nil {
			if isSQLiteCorruption(err) {
				res.corrupt = true
				return res, nil
			}
			return res, err
		}
		var id int64
		vals := make([]any, len(cols))
		ptr := make([]any, len(cols)+1)
		ptr[0] = &id
		for n := range vals {
			ptr[n+1] = &vals[n]
		}
		for rows.Next() {
			if err = rows.Scan(ptr...); err != nil {
				break
			}
			if id < r.lo || id > r.hi || res.seen && (descending && id >= res.last || !descending && id <= res.last) {
				res.unordered = true
			}
			if v := visit(id, vals); v != nil {
				// A destination error cannot initiate additional salvage.
				return res, errors.Join(v, rows.Close())
			}
			if !res.seen {
				res.first = id
			}
			res.seen = true
			res.last = id
		}
		err = errors.Join(err, rows.Err(), rows.Close())
		if isSQLiteCorruption(err) {
			res.corrupt = true
			return res, nil
		}
		return res, err
	}

	full := recoveryRange{math.MinInt64, math.MaxInt64}
	forward, err := scan(full, false, true)
	if err != nil {
		return false, err
	}
	if !forward.corrupt && !forward.unordered {
		return false, nil
	}
	if !salvage {
		return true, nil // a current or staged validation pass must not certify this tree
	}
	// Do not use the forward cursor's last seen key as an entry bound for
	// the reverse pass. A damaged separator can hide rows on either side.
	reverse, err := scan(full, true, true)
	if err != nil {
		return false, err
	}
	// The destination de-duplicates repeated physical rows across all
	// these passes. Search with both directions whenever a probe faults.
	bounds := func(r recoveryRange, a, b scanResult) recoveryRange {
		if a.unordered || b.unordered {
			return r
		}
		if a.seen && a.last >= r.lo && a.last < r.hi {
			r.lo = a.last + 1
		}
		if b.seen && b.last > r.lo && b.last <= r.hi {
			r.hi = b.last - 1
		}
		return r
	}
	var q []recoveryRange
	add := func(r recoveryRange, a, b scanResult) {
		if r.lo >= r.hi {
			return
		}
		// Focus a disordered probe around the cursor observations rather
		// than repeatedly halving an otherwise empty 64-bit key space.
		lo, hi := r.lo, r.hi
		if a.unordered || b.unordered {
			x, y := a.first, b.first
			if x > y {
				x, y = y, x
			}
			if a.seen && b.seen && x >= r.lo && y <= r.hi && x < y {
				lo, hi = x, y
			}
		}
		mid := int64(uint64(lo) + (uint64(hi)-uint64(lo))/2)
		q = append(q, recoveryRange{r.lo, mid}, recoveryRange{mid + 1, r.hi})
	}
	if forward.corrupt && reverse.corrupt || forward.unordered || reverse.unordered {
		add(bounds(full, forward, reverse), forward, reverse)
	}
	const maxRecoveryProbes = 128
	for probes := 2; len(q) != 0 && probes < maxRecoveryProbes; {
		r := q[0]
		q = q[1:]
		a, err := scan(r, false, false)
		probes++
		if err != nil {
			return false, err
		}
		if (!a.corrupt && !a.unordered) || probes == maxRecoveryProbes {
			continue
		}
		b, err := scan(r, true, false)
		probes++
		if err != nil {
			return false, err
		}
		if a.corrupt && b.corrupt || a.unordered || b.unordered {
			add(bounds(r, a, b), a, b)
		}
	}
	return true, nil
}
