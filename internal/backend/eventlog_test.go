package backend

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/require"

	"github.com/charmbracelet/crush/internal/agent/tools"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/charmbracelet/crush/internal/question"
)

// logFixture is an event log fed by a broker the test publishes on, like
// the app's event broker feeds a workspace's log.
type logFixture struct {
	broker *pubsub.Broker[tea.Msg]
	log    *eventLog
}

func newLogFixture(t *testing.T, size int) *logFixture {
	t.Helper()
	b := pubsub.NewBroker[tea.Msg]()
	t.Cleanup(b.Shutdown)
	return &logFixture{broker: b, log: newEventLog(size, b.SubscribeWithOverflow)}
}

func (f *logFixture) publish(msg tea.Msg) {
	f.broker.Publish(pubsub.UpdatedEvent, msg)
}

// waitRecorded blocks until the log has numbered n events.
func (f *logFixture) waitRecorded(t *testing.T, n uint64) {
	t.Helper()
	require.Eventually(t, func() bool {
		f.log.mu.Lock()
		defer f.log.mu.Unlock()
		return f.log.last >= n
	}, 5*time.Second, time.Millisecond)
}

func (f *logFixture) id(n uint64) string {
	return f.log.format(n)
}

func created(id string) pubsub.Event[message.Message] {
	return pubsub.Event[message.Message]{
		Type:    pubsub.CreatedEvent,
		Payload: message.Message{ID: id, SessionID: "s1"},
	}
}

func updated(id string) pubsub.Event[message.Message] {
	return pubsub.Event[message.Message]{
		Type:    pubsub.UpdatedEvent,
		Payload: message.Message{ID: id, SessionID: "s1"},
	}
}

func ids(events []LoggedEvent) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.ID
	}
	return out
}

func messageIDs(events []LoggedEvent) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.Msg.(pubsub.Event[message.Message]).Payload.ID
	}
	return out
}

func nextLive(t *testing.T, s *EventStream) LoggedEvent {
	t.Helper()
	select {
	case ev, ok := <-s.Events:
		require.True(t, ok, "stream closed")
		return ev.Payload
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a live event")
		return LoggedEvent{}
	}
}

func TestEventLogIDsIncrease(t *testing.T) {
	t.Parallel()
	f := newLogFixture(t, 16)
	s := f.log.open(t.Context(), "")
	for i := range 5 {
		f.publish(created(fmt.Sprintf("m%d", i)))
	}
	var got []string
	for range 5 {
		got = append(got, nextLive(t, s).ID)
	}
	require.Empty(t, s.Resync)
	require.Empty(t, s.Replay, "a client that is not resuming gets no replay")
	require.Equal(t, []string{f.id(1), f.id(2), f.id(3), f.id(4), f.id(5)}, got)
	require.Regexp(t, `^[0-9a-f]{12}-1$`, got[0])
}

func TestEventLogReplaysAfterLastEvent(t *testing.T) {
	t.Parallel()
	f := newLogFixture(t, 16)
	for i := range 5 {
		f.publish(created(fmt.Sprintf("m%d", i)))
	}
	f.waitRecorded(t, 5)

	s := f.log.open(t.Context(), f.id(2))
	require.Empty(t, s.Resync)
	require.Equal(t, []string{"m2", "m3", "m4"}, messageIDs(s.Replay))
	require.Equal(t, []string{f.id(3), f.id(4), f.id(5)}, ids(s.Replay))

	f.publish(created("m5"))
	live := nextLive(t, s)
	require.Equal(t, f.id(6), live.ID, "live events continue right after the replay")

	// A client that saw the newest event has nothing to replay.
	s = f.log.open(t.Context(), f.id(6))
	require.Empty(t, s.Resync)
	require.Empty(t, s.Replay)
}

// TestEventLogNoGapsOrDuplicatesUnderConcurrentPublish resumes streams
// from the start while events are being published. Whenever the snapshot is
// taken, the replay followed by the live events must be every event, once,
// in order.
func TestEventLogNoGapsOrDuplicatesUnderConcurrentPublish(t *testing.T) {
	t.Parallel()
	const (
		publishers = 4
		each       = 250
		total      = publishers * each
		resumers   = 24
	)
	f := newLogFixture(t, total)
	start := f.id(0)

	var published sync.WaitGroup
	for p := range publishers {
		published.Go(func() {
			for i := range each {
				f.publish(created(fmt.Sprintf("p%d-%d", p, i)))
				if i%7 == 0 {
					time.Sleep(time.Microsecond)
				}
			}
		})
	}

	var wg sync.WaitGroup
	errs := make(chan error, resumers)
	for r := range resumers {
		wg.Go(func() {
			time.Sleep(time.Duration(r) * 200 * time.Microsecond)
			s := f.log.open(t.Context(), start)
			if s.Resync != "" {
				errs <- fmt.Errorf("unexpected resync %q", s.Resync)
				return
			}
			got := ids(s.Replay)
			for len(got) < total {
				select {
				case ev := <-s.Events:
					got = append(got, ev.Payload.ID)
				case <-time.After(10 * time.Second):
					errs <- fmt.Errorf("resumer %d: timed out after %d of %d events", r, len(got), total)
					return
				}
			}
			for i, id := range got {
				if id != f.id(uint64(i+1)) {
					errs <- fmt.Errorf("resumer %d: event %d is %s, want %s (replayed %d)", r, i, id, f.id(uint64(i+1)), len(s.Replay))
					return
				}
			}
		})
	}
	published.Wait()
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

func TestEventLogTooOldAsksToResync(t *testing.T) {
	t.Parallel()
	f := newLogFixture(t, 4)
	for i := range 10 {
		f.publish(created(fmt.Sprintf("m%d", i)))
	}
	f.waitRecorded(t, 10)

	// Events 7 to 10 are buffered, so a client that saw event 6 missed
	// nothing the buffer lost, and one that saw event 5 missed event 6.
	s := f.log.open(t.Context(), f.id(6))
	require.Empty(t, s.Resync)
	require.Equal(t, []string{"m6", "m7", "m8", "m9"}, messageIDs(s.Replay))

	s = f.log.open(t.Context(), f.id(5))
	require.Equal(t, ResyncTooOld, s.Resync)
	require.Empty(t, s.Replay)
	// The stream still goes live.
	f.publish(created("m10"))
	require.Equal(t, f.id(11), nextLive(t, s).ID)
}

func TestEventLogUnknownIDAsksToResync(t *testing.T) {
	t.Parallel()
	f := newLogFixture(t, 16)
	f.publish(created("m0"))
	f.waitRecorded(t, 1)

	for name, id := range map[string]string{
		"other epoch": "deadbeefdead-1",
		"from future": f.log.epoch + "-99",
		"no number":   f.log.epoch + "-",
		"not a pair":  "garbage",
		"negative":    f.log.epoch + "--1",
	} {
		s := f.log.open(t.Context(), id)
		require.Equal(t, ResyncUnknownID, s.Resync, name)
		require.Empty(t, s.Replay, name)
	}
}

func TestEventLogWithoutBufferAlwaysResyncs(t *testing.T) {
	t.Parallel()
	f := newLogFixture(t, 0)
	for i := range 3 {
		f.publish(created(fmt.Sprintf("m%d", i)))
	}
	f.waitRecorded(t, 3)

	require.Equal(t, ResyncTooOld, f.log.open(t.Context(), f.id(2)).Resync)
	s := f.log.open(t.Context(), f.id(3))
	require.Empty(t, s.Resync, "a client that saw the newest event missed nothing")
	require.Empty(t, s.Replay)
}

// TestEventLogReplacedUpdatesDoNotUseTheBuffer streams updates of one
// message, as a running turn does, and checks that they neither push other
// events out of the buffer nor leave the client without the latest state.
func TestEventLogReplacedUpdatesDoNotUseTheBuffer(t *testing.T) {
	t.Parallel()
	f := newLogFixture(t, 3)
	f.publish(created("a"))
	f.publish(created("b"))
	for range 200 {
		f.publish(updated("c"))
	}
	f.waitRecorded(t, 202)

	s := f.log.open(t.Context(), f.id(0))
	require.Empty(t, s.Resync)
	require.Equal(t, []string{"a", "b", "c"}, messageIDs(s.Replay))
	require.Equal(t, f.id(202), s.Replay[2].ID, "the update that is kept is the latest")

	// A client that saw one of the replaced updates gets the latest.
	s = f.log.open(t.Context(), f.id(100))
	require.Empty(t, s.Resync)
	require.Equal(t, []string{"c"}, messageIDs(s.Replay))
}

func TestEventLogDoesNotKeepToolProgress(t *testing.T) {
	t.Parallel()
	f := newLogFixture(t, 16)
	f.publish(created("a"))
	f.publish(pubsub.Event[tools.ToolProgress]{Payload: tools.ToolProgress{SessionID: "s1", ToolCallID: "c1"}})
	f.publish(created("b"))
	f.waitRecorded(t, 3)

	s := f.log.open(t.Context(), f.id(0))
	require.Empty(t, s.Resync)
	require.Equal(t, []string{f.id(1), f.id(3)}, ids(s.Replay))
}

func TestEventLogReplaysOnlyPromptsStillOpen(t *testing.T) {
	t.Parallel()
	f := newLogFixture(t, 32)
	permReq := func(call string) pubsub.Event[permission.PermissionRequest] {
		return pubsub.Event[permission.PermissionRequest]{Payload: permission.PermissionRequest{ID: "r-" + call, SessionID: "s1", ToolCallID: call}}
	}
	permDone := func(call string) pubsub.Event[permission.PermissionNotification] {
		return pubsub.Event[permission.PermissionNotification]{Payload: permission.PermissionNotification{SessionID: "s1", ToolCallID: call, Granted: true}}
	}

	f.publish(permReq("seen"))                                                                                     // 1: the client saw this.
	f.publish(created("m"))                                                                                        // 2: last event the client saw.
	f.publish(permReq("resolved"))                                                                                 // 3
	f.publish(permReq("open"))                                                                                     // 4
	f.publish(permDone("resolved"))                                                                                // 5
	f.publish(permDone("seen"))                                                                                    // 6: closes a prompt the client has open.
	f.publish(pubsub.Event[question.Request]{Payload: question.Request{ID: "q1", SessionID: "s1"}})                // 7
	f.publish(pubsub.Event[question.Notification]{Payload: question.Notification{BatchID: "q1", SessionID: "s1"}}) // 8
	f.publish(pubsub.Event[question.Request]{Payload: question.Request{ID: "q2", SessionID: "s1"}})                // 9
	f.waitRecorded(t, 9)

	s := f.log.open(t.Context(), f.id(2))
	require.Empty(t, s.Resync)
	require.Equal(t, []string{f.id(4), f.id(6), f.id(9)}, ids(s.Replay),
		"the resolved prompts are gone, the open ones and the dismissal of a seen one stay")
}

func TestEventLogResetEndsStreamsAndInvalidatesIDs(t *testing.T) {
	t.Parallel()
	f := newLogFixture(t, 16)
	f.publish(created("a"))
	f.waitRecorded(t, 1)
	old := f.id(1)
	s := f.log.open(t.Context(), "")

	f.log.reset()

	select {
	case _, ok := <-s.Events:
		require.False(t, ok, "attached streams end so their clients come back")
	case <-time.After(5 * time.Second):
		t.Fatal("stream was not closed by the reset")
	}
	s = f.log.open(t.Context(), old)
	require.Equal(t, ResyncUnknownID, s.Resync)
	// The log keeps working under its new epoch.
	f.log.record(t.Context(), pubsub.Event[tea.Msg]{Payload: created("b")})
	require.Equal(t, f.log.epoch+"-1", nextLive(t, s).ID)
}

// TestEventLogMustDeliverIsKept makes sure a must-deliver event is
// delivered as one to the streams.
func TestEventLogMustDeliverIsKept(t *testing.T) {
	t.Parallel()
	f := newLogFixture(t, 16)
	s := f.log.open(t.Context(), "")
	f.broker.PublishMustDeliver(context.Background(), pubsub.UpdatedEvent, tea.Msg(created("a")))
	require.Equal(t, f.id(1), nextLive(t, s).ID)
}

func TestReplaySizeFromEnv(t *testing.T) {
	t.Setenv("CRUSH_SERVER_REPLAY_BUFFER", "")
	require.Equal(t, DefaultEventReplaySize, countFromEnv("CRUSH_SERVER_REPLAY_BUFFER", DefaultEventReplaySize))
	for in, want := range map[string]int{"0": 0, "7": 7, "-1": DefaultEventReplaySize, "many": DefaultEventReplaySize} {
		t.Setenv("CRUSH_SERVER_REPLAY_BUFFER", in)
		require.Equal(t, want, countFromEnv("CRUSH_SERVER_REPLAY_BUFFER", DefaultEventReplaySize), in)
	}
}
