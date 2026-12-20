package main

import "time"

func rawRecoveryJSON(v any) ([]byte, bool) {
	switch b := v.(type) {
	case []byte:
		return b, true
	case string:
		return []byte(b), true
	}
	return nil, false
}

func decodeStoredUsage(sequence, stamp, payload any) (storedUsageRecord, bool) {
	var r storedUsageRecord
	seq, idOK := sequence.(int64)
	ns, timeOK := stamp.(int64)
	raw, ok := rawRecoveryJSON(payload)
	if !idOK || seq <= 0 || !timeOK || !ok || !decodeRecoveryRequest(raw, &r) {
		return r, false
	}
	return r, r.Sequence == uint64(seq) && r.RequestedAt.Equal(time.Unix(0, ns))
}
