//go:build !linux && !android && !windows

package main

func readConnectionCounts() (tcpCount int, tcpOK bool, udpCount int, udpOK bool) {
	return 0, false, 0, false
}

func readProcessCount() (int, bool) {
	return 0, false
}
