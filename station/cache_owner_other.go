//go:build !linux

package main

import "os"

func copyOwnerAndMode(string, os.FileInfo) error { return nil }
