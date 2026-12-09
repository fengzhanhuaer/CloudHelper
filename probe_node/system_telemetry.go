package main

import (
	"bufio"
	"io"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

const networkRateMinSampleIntervalSec = 0.25

type networkRateSampler struct {
	mu        sync.Mutex
	hasPrev   bool
	prevTime  time.Time
	prevRX    uint64
	prevTX    uint64
	hasRate   bool
	lastRXBps uint64
	lastTXBps uint64
}

var defaultNetworkRateSampler = &networkRateSampler{}

func (s *networkRateSampler) sample(rxBytes, txBytes uint64, available bool, now time.Time) (rxBps, txBps uint64, ok bool) {
	if s == nil {
		return 0, 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if !available {
		s.hasPrev = false
		s.hasRate = false
		return 0, 0, false
	}
	if !s.hasPrev {
		s.prevTime = now
		s.prevRX = rxBytes
		s.prevTX = txBytes
		s.hasPrev = true
		return 0, 0, false
	}

	elapsed := now.Sub(s.prevTime).Seconds()
	if elapsed < networkRateMinSampleIntervalSec {
		if s.hasRate {
			return s.lastRXBps, s.lastTXBps, true
		}
		return 0, 0, false
	}

	if rxBytes < s.prevRX || txBytes < s.prevTX {
		s.prevTime = now
		s.prevRX = rxBytes
		s.prevTX = txBytes
		s.hasRate = false
		return 0, 0, false
	}

	rxBps = uint64(math.Round(float64(rxBytes-s.prevRX) / elapsed))
	txBps = uint64(math.Round(float64(txBytes-s.prevTX) / elapsed))
	s.prevTime = now
	s.prevRX = rxBytes
	s.prevTX = txBytes
	s.lastRXBps = rxBps
	s.lastTXBps = txBps
	s.hasRate = true
	return rxBps, txBps, true
}

func (s *networkRateSampler) prime() {
	if s == nil {
		return
	}
	rx, tx, ok := readNetworkTrafficCounters()
	if !ok {
		return
	}
	_, _, _ = s.sample(rx, tx, true, time.Now())
}

func intPtr(value int) *int {
	v := value
	return &v
}

// parseProcNetSockstat extracts protocol "inuse" counts from Linux
// /proc/net/sockstat or /proc/net/sockstat6 content.
func parseProcNetSockstat(reader io.Reader) (tcpCount int, tcpOK bool, udpCount int, udpOK bool) {
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		prefix, rest, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		proto := strings.TrimSpace(prefix)
		if proto != "TCP" && proto != "TCP6" && proto != "UDP" && proto != "UDP6" {
			continue
		}
		fields := strings.Fields(rest)
		for i := 0; i+1 < len(fields); i += 2 {
			if fields[i] != "inuse" {
				continue
			}
			val, err := strconv.Atoi(fields[i+1])
			if err != nil || val < 0 {
				break
			}
			switch proto {
			case "TCP", "TCP6":
				tcpCount += val
				tcpOK = true
			case "UDP", "UDP6":
				udpCount += val
				udpOK = true
			}
			break
		}
	}
	return tcpCount, tcpOK, udpCount, udpOK
}

// countProcNetTableLines counts socket entries in /proc/net/{tcp,tcp6,udp,udp6}.
func countProcNetTableLines(reader io.Reader) (int, bool) {
	scanner := bufio.NewScanner(reader)
	sawHeader := false
	count := 0
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if !sawHeader {
			sawHeader = true
			continue
		}
		count++
	}
	if err := scanner.Err(); err != nil || !sawHeader {
		return 0, false
	}
	return count, true
}

func countNumericDirNames(names []string) int {
	count := 0
	for _, name := range names {
		if isAllASCIIDigits(name) {
			count++
		}
	}
	return count
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
