package main

import (
	"io"
	"net"
	"sync/atomic"
	"time"
)

// Each proxy is a separate process. Keep counters outside immutable slot records.
var activeCursor, standbyCursor atomic.Uint64

func poolTarget(single string, pool []string, cursor *atomic.Uint64) string {
	if len(pool) == 0 {
		return single
	}
	return pool[(cursor.Add(1)-1)%uint64(len(pool))]
}

// Resolve the target at accept time. Existing streams keep their connection
// through a route change. Bound concurrent dials and preserve TCP half-closes.
func serveStationTCP(ln net.Listener, current func() *SlotRecord) error {
	defer ln.Close()
	slots := make(chan struct{}, 1024)
	for {
		c, err := ln.Accept()
		if err != nil {
			return err
		}
		select {
		case slots <- struct{}{}:
		default:
			c.Close()
			continue
		}
		rec := current()
		target := poolTarget(rec.ActiveUpstream, rec.ActiveUpstreams, &activeCursor)
		go func() {
			defer func() { <-slots }()
			defer c.Close()
			upstream, err := net.DialTimeout("tcp", target, 5*time.Second)
			if err != nil {
				return
			}
			defer upstream.Close()
			done := make(chan struct{})
			pump := func(dst, src net.Conn) {
				if _, err := io.Copy(dst, src); err != nil {
					src.Close()
					dst.Close()
					return
				}
				dst.(*net.TCPConn).CloseWrite()
			}
			go func() { pump(upstream, c); close(done) }()
			pump(c, upstream)
			<-done
		}()
	}
}
