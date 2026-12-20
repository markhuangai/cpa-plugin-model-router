package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"time"
)

type legacyBoundaryRequest struct {
	seq, stamp int64
	rawBytes   int
	key        string
	identity   minuteAggregate
	record     storedUsageRecord
}

type legacyBoundaryAggregate struct {
	key   string
	stamp int64
	value minuteAggregate
}

// Replace the ordinary weighted-total request/minute comparison on this
// narrow path. Indexed streams cover both key sets exactly. Only one
// minute's map and a capped set of earliest detail rows are kept; there
// is no full-database TEMP index, repair scratch DB, or second logical scan.
func compareLegacyBoundary(ctx context.Context, tx *sql.Tx, highWater, cutoff int64) (plan legacyBoundaryPlan, retErr error) {
	return inspectUsageMinutes(ctx, tx, highWater, cutoff, nil)
}

// Detached imports rebuild every group, so only the in-place repair needs to retain individual boundary rows.
func inspectUsageMinutes(ctx context.Context, tx *sql.Tx, highWater, cutoff int64, detached *recoveryState) (plan legacyBoundaryPlan, retErr error) {
	plan.cutoff = cutoff
	detail, err := tx.QueryContext(ctx, `SELECT sequence,requested_at_ns,
		CASE WHEN length(CAST(payload AS BLOB)) <= ? THEN payload END
		FROM main.requests INDEXED BY requests_requested_at_sequence
		ORDER BY requested_at_ns,sequence`, legacyBoundaryMaxBytes)
	if err != nil {
		return plan, err
	}
	defer func() { retErr = errors.Join(retErr, detail.Close()) }()
	minutes, err := tx.QueryContext(ctx, `SELECT CASE WHEN length(key) <= ? THEN key END,minute_ns,
		CASE WHEN length(CAST(payload AS BLOB)) <= ? THEN payload END
		FROM main.minute_aggregates INDEXED BY minute_aggregates_minute ORDER BY minute_ns`, legacyBoundaryMaxBytes, legacyBoundaryMaxBytes)
	if err != nil {
		return plan, err
	}
	defer func() { retErr = errors.Join(retErr, minutes.Close()) }()

	d, hasDetail, err := nextLegacyBoundaryRequest(detail, highWater)
	if err != nil {
		return plan, err
	}
	a, hasAggregate, err := nextLegacyBoundaryAggregate(minutes)
	if err != nil {
		return plan, err
	}
	if hasDetail {
		plan.minute = d.identity.Minute.UnixNano()
	}
	for hasDetail {
		minute := d.identity.Minute.UnixNano()
		first := minute == plan.minute
		if hasAggregate && a.stamp < minute {
			return plan, legacyBoundaryRefused("extra derived minute")
		}
		expected := make(map[string]minuteAggregate)
		var firstRows []legacyBoundaryRequest
		keyBytes, firstBytes := 0, 0
		for hasDetail && d.identity.Minute.UnixNano() == minute {
			if _, known := expected[d.key]; !known {
				keyBytes += len(d.key)
				if len(expected) >= legacyBoundaryMaxReadGroups || keyBytes > legacyBoundaryMaxReadBytes {
					return plan, legacyBoundaryRefused("derived verification minute limit")
				}
			}
			if first && detached == nil {
				firstBytes += d.rawBytes
				if len(firstRows) == retentionBatchSize || firstBytes > legacyBoundaryMaxBytes {
					return plan, legacyBoundaryRefused("boundary detail batch limit")
				}
				firstRows = append(firstRows, d)
			}
			if err = accumulateLegacyBoundary(expected, d); err != nil {
				return plan, err
			}
			d, hasDetail, err = nextLegacyBoundaryRequest(detail, highWater)
			if err != nil {
				return plan, err
			}
		}
		for hasAggregate && a.stamp == minute {
			want, present := expected[a.key]
			if !present || want != a.value {
				return plan, legacyBoundaryRefused("present aggregate disagrees with primary history")
			}
			delete(expected, a.key)
			a, hasAggregate, err = nextLegacyBoundaryAggregate(minutes)
			if err != nil {
				return plan, err
			}
		}
		if len(expected) != 0 {
			if !first {
				return plan, legacyBoundaryRefused("non-earliest missing aggregate")
			}
			if detached != nil {
				day, parseErr := time.Parse(time.DateOnly, string(detached.Prune.Data))
				age := day.Sub(time.Unix(0, minute).UTC().Truncate(24 * time.Hour))
				if detached.Policy != 0 || parseErr != nil || age < 24*time.Hour || age > 3650*24*time.Hour {
					return plan, legacyBoundaryRefused("unproved released prune boundary")
				}
			} else if err = plan.prepareMissing(expected, firstRows); err != nil {
				return plan, err
			}
		}
	}
	if hasAggregate {
		return plan, legacyBoundaryRefused("extra derived history")
	}
	return plan, nil
}

func nextLegacyBoundaryRequest(rows *sql.Rows, highWater int64) (legacyBoundaryRequest, bool, error) {
	var d legacyBoundaryRequest
	if !rows.Next() {
		return d, false, rows.Err()
	}
	var seq, stamp, payload any
	if err := rows.Scan(&seq, &stamp, &payload); err != nil {
		return d, false, err
	}
	id, i := seq.(int64)
	at, a := stamp.(int64)
	raw, p := rawRecoveryJSON(payload)
	var record storedUsageRecord
	// No timestamp reconstruction or lenient forward codec inference on
	// an ordinary open that would change derived state. A matching signed
	// timestamp is checked as an instant (not a possibly wrapped UnixNano).
	if !i || !a || !p || id < 1 || id > highWater || at <= 0 {
		return d, false, legacyBoundaryRefused("unverified primary usage row")
	}
	if _, ok := decodeRecoveryRequest(raw, &record, false, true); !ok ||
		record.Sequence != uint64(id) || !record.RequestedAt.Equal(time.Unix(0, at)) {
		return d, false, legacyBoundaryRefused("unverified primary usage row")
	}
	key, group, err := minuteAggregateFor(record)
	if err != nil {
		return d, false, err
	}
	return legacyBoundaryRequest{seq: id, stamp: at, rawBytes: len(raw), key: string(key), identity: group, record: record}, true, nil
}

func nextLegacyBoundaryAggregate(rows *sql.Rows) (legacyBoundaryAggregate, bool, error) {
	var a legacyBoundaryAggregate
	if !rows.Next() {
		return a, false, rows.Err()
	}
	var k, n, payload any
	if err := rows.Scan(&k, &n, &payload); err != nil {
		return a, false, err
	}
	key, valid := k.([]byte)
	ns, t := n.(int64)
	raw, p := rawRecoveryJSON(payload)
	var group minuteAggregate
	stamp := time.Unix(0, ns).UTC()
	if !valid || !t || !p || ns <= 0 || !stamp.Equal(stamp.Truncate(time.Minute)) ||
		!decodeRecoveryAggregate(raw, &group, true) || !group.Minute.Equal(stamp) ||
		group.Requests == 0 || string(aggregateIdentity(group)) != string(key) {
		return a, false, legacyBoundaryRefused("unverified derived usage row")
	}
	group.Minute = stamp
	return legacyBoundaryAggregate{key: string(key), stamp: ns, value: group}, true, nil
}

func legacyBoundaryCounters(m minuteAggregate) [12]uint64 {
	return [12]uint64{m.Requests, m.FailedRequests, m.InputTokens, m.OutputTokens, m.ReasoningTokens, m.CachedTokens,
		m.CacheReadTokens, m.EffectiveCacheReadTokens, m.CacheCreationTokens, m.TotalTokens, m.LatencyTotal, m.TTFTTotal}
}

func accumulateLegacyBoundary(groups map[string]minuteAggregate, detail legacyBoundaryRequest) error {
	group, found := groups[detail.key]
	if !found {
		group = detail.identity
	}
	before := legacyBoundaryCounters(group)
	group.usageCounters.add(detail.record)
	group.LatencyTotal += detail.record.LatencyNS
	group.TTFTTotal += detail.record.TTFTNS
	for i, after := range legacyBoundaryCounters(group) {
		if after < before[i] {
			return legacyBoundaryRefused("derived usage counter overflow")
		}
	}
	groups[detail.key] = group
	return nil
}

func (p *legacyBoundaryPlan) prepareMissing(missing map[string]minuteAggregate, rows []legacyBoundaryRequest) error {
	retained := make(map[string]minuteAggregate, len(missing))
	for _, row := range rows {
		if _, absent := missing[row.key]; !absent {
			continue
		}
		if row.stamp < p.cutoff {
			p.expired = append(p.expired, legacyBoundaryExpiry{id: row.seq, stamp: row.stamp})
		} else if err := accumulateLegacyBoundary(retained, row); err != nil {
			return err
		}
	}
	// A fully expired missing key stays absent. The only rebuilt values
	// come from current cutoff-inclusive raw survivors on this snapshot.
	bytes := 0
	for key, group := range retained {
		raw, err := json.Marshal(group)
		if err != nil {
			return err
		}
		bytes += len(key) + len(raw)
		if bytes > legacyBoundaryMaxBytes {
			return legacyBoundaryRefused("boundary aggregate byte limit")
		}
		p.derived = append(p.derived, legacyBoundaryInsert{key: key, payload: raw})
	}
	sort.Slice(p.derived, func(i, j int) bool { return p.derived[i].key < p.derived[j].key })
	return nil
}
