package main

import (
	"bytes"
	"encoding/json"
	"io"
)

// Read an exact, single top-level object. encoding/json's struct decoding
// alone silently accepts duplicate keys and converts a null primitive field
// to its zero value. The caller specifies which members are authoritative.
func recoveryJSONMembers(raw []byte) (map[string]json.RawMessage, bool) {
	d := json.NewDecoder(bytes.NewReader(raw))
	if first, err := d.Token(); err != nil || first != json.Delim('{') {
		return nil, false
	}
	members := make(map[string]json.RawMessage)
	for d.More() {
		token, err := d.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, false
		}
		if _, duplicate := members[key]; duplicate {
			return nil, false
		}
		var value json.RawMessage
		if err = d.Decode(&value); err != nil {
			return nil, false
		}
		members[key] = value
	}
	if last, err := d.Token(); err != nil || last != json.Delim('}') {
		return nil, false
	}
	if d.Decode(new(any)) != io.EOF {
		return nil, false
	}
	return members, true
}

func nonNullRecoveryMember(raw json.RawMessage) bool {
	return len(raw) != 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func requiredRecoveryMembers(members map[string]json.RawMessage, names ...string) bool {
	for _, name := range names {
		if !nonNullRecoveryMember(members[name]) {
			return false
		}
	}
	return true
}
