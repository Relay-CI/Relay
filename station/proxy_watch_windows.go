package main

import "time"

func proxyChangeWaiter(string) func() { return func() { time.Sleep(500 * time.Millisecond) } }
