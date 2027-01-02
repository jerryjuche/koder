package store

import (
	"encoding/json"
	"testing"
)

func TestNullableJSONBindsTextNotBytes(t *testing.T) {
	raw := json.RawMessage(`{"headline":"Steady practice"}`)

	got := nullableJSON(raw)
	text, ok := got.(string)
	if !ok {
		t.Fatalf("nullableJSON returned %T, want string (SimpleProtocol encodes []byte as bytea)", got)
	}
	if text != string(raw) {
		t.Errorf("nullableJSON text = %q, want %q", text, string(raw))
	}
}

func TestNullableJSONEmptyIsNull(t *testing.T) {
	if got := nullableJSON(nil); got != nil {
		t.Errorf("nullableJSON(nil) = %#v, want nil", got)
	}
	if got := nullableJSON(json.RawMessage{}); got != nil {
		t.Errorf("nullableJSON(empty) = %#v, want nil", got)
	}
}
