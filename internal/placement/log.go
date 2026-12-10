// Package placement reads model layer assignments from llama.cpp diagnostics.
package placement

import (
	"bytes"
	"io"
	"regexp"
	"strconv"
	"sync"
)

var (
	layerLine = regexp.MustCompile(`(?:^|[[:space:]])load_tensors: layer[[:space:]]+([0-9]+) assigned to device ([^,[:space:]]+), is_swa = [01][[:space:]]*$`)
	debugLine = regexp.MustCompile(`^[[:space:]]*(?:[0-9]+\.[0-9]{2}\.[0-9]{3}\.[0-9]{3}[[:space:]]+)?[DT][[:space:]]`)
	colorCode = regexp.MustCompile("\x1b\\[[0-9;]*m")
)

// Log captures assignments emitted with llama-server verbosity 5 and forwards
// ordinary diagnostics. Use one Log per model process.
type Log struct {
	mu       sync.Mutex
	out      io.Writer
	pending  []byte
	oversize bool
	ready    bool
	layers   map[int]string
}

func New(out io.Writer) *Log {
	if out == nil {
		out = io.Discard
	}
	return &Log{out: out, layers: make(map[int]string)}
}

func (l *Log) Write(data []byte) (int, error) {
	const maxLine = 64 << 10
	l.mu.Lock()
	defer l.mu.Unlock()
	remaining := data
	for len(remaining) > 0 {
		end := bytes.IndexByte(remaining, '\n')
		n := len(remaining)
		if end >= 0 {
			n = end + 1
		}
		if !l.oversize {
			if len(l.pending)+n > maxLine {
				l.oversize = true
			} else {
				l.pending = append(l.pending, remaining[:n]...)
			}
		}
		remaining = remaining[n:]
		if end < 0 {
			break
		}
		if !l.oversize {
			if err := l.writeLine(l.pending); err != nil {
				return len(data) - len(remaining), err
			}
		}
		l.pending = l.pending[:0]
		l.oversize = false
	}
	return len(data), nil
}

func (l *Log) writeLine(raw []byte) error {
	line := raw
	if bytes.ContainsRune(raw, '\x1b') {
		line = colorCode.ReplaceAll(raw, nil)
	}
	if match := layerLine.FindSubmatch(line); match != nil {
		if !l.ready {
			if layer, err := strconv.Atoi(string(match[1])); err == nil {
				l.layers[layer] = string(match[2])
			}
		}
		return nil
	}
	if debugLine.Match(line) {
		return nil
	}
	if bytes.Contains(line, []byte("server_run_i: model loaded")) {
		l.ready = true
	}
	_, err := l.out.Write(raw)
	return err
}

// Counts returns a snapshot of layers assigned to each exact device ID.
func (l *Log) Counts() map[string]int {
	l.mu.Lock()
	defer l.mu.Unlock()
	counts := make(map[string]int)
	for _, device := range l.layers {
		counts[device]++
	}
	return counts
}
