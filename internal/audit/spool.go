package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

var ErrFull = errors.New("audit spool capacity exceeded")

type state struct {
	Stream      string            `json:"stream"`
	Sequence    uint64            `json:"sequence"`
	Head        string            `json:"head"`
	Pending     []Event           `json:"pending"`
	DeleteAfter map[string]uint64 `json:"deleteAfter,omitempty"`
	Seen        map[string]string `json:"seen"`
	// Cursors hold the last sequence each named sink acknowledged. Pending
	// events are dropped only once every registered cursor passed them.
	Cursors map[string]uint64 `json:"cursors,omitempty"`
}
type Spool struct {
	mu    sync.Mutex
	dir   string
	max   int
	state state
	lock  *os.File
}

func Open(dir, stream string, maxBytes int) (*Spool, error) {
	if stream == "" || maxBytes < 1024 {
		return nil, fmt.Errorf("stream and capacity required")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	l, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(l.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		l.Close()
		return nil, err
	}
	s := &Spool{dir: dir, max: maxBytes, lock: l, state: state{Stream: stream, Seen: map[string]string{}}}
	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err == nil {
		decoder := json.NewDecoder(bytes.NewReader(b))
		decoder.UseNumber()
		err = decoder.Decode(&s.state)
	} else if os.IsNotExist(err) {
		err = nil
	}
	if err == nil && s.state.Stream != stream {
		err = fmt.Errorf("spool stream mismatch")
	}
	if err == nil && len(s.state.Pending) > 0 {
		p := s.state.Pending
		_, err = Verify(bytes.NewReader(JSONL(p)), p[0].PrevHash, s.state.Head)
		if err == nil && p[len(p)-1].Sequence != s.state.Sequence {
			err = fmt.Errorf("spool sequence mismatch")
		}
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	if s.state.Seen == nil {
		s.state.Seen = map[string]string{}
	}
	return s, nil
}
func (s *Spool) Close() error { return s.lock.Close() }
func (s *Spool) save(st state, enforceCap bool) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if enforceCap && len(b) > s.max {
		return ErrFull
	}
	f, err := os.OpenFile(filepath.Join(s.dir, "state.tmp"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err != nil {
		return err
	}
	if ce != nil {
		return ce
	}
	if err = os.Rename(f.Name(), filepath.Join(s.dir, "state.json")); err != nil {
		return err
	}
	err = syncDirectory(s.dir)
	if err != nil {
		log.Fatalf("audit spool directory fsync failed: %v", err)
	}
	// A directory fsync failure is fatal: the caller must restart, not reuse old state.
	s.state = st
	return err
}
func (s *Spool) Append(events []Event) error { return s.Observe("", "", events) }
func (s *Spool) Seen(key string) string      { s.mu.Lock(); defer s.mu.Unlock(); return s.state.Seen[key] }
func (s *Spool) Observe(key, revision string, events []Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key != "" && s.state.Seen[key] == revision {
		return nil
	}
	st := s.state
	st.Pending = append([]Event(nil), st.Pending...)
	st.DeleteAfter = map[string]uint64{}
	for k, v := range s.state.DeleteAfter {
		st.DeleteAfter[k] = v
	}
	st.Seen = map[string]string{}
	for k, v := range s.state.Seen {
		st.Seen[k] = v
	}
	for _, e := range events {
		st.Sequence++
		e.seal(st.Stream, st.Sequence, st.Head)
		st.Head = e.Hash
		st.Pending = append(st.Pending, e)
	}
	if key != "" {
		st.Seen[key] = revision
		delete(st.DeleteAfter, key)
		for _, e := range events {
			if strings.HasSuffix(e.Action, ".deleted") {
				st.DeleteAfter[key] = st.Sequence
			}
		}
	}
	return s.save(st, true)
}
func (s *Spool) Pending() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Event(nil), s.state.Pending...)
}
func (s *Spool) Ack(last uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.save(s.trimmed(s.state, last), false)
}

// trimmed returns st without the pending events up to last and without the
// observation checkpoints whose deletion record is acknowledged.
func (s *Spool) trimmed(st state, last uint64) state {
	i := 0
	for i < len(st.Pending) && st.Pending[i].Sequence <= last {
		i++
	}
	old := st
	st.Pending = st.Pending[i:]
	st.Seen = map[string]string{}
	st.DeleteAfter = map[string]uint64{}
	for k, v := range old.Seen {
		if seq, ok := old.DeleteAfter[k]; !ok || seq > last {
			st.Seen[k] = v
		}
	}
	for k, v := range old.DeleteAfter {
		if v > last {
			st.DeleteAfter[k] = v
		}
	}
	return st
}

type Sink interface {
	Send(context.Context, []Event) error
}

// BatchSize is the most events one delivery sends to one sink.
const BatchSize = 100

// Register declares the named delivery cursors. A new cursor starts before
// the oldest pending event, so it receives everything not yet trimmed;
// cursors of sinks no longer configured are dropped and stop holding events.
func (s *Spool) Register(names []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(names) == len(s.state.Cursors) {
		same := true
		for _, name := range names {
			_, ok := s.state.Cursors[name]
			same = same && ok
		}
		if same {
			return nil
		}
	}
	st := s.state
	st.Cursors = map[string]uint64{}
	start := st.Sequence
	if len(st.Pending) > 0 {
		start = st.Pending[0].Sequence - 1
	}
	for _, name := range names {
		if v, ok := s.state.Cursors[name]; ok {
			st.Cursors[name] = v
		} else {
			st.Cursors[name] = start
		}
	}
	return s.save(s.trimmed(st, minCursor(st)), false)
}

func minCursor(st state) uint64 {
	if len(st.Cursors) == 0 {
		return 0
	}
	low := st.Sequence
	for _, v := range st.Cursors {
		low = min(low, v)
	}
	return low
}

// Backlog is the number of pending events the named cursor has not
// acknowledged, and the ingestion time of the oldest of them.
func (s *Spool) Backlog(name string) (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cursor := s.state.Cursors[name]
	n, oldest := 0, ""
	for _, e := range s.state.Pending {
		if e.Sequence > cursor {
			if n == 0 {
				oldest = e.RecordedAt
			}
			n++
		}
	}
	return n, oldest
}

// Deliver sends up to BatchSize events after the named cursor to sink and
// advances only that cursor. A failing sink therefore neither blocks nor
// re-sends to the others; it holds pending events until it recovers or the
// spool capacity is reached. It returns how many events were sent.
func (s *Spool) Deliver(ctx context.Context, name string, sink Sink) (int, error) {
	s.mu.Lock()
	cursor, ok := s.state.Cursors[name]
	var batch []Event
	for _, e := range s.state.Pending {
		if e.Sequence > cursor {
			batch = append(batch, e)
			if len(batch) == BatchSize {
				break
			}
		}
	}
	s.mu.Unlock()
	if !ok {
		return 0, fmt.Errorf("sink %s is not registered", name)
	}
	if len(batch) == 0 {
		return 0, nil
	}
	if err := sink.Send(ctx, batch); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state
	st.Cursors = map[string]uint64{}
	for k, v := range s.state.Cursors {
		st.Cursors[k] = v
	}
	if _, still := st.Cursors[name]; !still {
		return len(batch), nil
	}
	st.Cursors[name] = max(st.Cursors[name], batch[len(batch)-1].Sequence)
	return len(batch), s.save(s.trimmed(st, minCursor(st)), false)
}

// Flush delivers one batch to each sink with an independent cursor per sink
// position. A failure of one sink is returned but does not hold the others.
func (s *Spool) Flush(ctx context.Context, sinks []Sink) error {
	if len(sinks) == 0 {
		return fmt.Errorf("at least one sink required")
	}
	names := make([]string, len(sinks))
	for i := range sinks {
		names[i] = fmt.Sprintf("sink-%d", i)
	}
	if err := s.Register(names); err != nil {
		return err
	}
	var failures []error
	for i, sink := range sinks {
		if _, err := s.Deliver(ctx, names[i], sink); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

var syncDirectory = func(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func (s *Spool) StateSize() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, _ := json.Marshal(s.state)
	return len(b), s.max
}
