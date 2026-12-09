//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

var (
	probeTelemetryKernel32        = syscall.NewLazyDLL("kernel32.dll")
	probeTelemetryIphlpapi        = syscall.NewLazyDLL("iphlpapi.dll")
	probeTelemetryProcGetTcpTable = probeTelemetryIphlpapi.NewProc("GetTcpTable")
	probeTelemetryProcGetTcp6Table = probeTelemetryIphlpapi.NewProc("GetTcp6Table")
	probeTelemetryProcGetUdpTable  = probeTelemetryIphlpapi.NewProc("GetUdpTable")
	probeTelemetryProcGetUdp6Table = probeTelemetryIphlpapi.NewProc("GetUdp6Table")
	probeTelemetryProcGetPerfInfo  = probeTelemetryKernel32.NewProc("K32GetPerformanceInfo")
)

type probeWindowsPerformanceInformation struct {
	CB                uint32
	CommitTotal       uintptr
	CommitLimit       uintptr
	CommitPeak        uintptr
	PhysicalTotal     uintptr
	PhysicalAvailable uintptr
	SystemCache       uintptr
	KernelTotal       uintptr
	KernelPaged       uintptr
	KernelNonpaged    uintptr
	PageSize          uintptr
	HandleCount       uint32
	ProcessCount      uint32
	ThreadCount       uint32
}

func readWindowsIPTableCount(proc *syscall.LazyProc) (int, bool) {
	const (
		errSuccess            = 0
		errInsufficientBuffer = 122
		errNoData             = 232
		errNotFound           = 1168
	)
	if proc == nil || proc.Find() != nil {
		return 0, false
	}
	var size uint32
	ret, _, _ := proc.Call(0, uintptr(unsafe.Pointer(&size)), 0)
	if ret == errNoData || ret == errNotFound {
		return 0, true
	}
	if ret != errInsufficientBuffer && ret != errSuccess {
		return 0, false
	}
	for attempt := 0; attempt < 3; attempt++ {
		if size < 4 {
			size = 4
		}
		buf := make([]byte, size+1024)
		reqSize := uint32(len(buf))
		ret, _, _ = proc.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&reqSize)), 0)
		switch ret {
		case errSuccess:
			count := *(*uint32)(unsafe.Pointer(&buf[0]))
			return int(count), true
		case errNoData, errNotFound:
			return 0, true
		case errInsufficientBuffer:
			size = reqSize
		default:
			return 0, false
		}
	}
	return 0, false
}

func readConnectionCounts() (tcpCount int, tcpOK bool, udpCount int, udpOK bool) {
	if n, ok := readWindowsIPTableCount(probeTelemetryProcGetTcpTable); ok {
		tcpCount += n
		tcpOK = true
	}
	if n, ok := readWindowsIPTableCount(probeTelemetryProcGetTcp6Table); ok {
		tcpCount += n
		tcpOK = true
	}
	if n, ok := readWindowsIPTableCount(probeTelemetryProcGetUdpTable); ok {
		udpCount += n
		udpOK = true
	}
	if n, ok := readWindowsIPTableCount(probeTelemetryProcGetUdp6Table); ok {
		udpCount += n
		udpOK = true
	}
	return tcpCount, tcpOK, udpCount, udpOK
}

func readProcessCount() (int, bool) {
	if probeTelemetryProcGetPerfInfo.Find() != nil {
		return 0, false
	}
	var info probeWindowsPerformanceInformation
	size := uint32(unsafe.Sizeof(info))
	info.CB = size
	ret, _, _ := probeTelemetryProcGetPerfInfo.Call(uintptr(unsafe.Pointer(&info)), uintptr(size))
	if ret == 0 {
		return 0, false
	}
	return int(info.ProcessCount), true
}
