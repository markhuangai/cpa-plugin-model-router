package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

var (
	legacyMetaBucket     = []byte("meta")
	legacyRequestsBucket = []byte("requests")
	legacyMinutesBucket  = []byte("minutes")
	legacySchemaKey      = []byte("schema_version")
	legacySequenceKey    = []byte("next_sequence")
	legacyLastPruneKey   = []byte("last_prune_day")
	legacyPricesKey      = []byte("prices")
	legacyPreferencesKey = []byte("preferences")
)

const legacyBoltMagic uint32 = 0xED0CDAED

type usageDatabaseKindValue string

const (
	usageDatabaseMissing     usageDatabaseKindValue = "missing"
	usageDatabaseSQLite      usageDatabaseKindValue = "sqlite"
	usageDatabaseLegacyBbolt usageDatabaseKindValue = "bbolt"
	usageDatabaseUnknown     usageDatabaseKindValue = "unknown"
)

type legacyMigrationMarker struct {
	Version       int    `json:"version"`
	SourceSHA256  string `json:"source_sha256"`
	SourceSize    int64  `json:"source_size"`
	Phase         string `json:"phase"`
	RequestCount  int    `json:"request_count"`
	MinuteCount   int    `json:"minute_count"`
	NextSequence  uint64 `json:"next_sequence"`
	RequestDigest string `json:"request_digest"`
	MinuteDigest  string `json:"minute_digest"`
	MetaDigest    string `json:"meta_digest"`
	observedFile  os.FileInfo
	observedBytes []byte
}

type minuteAggregate struct {
	Minute             time.Time `json:"minute"`
	Attribution        string    `json:"attribution"`
	RouterModel        string    `json:"router_model,omitempty"`
	ProviderModel      string    `json:"provider_model"`
	ProviderModelState string    `json:"provider_model_state,omitempty"`
	Provider           string    `json:"provider,omitempty"`
	Source             string    `json:"source,omitempty"`
	ServiceTier        string    `json:"service_tier,omitempty"`
	Result             string    `json:"result"`
	usageCounters
	LatencyTotal uint64 `json:"latency_total_ns"`
	TTFTTotal    uint64 `json:"ttft_total_ns"`
}

type legacyMigrationStats struct {
	requestCount  int
	minuteCount   int
	nextSequence  uint64
	requestDigest string
	minuteDigest  string
	metaDigest    string
}

func usageDatabaseKind(path string) (usageDatabaseKindValue, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return usageDatabaseMissing, nil
		}
		return usageDatabaseUnknown, err
	}
	defer file.Close()
	return usageKindOfOpenFile(file)
}

func usageKindOfOpenFile(file *os.File) (usageDatabaseKindValue, error) {
	info, err := file.Stat()
	if err != nil {
		return usageDatabaseUnknown, err
	}
	if info.Size() == 0 {
		return usageDatabaseUnknown, nil
	}
	header := make([]byte, 16)
	if _, err := io.ReadFull(file, header); err != nil {
		return usageDatabaseUnknown, nil
	}
	if string(header) == "SQLite format 3\x00" {
		return usageDatabaseSQLite, nil
	}
	magic := make([]byte, 4)
	if _, err := file.ReadAt(magic, 16); err == nil && binary.LittleEndian.Uint32(magic) == legacyBoltMagic {
		return usageDatabaseLegacyBbolt, nil
	}
	return usageDatabaseUnknown, nil
}

// Missing is reported only when the initial lstat saw no entry. A dangling
// symlink, alias, special file, or name that changes during open is not missing.
func openLegacyArtifact(path string) (*os.File, error) {
	before, err := regularRecoveryFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// On Unix even closing a raw descriptor for an alias to a live SQLite
	// database releases this process's POSIX locks; inspect metadata first.
	if runtime.GOOS != "windows" {
		if err := confirmedRecoveryLinks(path); err != nil {
			return nil, err
		}
	}
	f, err := openLegacyReadOnly(path)
	if err != nil {
		return nil, err
	}
	opened, err := f.Stat()
	if err == nil && (!opened.Mode().IsRegular() || !os.SameFile(before, opened)) {
		err = errRecoveryIdentity
	}
	if err == nil {
		err = sameLegacyFile(path, opened)
	}
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return f, nil
}

func sameLegacyFile(path string, expected os.FileInfo) error {
	current, err := requireRecoveryLinks(path)
	if err != nil || !os.SameFile(current, expected) {
		return errors.Join(errRecoveryIdentity, err)
	}
	return nil
}

func legacyArtifactKind(path string) (usageDatabaseKindValue, error) {
	f, err := openLegacyArtifact(path)
	if err != nil {
		return usageDatabaseUnknown, err
	}
	if f == nil {
		return usageDatabaseMissing, nil
	}
	defer f.Close()
	return usageKindOfOpenFile(f)
}

func migrateLegacyBbolt(path string) error {
	markerPath := path + ".migration-v1.json"
	temporaryPath := path + ".sqlite-v1.migrating"
	backupPath := path + ".bbolt-v1.bak"
	// Neither bbolt nor the closed DELETE-mode migration stage can own a
	// live SQLite sidecar set. Check before interpreting the legacy marker:
	// a resume with a missing primary must not install a different main
	// beside a stranded WAL/SHM, or clean up its unknown journal.
	for _, base := range []string{path, temporaryPath} {
		for _, suffix := range []string{"-wal", "-shm", "-journal"} {
			if err := absentRecoveryFile(base + suffix); err != nil {
				return err
			}
		}
	}
	marker, err := readMigrationMarker(markerPath)
	if err != nil {
		return err
	}
	if err := absentRecoveryFile(markerPath + ".tmp"); err != nil {
		return fmt.Errorf("unowned legacy migration marker temporary file: %w", err)
	}
	if marker != nil {
		return recoverLegacyMigration(path, temporaryPath, backupPath, markerPath, *marker)
	}
	kind, err := legacyArtifactKind(path)
	if err != nil {
		return err
	}
	if kind != usageDatabaseLegacyBbolt {
		return fmt.Errorf("legacy migration expected bbolt source, got %s", kind)
	}
	for _, name := range []string{backupPath, temporaryPath} {
		if err := absentRecoveryFile(name); err != nil {
			return fmt.Errorf("existing legacy migration artifact %q: %w", name, err)
		}
	}
	marker = &legacyMigrationMarker{Version: 1, Phase: "copying"}
	if err := setMigrationSourceFingerprint(path, marker); err != nil {
		return err
	}
	if err := marker.save(markerPath); err != nil {
		return err
	}
	stats, err := importLegacyBbolt(path, temporaryPath)
	if err != nil {
		return err
	}
	if err := verifyMigrationSourceFingerprint(path, *marker); err != nil {
		return err
	}
	marker.applyStats(stats)
	marker.Phase = "ready"
	if err := marker.save(markerPath); err != nil {
		return err
	}
	return finishLegacyMigration(path, temporaryPath, backupPath, markerPath, *marker, true)
}

func recoverLegacyMigration(path, temporaryPath, backupPath, markerPath string, marker legacyMigrationMarker) error {
	sourceKind, err := legacyArtifactKind(path)
	if err != nil {
		return err
	}
	backupKind, err := legacyArtifactKind(backupPath)
	if err != nil {
		return err
	}
	temporaryKind, err := legacyArtifactKind(temporaryPath)
	if err != nil {
		return err
	}
	if (marker.Phase == "ready" || marker.Phase == "backed_up" || marker.Phase == "installed") && sourceKind == usageDatabaseSQLite && backupKind == usageDatabaseLegacyBbolt && temporaryKind == usageDatabaseMissing {
		if err := verifyMigrationSourceFingerprint(backupPath, marker); err != nil {
			return err
		}
		if err := validateSQLiteMigration(path, marker); err != nil {
			return err
		}
		return marker.remove(markerPath)
	}
	if (marker.Phase == "ready" || marker.Phase == "backed_up") && backupKind == usageDatabaseLegacyBbolt && sourceKind == usageDatabaseMissing && temporaryKind == usageDatabaseSQLite {
		return finishLegacyMigration(path, temporaryPath, backupPath, markerPath, marker, false)
	}
	if sourceKind == usageDatabaseLegacyBbolt && backupKind == usageDatabaseMissing {
		if err := verifyMigrationSourceFingerprint(path, marker); err != nil {
			return err
		}
		switch {
		case marker.Phase == "copying" && temporaryKind == usageDatabaseMissing:
			stats, err := importLegacyBbolt(path, temporaryPath)
			if err != nil {
				return err
			}
			if err := verifyMigrationSourceFingerprint(path, marker); err != nil {
				return err
			}
			marker.applyStats(stats)
			marker.Phase = "ready"
			if err := marker.save(markerPath); err != nil {
				return err
			}
		case marker.Phase == "ready" && temporaryKind == usageDatabaseSQLite:
		default:
			// The v1 copying marker has no stage identity or committed
			// digests. A leftover is not ours to truncate, unlink or install.
			return fmt.Errorf("unverified legacy migration stage in phase %q: %w", marker.Phase, errRecoveryIdentity)
		}
		return finishLegacyMigration(path, temporaryPath, backupPath, markerPath, marker, true)
	}
	return fmt.Errorf("migration recovery found ambiguous files: source=%s temporary=%s backup=%s", sourceKind, temporaryKind, backupKind)
}

func finishLegacyMigration(path, temporaryPath, backupPath, markerPath string, marker legacyMigrationMarker, retainSource bool) error {
	source := backupPath
	if retainSource {
		source = path
	}
	legacy, err := requireRecoveryLinks(source)
	if err != nil {
		return err
	}
	if err := verifyMigrationSourceFingerprint(source, marker); err != nil {
		return err
	}
	stage, err := requireRecoveryLinks(temporaryPath)
	if err != nil {
		return err
	}
	if err := validateSQLiteMigration(temporaryPath, marker); err != nil {
		return err
	}
	if retainSource {
		if err := marker.move(markerPath, path, backupPath, legacy); err != nil {
			return fmt.Errorf("retain legacy bbolt backup: %w", err)
		}
		if err := os.Chmod(backupPath, 0o600); err != nil {
			return fmt.Errorf("restrict legacy bbolt backup permissions: %w", err)
		}
		if err := syncParentDirectory(backupPath); err != nil {
			return err
		}
		marker.Phase = "backed_up"
		if err := marker.save(markerPath); err != nil {
			return err
		}
	}
	if err := marker.move(markerPath, temporaryPath, path, stage); err != nil {
		return fmt.Errorf("install migrated SQLite database: %w", err)
	}
	if err := syncParentDirectory(path); err != nil {
		return err
	}
	marker.Phase = "installed"
	if err := marker.save(markerPath); err != nil {
		return err
	}
	if err := validateSQLiteMigration(path, marker); err != nil {
		return err
	}
	return marker.remove(markerPath)
}

// The native store gate serializes v1 renames. Do not treat an unexpected
// destination or a changed journal as permission to switch either database.
func (m *legacyMigrationMarker) move(markerPath, from, to string, verified os.FileInfo) error {
	if err := m.check(markerPath); err != nil {
		return err
	}
	if err := sameLegacyFile(from, verified); err != nil {
		return err
	}
	// The destination check must be part of the rename itself: even a
	// single earlier lstat cannot authorize replacing a later arrival.
	if err := renameLegacyNoReplace(from, to); err != nil {
		if errors.Is(err, os.ErrExist) {
			err = errors.Join(errRecoveryIdentity, err)
		}
		return &os.LinkError{Op: "rename without replacement", Old: from, New: to, Err: err}
	}
	return nil
}

func importLegacyBbolt(sourcePath, temporaryPath string) (_ legacyMigrationStats, retErr error) {
	source, err := bolt.Open(sourcePath, 0o600, &bolt.Options{Timeout: 2 * time.Second, ReadOnly: true})
	if err != nil {
		return legacyMigrationStats{}, fmt.Errorf("open legacy bbolt source (it must be unloaded before migration): %w", err)
	}
	defer source.Close()
	// SQLite's default open can reuse an existing file. Reserve a new,
	// single-link stage without ever opening an old file for write.
	staging, err := os.OpenFile(temporaryPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return legacyMigrationStats{}, err
	}
	identity, err := staging.Stat()
	if err = errors.Join(err, staging.Close()); err != nil {
		return legacyMigrationStats{}, err
	}
	if err = sameLegacyFile(temporaryPath, identity); err != nil {
		return legacyMigrationStats{}, err
	}
	destination, err := openSQLiteDatabase(temporaryPath, "DELETE")
	if err != nil {
		return legacyMigrationStats{}, err
	}
	defer func() { retErr = errors.Join(retErr, destination.Close()) }()
	transaction, err := destination.Begin()
	if err != nil {
		return legacyMigrationStats{}, err
	}
	// Only the v0.3 converter must reproduce the original minute bucket for its parity check.
	if _, err := transaction.Exec(`CREATE TABLE minute_aggregates (key BLOB PRIMARY KEY, minute_ns INTEGER NOT NULL, payload BLOB NOT NULL);
		CREATE INDEX minute_aggregates_minute ON minute_aggregates(minute_ns)`); err != nil {
		return legacyMigrationStats{}, errors.Join(err, transaction.Rollback())
	}
	stats, err := copyLegacyBuckets(transaction, source)
	if err != nil {
		_ = transaction.Rollback()
		return legacyMigrationStats{}, err
	}
	if err := transaction.Commit(); err != nil {
		return legacyMigrationStats{}, err
	}
	if err := sameLegacyFile(temporaryPath, identity); err != nil {
		return legacyMigrationStats{}, err
	}
	if err := syncFile(temporaryPath); err != nil {
		return legacyMigrationStats{}, err
	}
	return stats, nil
}

func copyLegacyBuckets(transaction *sql.Tx, source *bolt.DB) (legacyMigrationStats, error) {
	stats := legacyMigrationStats{}
	requestHash := sha256.New()
	minuteHash := sha256.New()
	metaHash := sha256.New()
	err := source.View(func(readTx *bolt.Tx) error {
		meta := readTx.Bucket(legacyMetaBucket)
		requests := readTx.Bucket(legacyRequestsBucket)
		minutes := readTx.Bucket(legacyMinutesBucket)
		if meta == nil || requests == nil || minutes == nil {
			return errors.New("legacy bbolt database is missing required buckets")
		}
		rawSchema := meta.Get(legacySchemaKey)
		if len(rawSchema) < 4 || binary.BigEndian.Uint32(rawSchema[len(rawSchema)-4:]) != usageSchemaVersion {
			return fmt.Errorf("legacy usage schema is unsupported")
		}
		stats.nextSequence = legacyDecodeUint64(meta.Get(legacySequenceKey))
		if stats.nextSequence > uint64(^uint64(0)>>1) {
			return errors.New("legacy usage sequence exceeds SQLite integer range")
		}
		maxRequestSequence := uint64(0)
		for _, key := range [][]byte{legacySequenceKey, legacyLastPruneKey, legacyPricesKey, legacyPreferencesKey} {
			writeDigestPair(metaHash, key, meta.Get(key))
		}
		if raw := meta.Get(legacyPricesKey); len(raw) > 0 && !json.Valid(raw) {
			return errors.New("legacy prices metadata is invalid JSON")
		}
		if raw := meta.Get(legacyPreferencesKey); len(raw) > 0 && !json.Valid(raw) {
			return errors.New("legacy preferences metadata is invalid JSON")
		}
		if _, err := transaction.Exec(`UPDATE store_state SET next_sequence = ?, last_prune_day = ?, prices_json = ?, preferences_json = ? WHERE id = 1`, int64(stats.nextSequence), string(meta.Get(legacyLastPruneKey)), meta.Get(legacyPricesKey), meta.Get(legacyPreferencesKey)); err != nil {
			return err
		}
		cursor := requests.Cursor()
		for key, value := cursor.First(); key != nil; key, value = cursor.Next() {
			if len(key) != 16 {
				return fmt.Errorf("legacy request key has length %d, want 16", len(key))
			}
			sequence := binary.BigEndian.Uint64(key[8:])
			if sequence == 0 || sequence > uint64(^uint64(0)>>1) {
				return errors.New("legacy request sequence is outside SQLite range")
			}
			if sequence > maxRequestSequence {
				maxRequestSequence = sequence
			}
			var record storedUsageRecord
			if err := json.Unmarshal(value, &record); err != nil {
				return fmt.Errorf("decode legacy usage record: %w", err)
			}
			if record.Sequence != sequence || record.RequestedAt.UTC().UnixNano() != int64(binary.BigEndian.Uint64(key[:8])) {
				return errors.New("legacy request key and payload disagree")
			}
			if _, err := transaction.Exec(`INSERT INTO requests(sequence, requested_at_ns, payload) VALUES (?, ?, ?)`, int64(sequence), record.RequestedAt.UTC().UnixNano(), value); err != nil {
				return err
			}
			writeDigestPair(requestHash, key, value)
			stats.requestCount++
		}
		if stats.nextSequence < maxRequestSequence {
			return fmt.Errorf("legacy next sequence %d is behind request sequence %d", stats.nextSequence, maxRequestSequence)
		}
		cursor = minutes.Cursor()
		for key, value := cursor.First(); key != nil; key, value = cursor.Next() {
			if len(key) < 8 {
				return errors.New("legacy minute aggregate key is too short")
			}
			var aggregate minuteAggregate
			if err := json.Unmarshal(value, &aggregate); err != nil {
				return fmt.Errorf("decode legacy minute aggregate: %w", err)
			}
			if aggregate.Minute.UTC().UnixNano() != int64(binary.BigEndian.Uint64(key[:8])) {
				return errors.New("legacy minute key and payload disagree")
			}
			if _, err := transaction.Exec(`INSERT INTO minute_aggregates(key, minute_ns, payload) VALUES (?, ?, ?)`, key, aggregate.Minute.UTC().UnixNano(), value); err != nil {
				return err
			}
			writeDigestPair(minuteHash, key, value)
			stats.minuteCount++
		}
		return nil
	})
	if err != nil {
		return legacyMigrationStats{}, err
	}
	stats.requestDigest = hex.EncodeToString(requestHash.Sum(nil))
	stats.minuteDigest = hex.EncodeToString(minuteHash.Sum(nil))
	stats.metaDigest = hex.EncodeToString(metaHash.Sum(nil))
	return stats, nil
}

func validateSQLiteMigration(path string, marker legacyMigrationMarker) error {
	if err := confirmedRecoveryLinks(path); err != nil {
		return err
	}
	if marker.NextSequence > uint64(^uint64(0)>>1) {
		return errors.New("migration marker sequence exceeds SQLite integer range")
	}
	database, err := sql.Open("sqlite3", sqliteReadOnlyDSN(path))
	if err != nil {
		return err
	}
	defer database.Close()
	var quickCheck string
	if err := database.QueryRow(`PRAGMA quick_check`).Scan(&quickCheck); err != nil {
		return fmt.Errorf("SQLite quick_check: %w", err)
	}
	if !strings.EqualFold(quickCheck, "ok") {
		return fmt.Errorf("SQLite quick_check returned %q", quickCheck)
	}
	var requestCount, minuteCount int
	if err := database.QueryRow(`SELECT COUNT(*) FROM requests`).Scan(&requestCount); err != nil {
		return err
	}
	if err := database.QueryRow(`SELECT COUNT(*) FROM minute_aggregates`).Scan(&minuteCount); err != nil {
		return err
	}
	if requestCount != marker.RequestCount || minuteCount != marker.MinuteCount {
		return fmt.Errorf("migrated row counts are requests=%d/minutes=%d, want %d/%d", requestCount, minuteCount, marker.RequestCount, marker.MinuteCount)
	}
	var sequence int64
	if err := database.QueryRow(`SELECT next_sequence FROM store_state WHERE id = 1`).Scan(&sequence); err != nil {
		return err
	}
	if sequence != int64(marker.NextSequence) {
		return fmt.Errorf("migrated next sequence is %d, want %d", sequence, marker.NextSequence)
	}
	requestDigest, err := sqliteBucketDigest(database, `SELECT requested_at_ns, sequence, payload FROM requests ORDER BY requested_at_ns, sequence`, true)
	if err != nil {
		return err
	}
	minuteDigest, err := sqliteBucketDigest(database, `SELECT key, minute_ns, payload FROM minute_aggregates ORDER BY key`, false)
	if err != nil {
		return err
	}
	metaDigest, err := sqliteMetaDigest(database)
	if err != nil {
		return err
	}
	if requestDigest != marker.RequestDigest || minuteDigest != marker.MinuteDigest || metaDigest != marker.MetaDigest {
		return errors.New("migrated SQLite content digest does not match the legacy source")
	}
	return nil
}

func sqliteReadOnlyDSN(path string) string {
	fileURL := sqliteFileURL(path)
	query := url.Values{}
	query.Set("mode", "ro")
	query.Set("_busy_timeout", fmt.Sprintf("%d", sqliteBusyTimeoutMS))
	fileURL.RawQuery = query.Encode()
	return fileURL.String()
}

func sqliteBucketDigest(database *sql.DB, query string, requests bool) (string, error) {
	hash := sha256.New()
	rows, err := database.Query(query)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	for rows.Next() {
		if requests {
			var timestamp, sequence int64
			var value []byte
			if err := rows.Scan(&timestamp, &sequence, &value); err != nil {
				return "", err
			}
			key := make([]byte, 16)
			binary.BigEndian.PutUint64(key[:8], uint64(timestamp))
			binary.BigEndian.PutUint64(key[8:], uint64(sequence))
			writeDigestPair(hash, key, value)
		} else {
			var key []byte
			var minute int64
			var value []byte
			if err := rows.Scan(&key, &minute, &value); err != nil {
				return "", err
			}
			writeDigestPair(hash, key, value)
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func sqliteMetaDigest(database *sql.DB) (string, error) {
	var sequence int64
	var lastPrune sql.NullString
	var prices, preferences []byte
	if err := database.QueryRow(`SELECT next_sequence, last_prune_day, prices_json, preferences_json FROM store_state WHERE id = 1`).Scan(&sequence, &lastPrune, &prices, &preferences); err != nil {
		return "", err
	}
	hash := sha256.New()
	sequenceBytes := make([]byte, 8)
	binary.BigEndian.PutUint64(sequenceBytes, uint64(sequence))
	writeDigestPair(hash, legacySequenceKey, sequenceBytes)
	lastPruneBytes := []byte(nil)
	if lastPrune.Valid {
		lastPruneBytes = []byte(lastPrune.String)
	}
	writeDigestPair(hash, legacyLastPruneKey, lastPruneBytes)
	writeDigestPair(hash, legacyPricesKey, prices)
	writeDigestPair(hash, legacyPreferencesKey, preferences)
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func writeDigestPair(hash interface{ Write([]byte) (int, error) }, key, value []byte) {
	length := make([]byte, 8)
	binary.BigEndian.PutUint64(length, uint64(len(key)))
	_, _ = hash.Write(length)
	_, _ = hash.Write(key)
	binary.BigEndian.PutUint64(length, uint64(len(value)))
	_, _ = hash.Write(length)
	_, _ = hash.Write(value)
}

func setMigrationSourceFingerprint(path string, marker *legacyMigrationMarker) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	hash, err := sha256File(path)
	if err != nil {
		return err
	}
	marker.SourceSize = info.Size()
	marker.SourceSHA256 = hash
	return nil
}

func verifyMigrationSourceFingerprint(path string, marker legacyMigrationMarker) error {
	if marker.SourceSize < 0 || marker.SourceSHA256 == "" {
		return errors.New("migration marker is missing the legacy source fingerprint")
	}
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("stat migration source: %w", err)
	}
	if info.Size() != marker.SourceSize {
		return fmt.Errorf("migration source size changed from %d to %d bytes", marker.SourceSize, info.Size())
	}
	hash, err := sha256File(path)
	if err != nil {
		return fmt.Errorf("hash migration source: %w", err)
	}
	if hash != marker.SourceSHA256 {
		return errors.New("migration source digest changed while migration was in progress")
	}
	return nil
}

func sha256File(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (marker *legacyMigrationMarker) applyStats(stats legacyMigrationStats) {
	marker.RequestCount = stats.requestCount
	marker.MinuteCount = stats.minuteCount
	marker.NextSequence = stats.nextSequence
	marker.RequestDigest = stats.requestDigest
	marker.MinuteDigest = stats.minuteDigest
	marker.MetaDigest = stats.metaDigest
}

const legacyMarkerLimit = 4096

func readMigrationMarker(path string) (*legacyMigrationMarker, error) {
	f, err := openLegacyArtifact(path)
	if f == nil || err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > legacyMarkerLimit {
		return nil, errRecoveryIdentity
	}
	raw, err := io.ReadAll(io.LimitReader(f, legacyMarkerLimit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != info.Size() || len(raw) > legacyMarkerLimit {
		return nil, errRecoveryIdentity
	}
	if err := sameLegacyFile(path, info); err != nil {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	var m legacyMigrationMarker
	if err := d.Decode(&m); err != nil {
		return nil, fmt.Errorf("decode legacy migration marker: %w", err)
	}
	if err := d.Decode(new(any)); err != io.EOF || m.Version != 1 || m.SourceSize <= 0 || !validMigrationSHA(m.SourceSHA256) {
		return nil, errRecoveryIdentity
	}
	switch m.Phase {
	case "copying":
		if m.RequestCount != 0 || m.MinuteCount != 0 || m.NextSequence != 0 || m.RequestDigest != "" || m.MinuteDigest != "" || m.MetaDigest != "" {
			return nil, errRecoveryIdentity
		}
	case "ready", "backed_up", "installed":
		if m.RequestCount < 0 || m.MinuteCount < 0 || !validMigrationSHA(m.RequestDigest) || !validMigrationSHA(m.MinuteDigest) || !validMigrationSHA(m.MetaDigest) {
			return nil, errRecoveryIdentity
		}
	default:
		return nil, errRecoveryIdentity
	}
	m.observedFile, m.observedBytes = info, raw
	return &m, nil
}

// v1 has no operation ID. Authorization to replace/remove a journal is
// the exact last observed inode AND bytes, not just equivalent decoded JSON.
func (m *legacyMigrationMarker) check(path string) error {
	if m.observedFile == nil {
		return absentRecoveryFile(path)
	}
	actual, err := readMigrationMarker(path)
	if err != nil {
		return err
	}
	if actual == nil || !os.SameFile(actual.observedFile, m.observedFile) || !bytes.Equal(actual.observedBytes, m.observedBytes) {
		return errRecoveryIdentity
	}
	return nil
}

func (m *legacyMigrationMarker) remove(path string) error {
	if m.observedFile == nil {
		return errRecoveryIdentity
	}
	if err := m.check(path); err != nil {
		return err
	}
	return removeSynced(path)
}

func (m *legacyMigrationMarker) save(path string) error {
	if err := m.check(path); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	identity, err := f.Stat()
	if err == nil {
		err = sameLegacyFile(tmp, identity)
	}
	if err == nil {
		_, err = f.Write(raw)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	next := legacyMigrationMarker{observedFile: identity, observedBytes: raw}
	if err = next.check(tmp); err != nil {
		return err
	}
	if err = m.check(path); err != nil {
		return err
	}
	if m.observedFile == nil {
		// Publish only into a missing name; never replace a competing marker.
		if err = os.Link(tmp, path); err != nil {
			return err
		}
		linked, e := requireRecoveryLinks(tmp, path)
		if e != nil || !os.SameFile(linked, identity) {
			return errors.Join(errRecoveryIdentity, e)
		}
		if err = os.Remove(tmp); err != nil {
			return err
		}
	} else if err = os.Rename(tmp, path); err != nil {
		return err
	}
	m.observedFile, m.observedBytes = identity, raw
	return syncParentDirectory(path)
}

func syncFile(path string) error {
	// Windows FlushFileBuffers requires a writable file handle.
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = file.Sync()
	closeErr := file.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func syncParentDirectory(path string) error {
	directory, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	err = directory.Sync()
	closeErr := directory.Close()
	if runtime.GOOS == "windows" && err != nil {
		return closeErr
	}
	if err != nil {
		return err
	}
	return closeErr
}

func legacyDecodeUint64(raw []byte) uint64 {
	if len(raw) < 8 {
		return 0
	}
	return binary.BigEndian.Uint64(raw[len(raw)-8:])
}
func validMigrationSHA(s string) bool {
	if len(s) != 64 || s != strings.ToLower(s) {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}
