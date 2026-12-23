package main

import (
	"net/http"
	"sync"
	"time"
)

// proxyTransport keeps enough idle connections for concurrent visitors of one
// app. Go's default of two reconnects for almost every request under load.
// Idle connections close before common app servers drop them (Node: 5 s), so a
// request that cannot be repeated does not land on a closing connection.
// relayd's edgeTransport has the same settings; change both.
var proxyTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.MaxIdleConns = 0
	t.MaxIdleConnsPerHost = 256
	t.IdleConnTimeout = 4 * time.Second
	t.DisableCompression = true
	return t
}()

var proxyAuthClient = &http.Client{Timeout: 5 * time.Second, Transport: proxyTransport}

type copyBufferPool struct{ sync.Pool }

func (p *copyBufferPool) Get() []byte {
	if b, ok := p.Pool.Get().(*[]byte); ok {
		return *b
	}
	return make([]byte, 32*1024)
}
func (p *copyBufferPool) Put(b []byte) { p.Pool.Put(&b) }

var proxyBuffers copyBufferPool
