package rclone

import (
	"bytes"
	"encoding/json"
)

const maxStatsLine = 64 << 10

type statsWriter struct {
	progress func(int64)
	pending  []byte
	discard  bool
}

func (w *statsWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		line, rest, complete := bytes.Cut(p, []byte{'\n'})
		if !w.discard && len(w.pending)+len(line) <= maxStatsLine {
			if len(w.pending) != 0 || !complete {
				w.pending = append(w.pending, line...)
				line = w.pending
			}
			if complete {
				w.report(line)
			}
		} else {
			w.discard = true
		}
		if complete {
			w.discard = false
			w.pending = w.pending[:0]
		}
		p = rest
	}
	return n, nil
}

func (w *statsWriter) report(line []byte) {
	var log struct {
		Stats struct{ Bytes *int64 }
	}
	if json.Unmarshal(line, &log) == nil && log.Stats.Bytes != nil && *log.Stats.Bytes >= 0 {
		w.progress(*log.Stats.Bytes)
	}
}
