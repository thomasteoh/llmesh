package ws

import (
	"reflect"
	"unsafe"

	"llmesh/client/internal/health"
	"llmesh/pkg/wsclient"
)

// breaker digs the breaker out of the wired-up worker.
func (c *Conn) breaker() *health.Breaker {
	f := reflect.ValueOf(c.inner).Elem().FieldByName("models")
	mp := *(*wsclient.ModelProvider)(unsafe.Pointer(f.UnsafeAddr()))
	return mp.(*clientModelProvider).breaker
}
