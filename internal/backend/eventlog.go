package backend

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"

	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/pinentry"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/charmbracelet/crush/internal/question"
	"github.com/charmbracelet/crush/internal/sshaskpass"
)

// DefaultEventReplaySize is how many events a workspace keeps for clients
// that reconnect to its event stream. Message updates for the same message
// replace each other, so the buffer holds roughly the last thousand
// distinct things that happened rather than the last thousand streamed
// tokens. Overridable via CRUSH_SERVER_REPLAY_BUFFER (events; 0 keeps
// nothing, so every reconnect has to refetch).
const DefaultEventReplaySize = 1024

// Reasons a reconnecting client has to refetch instead of resuming.
const (
	// ResyncTooOld means the events the client missed are no longer
	// buffered.
	ResyncTooOld = "too_old"
	// ResyncUnknownID means the ID is not one this workspace handed out:
	// it came from another server run, or is malformed.
	ResyncUnknownID = "unknown_id"
)

// LoggedEvent is a workspace event with the ID it was given on the way
// into the event log. The IDs of one workspace increase in the order the
// events were published.
type LoggedEvent struct {
	// ID is "<epoch>-<n>", as written to the stream's id: field.
	ID  string
	Msg tea.Msg
}

// EventStream is what a client of the event stream receives: the events it
// missed, then the live ones.
type EventStream struct {
	// Resync is empty when the stream resumes where the client left off
	// (or the client did not ask to resume). Otherwise it names why the
	// client must refetch its state, and Replay is empty.
	Resync string
	// Replay holds the buffered events published after the client's last
	// event, oldest first. They are not filtered for the client.
	Replay []LoggedEvent
	// Events carries every event published after the ones in Replay. It
	// closes when the workspace goes away or the log is reset.
	Events <-chan pubsub.Event[LoggedEvent]
	// Overflow closes the first time an event is dropped for this
	// subscriber because it fell behind.
	Overflow <-chan struct{}
}

// eventLog numbers the events of a workspace, keeps the most recent ones,
// and fans them out to the event streams. One goroutine records events in
// the order it receives them, and recording and subscribing share a lock:
// a subscription takes its snapshot of the buffer and registers for live
// events in one step, so an event is either in the snapshot or delivered
// live, never both and never neither.
type eventLog struct {
	size int
	// subscribe opens a subscription to the workspace's events.
	subscribe func(context.Context) (<-chan pubsub.Event[tea.Msg], <-chan struct{})

	mu    sync.Mutex
	epoch string
	// last is the number of the latest event, 0 before the first.
	last uint64
	// evicted is the number of the newest event that left the buffer
	// because it was full. A client that has seen at least that much
	// missed nothing the buffer no longer holds. Events replaced by a
	// newer one do not count: the newer one is still there.
	evicted uint64
	entries []*logEntry // Oldest first.
	// held counts the entries that are not replaced.
	held   int
	byKey  map[string]*logEntry
	broker *pubsub.Broker[LoggedEvent]
}

type logEntry struct {
	id  uint64
	msg tea.Msg
	// key is the coalescing key, or "".
	key      string
	prompt   promptRef
	replaced bool
}

// promptRef ties the events of one interactive prompt together: the
// request that opens it and the notification that resolves it.
type promptRef struct {
	key     string
	resolve bool
}

func newEventLog(size int, subscribe func(context.Context) (<-chan pubsub.Event[tea.Msg], <-chan struct{})) *eventLog {
	l := &eventLog{
		size:      max(size, 0),
		subscribe: subscribe,
		byKey:     make(map[string]*logEntry),
		epoch:     newEpoch(),
		broker:    pubsub.NewBroker[LoggedEvent](),
	}
	// Subscribe before returning so that nothing published from now on is
	// missed while the goroutine starts.
	ctx, cancel := context.WithCancel(context.Background())
	events, overflow := subscribe(ctx)
	go func() {
		defer cancel()
		l.run(ctx, events, overflow)
	}()
	return l
}

func newEpoch() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Never expected; a constant epoch would only make a stale ID
		// from another run look valid, so fail loudly.
		panic(fmt.Errorf("generating event epoch: %w", err))
	}
	return hex.EncodeToString(b[:])
}

// run records the workspace's events until its subscription ends. If the
// log itself falls behind, events were lost for everyone, so it starts a
// new epoch: every stream ends and every client that comes back refetches.
func (l *eventLog) run(ctx context.Context, events <-chan pubsub.Event[tea.Msg], overflow <-chan struct{}) {
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				l.mu.Lock()
				broker := l.broker
				l.mu.Unlock()
				broker.Shutdown()
				return
			}
			l.record(ctx, ev)
		case <-overflow:
			slog.Error("Event log fell behind; starting a new epoch")
			l.reset()
			events, overflow = l.subscribe(ctx)
		}
	}
}

// reset forgets every buffered event and ends the streams that are
// attached, so that all clients refetch when they come back.
func (l *eventLog) reset() {
	l.mu.Lock()
	old := l.broker
	l.broker = pubsub.NewBroker[LoggedEvent]()
	l.epoch = newEpoch()
	l.last, l.evicted, l.held = 0, 0, 0
	l.entries = nil
	l.byKey = make(map[string]*logEntry)
	l.mu.Unlock()
	old.Shutdown()
}

// record numbers ev, buffers it and delivers it to the attached streams.
func (l *eventLog) record(ctx context.Context, ev pubsub.Event[tea.Msg]) {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.last++
	e := &logEntry{id: l.last, msg: ev.Payload}
	if retain(ev.Payload) {
		e.key = coalesceKey(ev.Payload)
		e.prompt = promptOf(ev.Payload)
		l.add(e)
	}

	logged := LoggedEvent{ID: l.format(e.id), Msg: ev.Payload}
	if ev.MustDeliver {
		l.broker.PublishMustDeliver(ctx, pubsub.UpdatedEvent, logged)
	} else {
		l.broker.Publish(pubsub.UpdatedEvent, logged)
	}
}

// add buffers e, replacing an older entry for the same thing and
// dropping the oldest entries beyond the size limit. It is called with
// mu held.
func (l *eventLog) add(e *logEntry) {
	if l.size == 0 {
		l.evicted = e.id
		return
	}
	if e.key != "" {
		if old := l.byKey[e.key]; old != nil {
			old.replaced = true
			old.msg = nil
			l.held--
		}
		l.byKey[e.key] = e
	}
	l.entries = append(l.entries, e)
	l.held++
	for len(l.entries) > 0 && (l.held > l.size || l.entries[0].replaced) {
		oldest := l.entries[0]
		l.entries[0] = nil
		l.entries = l.entries[1:]
		if oldest.replaced {
			continue
		}
		l.held--
		l.evicted = max(l.evicted, oldest.id)
		if oldest.key != "" && l.byKey[oldest.key] == oldest {
			delete(l.byKey, oldest.key)
		}
	}
	// Reslicing keeps the dropped prefix alive; copy once it dominates.
	if cap(l.entries) > 64 && len(l.entries) < cap(l.entries)/4 {
		l.entries = append([]*logEntry(nil), l.entries...)
	}
}

func (l *eventLog) format(id uint64) string {
	return l.epoch + "-" + strconv.FormatUint(id, 10)
}

// open attaches a stream. lastID is the ID of the last event the client
// saw, or "" for a client that is not resuming.
func (l *eventLog) open(ctx context.Context, lastID string) *EventStream {
	l.mu.Lock()
	defer l.mu.Unlock()

	s := &EventStream{}
	if lastID != "" {
		s.Replay, s.Resync = l.since(lastID)
	}
	s.Events, s.Overflow = l.broker.SubscribeWithOverflow(ctx)
	return s
}

// since returns the buffered events after lastID, or the reason they
// cannot be given. It is called with mu held.
func (l *eventLog) since(lastID string) ([]LoggedEvent, string) {
	epoch, num, ok := strings.Cut(lastID, "-")
	n, err := strconv.ParseUint(num, 10, 64)
	if !ok || err != nil || epoch != l.epoch || n > l.last {
		return nil, ResyncUnknownID
	}
	if n < l.evicted {
		return nil, ResyncTooOld
	}

	var window []*logEntry
	for _, e := range l.entries {
		if e.id > n && !e.replaced {
			window = append(window, e)
		}
	}

	// A prompt that was opened and resolved within the window needs
	// neither event: the client never saw it open and has nothing to
	// dismiss. A prompt that is still open is replayed. A resolution
	// whose request the client already saw is replayed so that it can
	// dismiss it.
	opened := make(map[string]bool)
	for _, e := range window {
		if e.prompt.key != "" && !e.prompt.resolve {
			opened[e.prompt.key] = true
		}
	}
	resolved := make(map[string]bool)
	for _, e := range window {
		if e.prompt.resolve && opened[e.prompt.key] {
			resolved[e.prompt.key] = true
		}
	}

	out := make([]LoggedEvent, 0, len(window))
	for _, e := range window {
		if e.prompt.key != "" && resolved[e.prompt.key] {
			continue
		}
		out = append(out, LoggedEvent{ID: l.format(e.id), Msg: e.msg})
	}
	return out, ""
}

// retain reports whether a missed event is worth replaying. Live tool
// progress is a moving picture of a call in flight; its result arrives as
// a message.
func retain(msg tea.Msg) bool {
	_, progress := msg.(pubsub.Event[tools.ToolProgress])
	return !progress
}

// coalesceKey returns the key under which a newer event replaces an older
// one in the buffer, like it does for a slow subscriber, or "".
func coalesceKey(msg tea.Msg) string {
	if e, ok := msg.(pubsub.Event[message.Message]); ok {
		if k := message.CoalesceKey(e); k != "" {
			return "msg:" + k
		}
	}
	return ""
}

// promptOf identifies the interactive prompt an event belongs to.
func promptOf(msg tea.Msg) promptRef {
	switch e := msg.(type) {
	case pubsub.Event[permission.PermissionRequest]:
		return promptRef{key: "perm:" + e.Payload.SessionID + "/" + e.Payload.ToolCallID}
	case pubsub.Event[permission.PermissionNotification]:
		return promptRef{key: "perm:" + e.Payload.SessionID + "/" + e.Payload.ToolCallID, resolve: true}
	case pubsub.Event[question.Request]:
		return promptRef{key: "question:" + e.Payload.ID}
	case pubsub.Event[question.Notification]:
		return promptRef{key: "question:" + e.Payload.BatchID, resolve: true}
	case pubsub.Event[pinentry.PromptRequest]:
		return promptRef{key: "pinentry:" + e.Payload.ID}
	case pubsub.Event[pinentry.Notification]:
		return promptRef{key: "pinentry:" + e.Payload.RequestID, resolve: true}
	case pubsub.Event[sshaskpass.PromptRequest]:
		return promptRef{key: "ssh:" + e.Payload.ID}
	case pubsub.Event[sshaskpass.Notification]:
		return promptRef{key: "ssh:" + e.Payload.RequestID, resolve: true}
	}
	return promptRef{}
}

// eventLog returns the workspace's event log, creating it on first use.
// Events published before that are not in it, which is fine: nobody could
// have seen them on a stream, so nobody asks to resume after them.
func (ws *Workspace) eventLog(size int) *eventLog {
	ws.eventLogOnce.Do(func() {
		ws.events = newEventLog(size, ws.EventsWithOverflow)
	})
	return ws.events
}
