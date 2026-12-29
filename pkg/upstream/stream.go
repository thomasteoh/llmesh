package upstream

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// LingerWait is how long a server may take to end a response whose answer is
// complete.
const LingerWait = 100 * time.Millisecond

// Linger reads what is left of a response whose answer is complete, so its
// connection can be used again, and cancels a request whose server does not
// end it soon. Without that a server or proxy leaving the response open would
// hold the job's slot.
func Linger(body io.Reader, cancel context.CancelFunc) {
	t := time.AfterFunc(LingerWait, cancel)
	defer t.Stop()
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
}

// HoldsJSON reports whether a response to a streaming request is a plain JSON
// body: an error, or the whole answer from a server that does not stream.
func HoldsJSON(r *bufio.Reader) bool {
	for {
		b, err := r.Peek(1)
		if err != nil {
			return false
		}
		switch b[0] {
		case ' ', '\t', '\r', '\n':
			r.Discard(1)
		default:
			return b[0] == '{'
		}
	}
}

// DecodeEvent reads one event's payload into v. ok is false for an event that
// holds no object, which some servers send to keep a connection open. An
// object that can't be read is an error, since output may be lost with it,
// unless only a field outside output has an unexpected type.
func DecodeEvent(server, payload string, v any, output string) (ok bool, err error) {
	if !strings.HasPrefix(strings.TrimSpace(payload), "{") {
		return false, nil
	}
	if err := json.Unmarshal([]byte(payload), v); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" && !strings.HasPrefix(te.Field, output) {
			return true, nil
		}
		return false, fmt.Errorf("%s sent an event that could not be read: %w", server, err)
	}
	return true, nil
}
