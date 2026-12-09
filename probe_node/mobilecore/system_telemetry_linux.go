//go:build linux || android

package mobilecore

import (
	"os"

	"golang.org/x/sys/unix"
)

func readConnectionCounts() (tcpCount int, tcpOK bool, udpCount int, udpOK bool) {
	for _, path := range []string{"/proc/net/sockstat", "/proc/net/sockstat6"} {
		file, err := os.Open(path)
		if err != nil {
			continue
		}
		t, tOK, u, uOK := parseProcNetSockstat(file)
		_ = file.Close()
		if tOK {
			tcpCount += t
			tcpOK = true
		}
		if uOK {
			udpCount += u
			udpOK = true
		}
	}

	if !tcpOK {
		for _, path := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
			if n, ok := countProcNetTableFile(path); ok {
				tcpCount += n
				tcpOK = true
			}
		}
	}
	if !udpOK {
		for _, path := range []string{"/proc/net/udp", "/proc/net/udp6"} {
			if n, ok := countProcNetTableFile(path); ok {
				udpCount += n
				udpOK = true
			}
		}
	}
	return tcpCount, tcpOK, udpCount, udpOK
}

func countProcNetTableFile(path string) (int, bool) {
	file, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer file.Close()
	return countProcNetTableLines(file)
}

func readProcessCount() (int, bool) {
	dir, err := os.Open("/proc")
	if err == nil {
		names, readErr := dir.Readdirnames(-1)
		_ = dir.Close()
		if readErr == nil {
			if count := countNumericDirNames(names); count > 0 {
				return count, true
			}
		}
	}

	var info unix.Sysinfo_t
	if err := unix.Sysinfo(&info); err == nil && info.Procs > 0 {
		return int(info.Procs), true
	}
	return 0, false
}
