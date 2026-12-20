package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"math"
	"time"
)

// Compare full row identities and contents independently of scan order.
type recoveryDigest struct {
	Count uint64
	Sum   [32]byte
}

func recoveryRowHash(vals []any) ([]byte, error) {
	h := sha256.New()
	for _, v := range vals {
		switch x := v.(type) {
		case int64:
			var n [8]byte
			binary.BigEndian.PutUint64(n[:], uint64(x))
			writeDigestPair(h, []byte("int"), n[:])
		case float64:
			var n [8]byte
			binary.BigEndian.PutUint64(n[:], math.Float64bits(x))
			writeDigestPair(h, []byte("float"), n[:])
		case bool:
			if x {
				writeDigestPair(h, []byte("bool"), []byte{1})
			} else {
				writeDigestPair(h, []byte("bool"), []byte{0})
			}
		case time.Time:
			writeDigestPair(h, []byte("time"), []byte(x.Format(time.RFC3339Nano)))
		case string:
			writeDigestPair(h, []byte("text"), []byte(x))
		case []byte:
			writeDigestPair(h, []byte("blob"), x)
		case nil:
			writeDigestPair(h, []byte("null"), nil)
		default:
			return nil, invalidRecoveryState("unknown SQLite storage class")
		}
	}
	return h.Sum(nil), nil
}
func (d *recoveryDigest) add(vals []any) error {
	hash, err := recoveryRowHash(vals)
	if err != nil {
		return err
	}
	carry := 0
	for i := len(hash) - 1; i >= 0; i-- {
		n := int(d.Sum[i]) + int(hash[i]) + carry
		d.Sum[i] = byte(n)
		carry = n >> 8
	}
	d.Count++
	return nil
}

func aggregateIdentity(a minuteAggregate) []byte {
	fields := []string{a.Attribution, a.RouterModel, a.ProviderModel, a.Provider, a.Source, a.ServiceTier, a.Result}
	if a.ProviderModelState != "" {
		fields = append(fields, a.ProviderModelState)
	}
	raw, _ := json.Marshal(fields)
	return append(timestampPrefix(a.Minute), raw...)
}
func rawRecoveryJSON(v any) ([]byte, bool) {
	switch b := v.(type) {
	case []byte:
		return b, true
	case string:
		return []byte(b), true
	}
	return nil, false
}

func validActivity(v []any) bool {
	id, i := v[0].(string)
	owner, o := v[1].(string)
	start, s := v[2].(int64)
	// Activity timestamps are wall times and can cross a backward clock adjustment.
	finish, f := v[3].(int64)
	_, r := v[4].(string)
	stream, b := v[5].(int64)
	_, oc := v[6].(string)
	if !i || id == "" || !o || owner == "" || !s || start <= 0 || v[3] != nil && (!f || finish <= 0) || !r || !b || stream != 0 && stream != 1 || !oc {
		return false
	}
	return true
}

func validActivityEvent(v []any) bool {
	id, i := v[0].(string)
	ordinal, o := v[1].(int64)
	raw, ok := rawRecoveryJSON(v[2])
	var event activityEvent
	if !i || id == "" || !o || ordinal <= 0 || !ok || !recoveryObject(raw) || json.Unmarshal(raw, &event) != nil || event.Time.IsZero() || event.Event == "" {
		return false
	}
	return true
}

func validActivityLink(v []any) bool {
	id, i := v[0].(string)
	attempt, a := v[1].(int64)
	seq, s := v[2].(int64)
	if !i || id == "" || !a || attempt <= 0 || !s || seq <= 0 {
		return false
	}
	return true
}

func historyRequest(v []any, high int64) (storedUsageRecord, bool) {
	var r storedUsageRecord
	seq, idOK := v[0].(int64)
	stamp, timeOK := v[1].(int64)
	raw, ok := rawRecoveryJSON(v[2])
	if !idOK || seq <= 0 || seq > high || !timeOK || stamp <= 0 || !ok {
		return r, false
	}
	decoded := decodeRecoveryRequest(raw, &r, false)
	return r, decoded && r.Sequence == uint64(seq) && r.RequestedAt.Equal(time.Unix(0, stamp))
}
