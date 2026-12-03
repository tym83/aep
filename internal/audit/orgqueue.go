package audit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// QueuedEvent is a sealed event in an organization queue. Seq numbers the
// organization's stream; the event itself is kept exactly as sealed, so
// every destination receives the archive record unchanged.
type QueuedEvent struct {
	Seq   uint64 `json:"seq"`
	Event Event  `json:"event"`
}

type orgState struct {
	Organization string `json:"organization"`
	UID          string `json:"uid"`
	// Last is the last organization sequence assigned.
	Last uint64 `json:"last"`
	// MainSequence is the highest main-stream sequence admitted, so a replay
	// of the main stream after a partial failure does not admit twice.
	MainSequence uint64            `json:"mainSequence"`
	Pending      []QueuedEvent     `json:"pending"`
	Cursors      map[string]uint64 `json:"cursors"`
	Dropped      map[string]uint64 `json:"dropped,omitempty"`
	LastDrop     map[string]string `json:"lastDrop,omitempty"`
	LastEventAt  string            `json:"lastEventAt,omitempty"`
}

// OrgQueue is the durable, bounded queue of one organization, with an
// independent cursor per destination. It never blocks the shared stream:
// when full, it drops the oldest events and counts them for every
// destination that had not delivered them. The main stream and its S3
// archive keep them.
type OrgQueue struct {
	mu    sync.Mutex
	dir   string
	max   int
	lock  *os.File
	st    orgState
	sizes []int
	bytes int
	now   func() time.Time
}

// OpenOrgQueue opens the queue of one organization incarnation. A new UID
// opens a new directory: a recreated organization never inherits events.
func OpenOrgQueue(root, org, uid string, maxBytes int) (*OrgQueue, error) {
	if !nameRE.MatchString(org) || uid == "" || !nameRE.MatchString(uid) || maxBytes < 1024 {
		return nil, fmt.Errorf("organization, UID and capacity required")
	}
	dir := filepath.Join(root, "organizations", org, uid)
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
	q := &OrgQueue{dir: dir, max: maxBytes, lock: l, now: time.Now, st: orgState{Organization: org, UID: uid, Cursors: map[string]uint64{}}}
	b, err := os.ReadFile(filepath.Join(dir, "state.json"))
	if err == nil {
		d := json.NewDecoder(bytes.NewReader(b))
		d.UseNumber()
		err = d.Decode(&q.st)
		if err == nil && (q.st.Organization != org || q.st.UID != uid) {
			err = fmt.Errorf("organization queue identity mismatch")
		}
	} else if os.IsNotExist(err) {
		err = nil
	}
	if err != nil {
		l.Close()
		return nil, err
	}
	if q.st.Cursors == nil {
		q.st.Cursors = map[string]uint64{}
	}
	for _, e := range q.st.Pending {
		n := itemSize(e)
		q.sizes = append(q.sizes, n)
		q.bytes += n
	}
	return q, nil
}

func itemSize(e QueuedEvent) int {
	b, _ := json.Marshal(e)
	return len(b) + 1
}

// Close releases the queue lock; the state stays on disk.
func (q *OrgQueue) Close() error { return q.lock.Close() }

func (q *OrgQueue) save() error {
	b, err := json.Marshal(q.st)
	if err != nil {
		return err
	}
	tmp := filepath.Join(q.dir, "state.tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if ce := f.Close(); err == nil {
		err = ce
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmp, filepath.Join(q.dir, "state.json")); err != nil {
		return err
	}
	return syncDirectory(q.dir)
}

// Register declares the destinations. A new destination starts after the
// last admitted event; removed destinations no longer hold events.
func (q *OrgQueue) Register(names []string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	cursors := map[string]uint64{}
	changed := len(names) != len(q.st.Cursors)
	for _, name := range names {
		v, ok := q.st.Cursors[name]
		if !ok {
			v, changed = q.st.Last, true
		}
		cursors[name] = v
	}
	if !changed {
		return nil
	}
	q.st.Cursors = cursors
	for name := range q.st.Dropped {
		if _, ok := cursors[name]; !ok {
			delete(q.st.Dropped, name)
			delete(q.st.LastDrop, name)
		}
	}
	q.trim()
	return q.save()
}

// Append admits the events of the main stream in order, skipping those
// already admitted.
func (q *OrgQueue) Append(events []Event) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	added := false
	for _, e := range events {
		if e.Sequence <= q.st.MainSequence {
			continue
		}
		q.st.MainSequence = e.Sequence
		q.st.Last++
		item := QueuedEvent{Seq: q.st.Last, Event: e}
		n := itemSize(item)
		q.st.Pending = append(q.st.Pending, item)
		q.sizes = append(q.sizes, n)
		q.bytes += n
		q.st.LastEventAt = q.now().UTC().Format(time.RFC3339)
		added = true
	}
	if !added {
		return nil
	}
	for q.bytes > q.max && len(q.st.Pending) > 0 {
		q.drop()
	}
	return q.save()
}

// drop removes the oldest event and counts it as lost for every destination
// that had not delivered it.
func (q *OrgQueue) drop() {
	item := q.st.Pending[0]
	if q.st.Dropped == nil {
		q.st.Dropped = map[string]uint64{}
	}
	if q.st.LastDrop == nil {
		q.st.LastDrop = map[string]string{}
	}
	for name, cursor := range q.st.Cursors {
		if cursor < item.Seq {
			q.st.Dropped[name]++
			q.st.LastDrop[name] = q.now().UTC().Format(time.RFC3339)
			q.st.Cursors[name] = item.Seq
		}
	}
	q.bytes -= q.sizes[0]
	q.st.Pending = q.st.Pending[1:]
	q.sizes = q.sizes[1:]
}

// trim removes events every destination delivered.
func (q *OrgQueue) trim() {
	if len(q.st.Cursors) == 0 {
		return
	}
	low := q.st.Last
	for _, v := range q.st.Cursors {
		low = min(low, v)
	}
	for len(q.st.Pending) > 0 && q.st.Pending[0].Seq <= low {
		q.bytes -= q.sizes[0]
		q.st.Pending = q.st.Pending[1:]
		q.sizes = q.sizes[1:]
	}
}

// Batch returns up to limit events after the destination's cursor.
func (q *OrgQueue) Batch(name string, limit int) []QueuedEvent {
	q.mu.Lock()
	defer q.mu.Unlock()
	cursor, ok := q.st.Cursors[name]
	if !ok {
		return nil
	}
	var out []QueuedEvent
	for _, e := range q.st.Pending {
		if e.Seq > cursor {
			out = append(out, e)
			if len(out) == limit {
				break
			}
		}
	}
	return out
}

// Ack advances one destination's cursor to seq and persists it.
func (q *OrgQueue) Ack(name string, seq uint64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	cursor, ok := q.st.Cursors[name]
	if !ok || seq <= cursor {
		return nil
	}
	q.st.Cursors[name] = seq
	q.trim()
	return q.save()
}

// DestinationBacklog reports the events a destination has not delivered,
// the ingestion time of the oldest, its cursor, the dropped count and the
// time of the last drop.
func (q *OrgQueue) DestinationBacklog(name string) (n int, oldest string, cursor, dropped uint64, lastDrop string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	cursor = q.st.Cursors[name]
	for _, e := range q.st.Pending {
		if e.Seq > cursor {
			if n == 0 {
				oldest = e.Event.RecordedAt
			}
			n++
		}
	}
	return n, oldest, cursor, q.st.Dropped[name], q.st.LastDrop[name]
}

// Status is the queue size, capacity, last sequence and last event time.
func (q *OrgQueue) Status() (QueueStatus, string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return QueueStatus{Events: len(q.st.Pending), Bytes: q.bytes, CapacityBytes: q.max, LastSequence: q.st.Last}, q.st.LastEventAt
}
