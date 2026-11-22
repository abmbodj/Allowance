package provider

import (
	"bytes"
	"errors"
)

// maxEvent bounds one upstream SSE event. Past it the body counts as broken.
const maxEvent = 4 << 20

// events splits an upstream SSE body into the data of each event.
type events struct{ buf []byte }

// feed takes the next bytes and calls fn with the joined data lines of each complete
// event, stopping at fn's first error.
func (e *events) feed(p []byte, fn func(data []byte) error) error {
	e.buf = append(e.buf, p...)
	for {
		end, sep := eventEnd(e.buf)
		if end < 0 {
			break
		}
		var data [][]byte
		for line := range bytes.Lines(e.buf[:end]) {
			line = bytes.TrimRight(line, "\r\n")
			if d, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				data = append(data, bytes.TrimPrefix(d, []byte(" ")))
			}
		}
		e.buf = e.buf[end+sep:]
		if len(data) > 0 {
			if err := fn(bytes.Join(data, []byte("\n"))); err != nil {
				return err
			}
		}
	}
	if len(e.buf) > maxEvent {
		return errors.New("upstream event larger than 4 MiB")
	}
	return nil
}

// rest is what the body left after its last complete event.
func (e *events) rest() []byte { return bytes.TrimSpace(e.buf) }

func eventEnd(b []byte) (int, int) {
	lf := bytes.Index(b, []byte("\n\n"))
	crlf := bytes.Index(b, []byte("\r\n\r\n"))
	if crlf >= 0 && (lf < 0 || crlf < lf) {
		return crlf, 4
	}
	if lf >= 0 {
		return lf, 2
	}
	return -1, 0
}
