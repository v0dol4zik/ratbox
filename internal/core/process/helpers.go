package process

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"
)

func nowUnix() int64 { return time.Now().Unix() }

func after5s() <-chan time.Time { return time.After(5 * time.Second) }

func freeLocalPort(exclude ...int) (int, error) {
	for {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		port := l.Addr().(*net.TCPAddr).Port
		_ = l.Close()
		if !slices.Contains(exclude, port) {
			return port, nil
		}
	}
}

// Limit each stored line but keep consuming the pipe after an oversized line.
func drainLogs(r io.Reader, m *Manager) {
	input := bufio.NewReaderSize(r, 64<<10)
	var line strings.Builder
	const limit = 1 << 20
	for {
		part, more, err := input.ReadLine()
		if err != nil {
			return
		}
		if line.Len() < limit {
			line.Write(part[:min(len(part), limit-line.Len())])
		}
		if more {
			continue
		}
		m.mu.Lock()
		m.log(line.String())
		m.mu.Unlock()
		line.Reset()
	}
}

// freeController picks a free localhost port for the clash api
// (starting from the conventional 9090) and a random secret.
func freeController(exclude ...int) (addr, secret string, err error) {
	var port int
	for p := 9090; p < 9090+100; p++ {
		if slices.Contains(exclude, p) {
			continue
		}
		ln, lerr := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if lerr != nil {
			continue
		}
		port = p
		_ = ln.Close()
		break
	}
	if port == 0 {
		port, err = freeLocalPort(exclude...)
		if err != nil {
			return "", "", err
		}
	}
	b := make([]byte, 16)
	if _, err = rand.Read(b); err != nil {
		return "", "", err
	}
	return "127.0.0.1:" + strconv.Itoa(port), hex.EncodeToString(b)[:16], nil
}
