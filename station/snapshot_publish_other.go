//go:build !linux

package main

import "os"

func publishNoReplace(src, dest string) error { return os.Rename(src, dest) }
