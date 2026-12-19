package main

import "database/sql"

type sharedActivityUpdate uint8

const (
	sharedActivityCurrent sharedActivityUpdate = iota
	sharedActivityAddIndex
	sharedActivityAddReleasedTables
)

var releasedActivityTables = [...]string{"route_activity_owners", "route_activity", "route_activity_events", "route_activity_usage"}

// No activity tables were expected on this represented release shape.
// A missing core index is assessed separately; it does not establish
// loss of routing rows on a layout that had no routing tables.
func releasedBeforeActivity(s recoverySchema) bool {
	if !s["released_state_before_policy"] || !s["requests"] || !s["minute_aggregates"] || s[retentionScheduleTable] ||
		s["index:route_activity_start"] || s["index:route_activity_live"] || s["index:route_activity_usage_sequence"] {
		return false
	}
	for _, table := range releasedActivityTables {
		if s[table] {
			return false
		}
	}
	return true
}

// v0.4.0–v0.5.9 wrote the same version-1 core without routing tables.
// v0.6.0 introduced the complete activity schema in place. Match that
// exact older whole layout, not an arbitrary partially missing schema.
func sharedActivityUpdateFor(s recoverySchema, pending bool) (sharedActivityUpdate, error) {
	if !s["store_state"] || !s["requests"] || !s["minute_aggregates"] ||
		!s["index:requests_requested_at_sequence"] || !s["index:minute_aggregates_minute"] {
		return sharedActivityCurrent, errRecoveryOfflineRequired
	}
	present := 0
	for _, name := range releasedActivityTables {
		if s[name] {
			present++
		}
	}
	start, live, sequence := s["index:route_activity_start"], s["index:route_activity_live"], s["index:route_activity_usage_sequence"]
	if releasedBeforeActivity(s) {
		return sharedActivityAddReleasedTables, nil
	}
	if present != len(releasedActivityTables) || !start || !live {
		return sharedActivityCurrent, errRecoveryOfflineRequired
	}
	if sequence {
		return sharedActivityCurrent, nil
	}
	if pending {
		return sharedActivityAddIndex, nil
	}
	return sharedActivityCurrent, errRecoveryOfflineRequired
}

// Only compatible additive SQL under the ordinary connection's BEGIN
// IMMEDIATE. Recheck the actual schema inside that transaction so an
// older participant cannot change the vetted layout between check/use.
// A same-file upgrade by a peer can complete or reduce the required work.
func applySharedActivityUpdate(db *sql.DB, planned sharedActivityUpdate) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	schema, original, err := readRecoveryLayout(tx)
	if err != nil {
		return err
	}
	update, err := sharedActivityUpdateFor(schema, original.Policy < recoveryPolicyVersion)
	if err != nil || update > planned {
		if err != nil {
			return err
		}
		return errRecoveryOfflineRequired
	}
	switch update {
	case sharedActivityAddReleasedTables:
		for _, ddl := range activitySchema {
			if _, err = tx.Exec(ddl); err != nil {
				return err
			}
		}
	case sharedActivityAddIndex:
		if _, err = tx.Exec(activityUsageSequenceDDL); err != nil {
			return err
		}
	case sharedActivityCurrent:
		return tx.Commit()
	}
	hadPolicy := schema["policy"]
	schema, installed, err := readRecoveryLayout(tx)
	if err != nil {
		return err
	}
	if next, err := sharedActivityUpdateFor(schema, installed.Policy < recoveryPolicyVersion); err != nil {
		return err
	} else if next != sharedActivityCurrent || schema["policy"] != hadPolicy || original.digest() != installed.digest() {
		return errRecoveryIdentity
	}
	return tx.Commit()
}
