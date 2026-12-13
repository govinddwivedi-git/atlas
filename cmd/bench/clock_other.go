//go:build !windows

package main

const clockName = "time.Now (monotonic)"

func nowNS() int64 { return fallbackNS() }
