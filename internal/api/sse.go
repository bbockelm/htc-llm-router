package api

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"
)

// maxEvent bounds one server-sent event.
const maxEvent = 16 << 20

// event is one server-sent event.
type event struct {
	raw  []byte // as received, with the blank line that ends it
	data []byte // the data field
}

// eventReader splits a stream into events.
type eventReader struct{ r *bufio.Reader }

func newEventReader(r io.Reader) *eventReader { return &eventReader{bufio.NewReaderSize(r, 32<<10)} }

// next returns io.EOF at the end of the stream. An event that is cut off is
// not returned.
func (er *eventReader) next() (event, error) {
	var e event
	for {
		line, err := er.r.ReadBytes('\n')
		if err != nil {
			return event{}, err
		}
		e.raw = append(e.raw, line...)
		if len(e.raw) > maxEvent {
			return event{}, errors.New("event too long")
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 0 {
			if e.data == nil {
				e.raw = e.raw[:0] // comments only
				continue
			}
			return e, nil
		}
		if d, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if e.data != nil {
				e.data = append(e.data, '\n')
			}
			e.data = append(e.data, bytes.TrimPrefix(d, []byte(" "))...)
			if e.data == nil {
				e.data = []byte{}
			}
		}
	}
}

// clientStream writes events to the client. While nothing else is being sent it
// sends comments, so that nothing on the way gives up on the connection.
type clientStream struct {
	mu        sync.Mutex
	w         http.ResponseWriter
	rc        *http.ResponseController
	headers   func(http.Header)
	started   bool
	closed    bool
	every     time.Duration
	timer     *time.Timer
	blocked   time.Duration // time spent writing
	lastWrite error
}

func newClientStream(w http.ResponseWriter, every time.Duration, headers func(http.Header)) *clientStream {
	s := &clientStream{w: w, rc: http.NewResponseController(w), headers: headers, every: every}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.timer = time.AfterFunc(every, s.keepalive)
	return s
}

func (s *clientStream) keepalive() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.write([]byte(": waiting\n\n"))
	}
}

func (s *clientStream) write(b []byte) {
	if !s.started {
		s.started = true
		h := s.w.Header()
		h.Set("Content-Type", "text/event-stream; charset=utf-8")
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Accel-Buffering", "no")
		s.headers(h)
		s.w.WriteHeader(http.StatusOK)
	}
	t := time.Now()
	if _, err := s.w.Write(b); err != nil {
		s.lastWrite = err
	} else if err := s.rc.Flush(); err != nil {
		s.lastWrite = err
	}
	s.blocked += time.Since(t)
	s.timer.Reset(s.every)
}

// send writes an event.
func (s *clientStream) send(b []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.write(b)
	return s.lastWrite
}

// hasStarted reports whether the status line has gone out.
func (s *clientStream) hasStarted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.started
}

func (s *clientStream) timeBlocked() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.blocked
}

// close stops the keepalives. It must be called before the handler returns.
func (s *clientStream) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.timer.Stop()
}
