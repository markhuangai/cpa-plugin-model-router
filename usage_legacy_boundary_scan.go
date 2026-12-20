package main

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type legacyBoundaryRequest struct {
	key      string
	identity minuteAggregate
	record   storedUsageRecord
}

type legacyBoundaryAggregate struct {
	key   string
	stamp int64
	value minuteAggregate
}

const (
	legacyBoundaryMaxBytes      = 1 << 20
	legacyBoundaryMaxReadGroups = 4096
	legacyBoundaryMaxReadBytes  = 16 << 20
)

func verifyImportedMinutes(ctx context.Context, tx *sql.Tx, highWater int64) (retErr error) {
	detail, err := tx.QueryContext(ctx, `SELECT sequence,requested_at_ns,
		CASE WHEN length(CAST(payload AS BLOB)) <= ? THEN payload END
		FROM main.requests INDEXED BY requests_requested_at_sequence
		ORDER BY requested_at_ns,sequence`, legacyBoundaryMaxBytes)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, detail.Close()) }()
	minutes, err := tx.QueryContext(ctx, `SELECT CASE WHEN length(key) <= ? THEN key END,minute_ns,
		CASE WHEN length(CAST(payload AS BLOB)) <= ? THEN payload END
		FROM main.minute_aggregates INDEXED BY minute_aggregates_minute ORDER BY minute_ns`, legacyBoundaryMaxBytes, legacyBoundaryMaxBytes)
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, minutes.Close()) }()

	d, hasDetail, err := readBoundaryRequest(detail, highWater)
	if err != nil {
		return err
	}
	a, hasAggregate, err := nextLegacyBoundaryAggregate(minutes)
	if err != nil {
		return err
	}
	for hasDetail {
		minute := d.identity.Minute.UnixNano()
		if hasAggregate && a.stamp < minute {
			return invalidRetentionData("extra derived minute")
		}
		expected := make(map[string]minuteAggregate)
		keyBytes := 0
		for hasDetail && d.identity.Minute.UnixNano() == minute {
			if _, known := expected[d.key]; !known {
				keyBytes += len(d.key)
				if len(expected) >= legacyBoundaryMaxReadGroups || keyBytes > legacyBoundaryMaxReadBytes {
					return invalidRetentionData("derived verification minute limit")
				}
			}
			if err = accumulateLegacyBoundary(expected, d); err != nil {
				return err
			}
			d, hasDetail, err = readBoundaryRequest(detail, highWater)
			if err != nil {
				return err
			}
		}
		for hasAggregate && a.stamp == minute {
			want, present := expected[a.key]
			if !present || want != a.value {
				return invalidRetentionData("present aggregate disagrees with primary history")
			}
			delete(expected, a.key)
			a, hasAggregate, err = nextLegacyBoundaryAggregate(minutes)
			if err != nil {
				return err
			}
		}
		if len(expected) != 0 {
			return invalidRetentionData("missing destination aggregate")
		}
	}
	if hasAggregate {
		return invalidRetentionData("extra derived history")
	}
	return nil
}

func readBoundaryRequest(rows *sql.Rows, highWater int64) (legacyBoundaryRequest, bool, error) {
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
	if !i || !a || !p || id < 1 || id > highWater || at <= 0 {
		return d, false, invalidRetentionData("unverified primary usage row")
	}
	if ok := decodeRecoveryRequest(raw, &record, false); !ok ||
		record.Sequence != uint64(id) || !record.RequestedAt.Equal(time.Unix(0, at)) {
		return d, false, invalidRetentionData("unverified primary usage row")
	}
	key, group, err := minuteAggregateFor(record)
	if err != nil {
		return d, false, err
	}
	return legacyBoundaryRequest{key: string(key), identity: group, record: record}, true, nil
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
		return a, false, invalidRetentionData("unverified derived usage row")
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
			return invalidRetentionData("derived usage counter overflow")
		}
	}
	groups[detail.key] = group
	return nil
}
