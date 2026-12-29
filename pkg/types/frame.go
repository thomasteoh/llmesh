package types

import (
	"bytes"
	"encoding/json"
)

// MaxFrame is the largest message either end of a worker's connection reads.
// A larger one ends the connection, and with it every job on it, so neither
// end may send one.
const MaxFrame = 16 << 20

// Frame encodes a message for the worker connection. Unlike json.Marshal it
// leaves <, > and & alone: escaping them makes each six bytes, enough to push
// a request full of markup over MaxFrame.
func Frame(msg any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(msg); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(b.Bytes(), []byte("\n")), nil
}

// NoToolCalls reports whether a tool_calls value holds no call: absent, null
// or an empty list.
func NoToolCalls(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null" || len(bytes.Trim(raw, "[] \t\r\n")) == 0
}
