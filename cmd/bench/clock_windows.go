package main

import (
	"syscall"
	"unsafe"
)

// Go's own monotonic clock on Windows advances in steps of roughly 0.5 ms (the
// system timer tick), which is as long as many of these queries. The
// performance counter has sub-microsecond resolution, so per-query timing uses
// it. This is plain kernel32, no extra dependency.
var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	procQPC  = kernel32.NewProc("QueryPerformanceCounter")
	procQPF  = kernel32.NewProc("QueryPerformanceFrequency")
	qpcFreq  int64
)

func init() {
	if r, _, _ := procQPF.Call(uintptr(unsafe.Pointer(&qpcFreq))); r == 0 || qpcFreq <= 0 {
		qpcFreq = 0
	}
}

const clockName = "QueryPerformanceCounter"

// nowNS returns a monotonic timestamp in nanoseconds.
func nowNS() int64 {
	if qpcFreq == 0 {
		return fallbackNS()
	}
	var c int64
	procQPC.Call(uintptr(unsafe.Pointer(&c)))
	// Split to avoid overflowing c*1e9.
	return (c/qpcFreq)*1e9 + (c%qpcFreq)*1e9/qpcFreq
}
