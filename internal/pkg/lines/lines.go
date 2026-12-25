// Package lines turns the output of a program into lines of a limited length.
package lines

import (
	"bytes"
	"strings"
	"unicode/utf8"
)

// Max is the longest line. A program that writes without line ends would
// otherwise fill the memory.
const Max = 16 * 1024

// Writer passes every line that is written to it to emit, without its end. A
// line that is too long comes in pieces.
type Writer struct {
	emit  func(line string)
	whole [][]byte
	max   int
	ahead int // how much is read past a cut to see the values in whole
	buf   []byte
	cut   bool // the last piece belongs to the line in buf
}

// NewWriter creates a Writer. The values in whole are never cut in two, so that
// they can still be found in the pieces.
func NewWriter(emit func(line string), whole ...string) *Writer {
	w := &Writer{emit: emit, max: Max}
	for _, value := range whole {
		if value != "" {
			w.whole = append(w.whole, []byte(value))
			w.ahead = max(w.ahead, len(value))
			w.max = max(w.max, 2*len(value))
		}
	}
	return w
}

// NewStampedWriter is for the output of a service, where every line starts with its
// time. Docker keeps a long line in pieces of 16 KB and writes the time in front of
// each of them, without a line end in between: cutting there, and not elsewhere,
// leaves no time in the middle of the text.
func NewStampedWriter(emit func(line string)) *Writer {
	return &Writer{emit: emit, max: len("2006-01-02T15:04:05.000000000Z ") + Max}
}

func (w *Writer) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		if end < 0 {
			w.buf = append(w.buf, p...)
			w.pieces(w.max + w.ahead)
			break
		}
		w.buf = append(w.buf, p[:end]...)
		p = p[end+1:]
		w.pieces(w.max)
		w.rest()
	}
	return n, nil
}

// Close passes on what has no line end.
func (w *Writer) Close() error {
	w.pieces(w.max)
	if len(w.buf) > 0 {
		w.rest()
	}
	return nil
}

func (w *Writer) rest() {
	line := strings.TrimRight(string(w.buf), "\r")
	if line != "" || !w.cut {
		w.emit(line)
	}
	w.buf, w.cut = w.buf[:0], false
}

// pieces cuts the buffer until it is not longer than limit.
func (w *Writer) pieces(limit int) {
	for len(w.buf) > limit {
		at := w.place()
		w.emit(string(w.buf[:at]))
		w.buf = append(w.buf[:0], w.buf[at:]...)
		w.cut = true
	}
}

// place finds where to cut: not inside a character, and not inside a value that
// has to stay whole.
func (w *Writer) place() int {
	at := w.max
	for i := 0; i < utf8.UTFMax && !utf8.RuneStart(w.buf[at]); i++ {
		at--
	}
	for moved := true; moved; {
		moved = false
		for _, value := range w.whole {
			from := max(0, at-len(value)+1)
			to := min(len(w.buf), at+len(value)-1)
			if i := bytes.Index(w.buf[from:max(from, to)], value); i >= 0 {
				at, moved = from+i, true
			}
		}
	}
	if at == 0 {
		return w.max
	}
	return at
}
