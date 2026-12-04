package server

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/crush/internal/backend"
	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/permission"
	"github.com/charmbracelet/crush/internal/proto"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// sseFrame is one event as it came off the wire.
type sseFrame struct {
	ID      string
	Type    string
	Payload json.RawMessage
}

// messageID returns the ID of the message a message event carries.
func (f sseFrame) messageID(t *testing.T) string {
	t.Helper()
	require.Equal(t, pubsub.PayloadTypeMessage, f.Type)
	var ev pubsub.Event[proto.Message]
	require.NoError(t, json.Unmarshal(f.Payload, &ev))
	return ev.Payload.ID
}

// resumeStream is an event stream opened with an optional last event ID.
type resumeStream struct {
	frames chan sseFrame
	cancel context.CancelFunc
}

// openResumable opens the workspace's event stream for clientID. lastID is
// sent as Last-Event-ID, or as the last_event_id query parameter when
// viaQuery is set.
func (h *e2eHarness) openResumable(t *testing.T, workspaceID, clientID, lastID string, viaQuery bool) *resumeStream {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	q := url.Values{"client_id": []string{clientID}}
	if viaQuery && lastID != "" {
		q.Set("last_event_id", lastID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		h.httpSrv.URL+"/v1/workspaces/"+workspaceID+"/events?"+q.Encode(), nil)
	require.NoError(t, err)
	if !viaQuery && lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := h.httpSrv.Client().Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	s := &resumeStream{frames: make(chan sseFrame, 4096), cancel: cancel}
	h.sseWG.Go(func() {
		defer resp.Body.Close()
		defer close(s.frames)
		r := bufio.NewReader(resp.Body)
		var cur sseFrame
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\n")
			switch {
			case line == "":
				if cur.Type != "" {
					s.frames <- cur
				}
				cur = sseFrame{}
			case strings.HasPrefix(line, "id: "):
				cur.ID = strings.TrimPrefix(line, "id: ")
			case strings.HasPrefix(line, "data: "):
				var p pubsub.Payload
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &p) == nil {
					cur.Type, cur.Payload = p.Type, p.Payload
				}
			}
		}
	})
	return s
}

// next returns the next frame of the given type that carries an ID, or of
// the resync type, skipping the replays every stream starts with.
func (s *resumeStream) next(t *testing.T) sseFrame {
	t.Helper()
	for {
		select {
		case f, ok := <-s.frames:
			require.True(t, ok, "stream closed")
			if f.ID != "" || f.Type == pubsub.PayloadTypeResyncRequired {
				return f
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for an event")
		}
	}
}

// expectQuiet fails if the stream delivers an identified frame soon.
func (s *resumeStream) expectQuiet(t *testing.T) {
	t.Helper()
	deadline := time.After(150 * time.Millisecond)
	for {
		select {
		case f := <-s.frames:
			if f.ID != "" || f.Type == pubsub.PayloadTypeResyncRequired {
				t.Fatalf("unexpected %s event %s", f.Type, f.ID)
			}
		case <-deadline:
			return
		}
	}
}

func (h *e2eHarness) sendMessage(id string) {
	h.app.SendEvent(pubsub.Event[message.Message]{
		Type:    pubsub.CreatedEvent,
		Payload: message.Message{ID: id, SessionID: "s", Role: message.Assistant},
	})
}

// connect opens a stream for a new client and waits until it is attached.
func (h *e2eHarness) connect(t *testing.T) (*resumeStream, string) {
	t.Helper()
	cid := uuid.New().String()
	before := backendStreams(h)
	s := h.openResumable(t, h.workspace.ID, cid, "", false)
	h.waitForAttached(t, before+1)
	return s, cid
}

func TestSSEEventsCarryIncreasingIDs(t *testing.T) {
	t.Parallel()
	h := newE2EHarness(t)
	s, _ := h.connect(t)
	for i := range 5 {
		h.sendMessage(fmt.Sprintf("m%d", i))
	}
	prev := uint64(0)
	epoch := ""
	for i := range 5 {
		f := s.next(t)
		require.Equal(t, fmt.Sprintf("m%d", i), f.messageID(t))
		e, n, ok := strings.Cut(f.ID, "-")
		require.True(t, ok, f.ID)
		if epoch == "" {
			epoch = e
		}
		require.Equal(t, epoch, e)
		num := parseUint(t, n)
		require.Greater(t, num, prev)
		prev = num
	}
}

func TestSSEFreshConnectDoesNotReplayOrResync(t *testing.T) {
	t.Parallel()
	h := newE2EHarness(t)
	s, _ := h.connect(t)
	h.sendMessage("old")
	require.Equal(t, "old", s.next(t).messageID(t))

	fresh := h.openResumable(t, h.workspace.ID, uuid.New().String(), "", false)
	h.waitForAttached(t, 2)
	fresh.expectQuiet(t)
}

func TestSSEResumeReplaysMissedEvents(t *testing.T) {
	t.Parallel()
	for _, viaQuery := range []bool{false, true} {
		t.Run(fmt.Sprintf("query=%v", viaQuery), func(t *testing.T) {
			t.Parallel()
			h := newE2EHarness(t)
			holder, _ := h.connect(t)
			s, cid := h.connect(t)
			h.sendMessage("a")
			h.sendMessage("b")
			require.Equal(t, "a", s.next(t).messageID(t))
			last := s.next(t)
			require.Equal(t, "b", last.messageID(t))
			require.Equal(t, "a", holder.next(t).messageID(t))
			s.cancel()

			// Published while the client is away.
			h.sendMessage("c")
			h.sendMessage("d")
			require.Equal(t, "b", holder.next(t).messageID(t))
			require.Equal(t, "c", holder.next(t).messageID(t))
			require.Equal(t, "d", holder.next(t).messageID(t))

			back := h.openResumable(t, h.workspace.ID, cid, last.ID, viaQuery)
			h.sendMessage("e")
			for _, want := range []string{"c", "d", "e"} {
				require.Equal(t, want, back.next(t).messageID(t))
			}
			back.expectQuiet(t)
		})
	}
}

// TestSSEResumeUnderConcurrentPublish drops and resumes a stream over and
// over while events are published, and checks that the client sees every
// event exactly once and in order.
func TestSSEResumeUnderConcurrentPublish(t *testing.T) {
	t.Parallel()
	h := newE2EHarness(t)
	const total = 400
	s, cid := h.connect(t)

	go func() {
		for i := range total {
			h.sendMessage(fmt.Sprintf("m%04d", i))
			if i%10 == 0 {
				time.Sleep(time.Millisecond)
			}
		}
	}()

	var got []string
	last := ""
	for len(got) < total {
		take := 7 + len(got)%23
		for range take {
			if len(got) == total {
				break
			}
			f := s.next(t)
			if f.Type == pubsub.PayloadTypeResyncRequired {
				t.Fatalf("unexpected resync: %s", f.Payload)
			}
			got = append(got, f.messageID(t))
			last = f.ID
		}
		if len(got) == total {
			break
		}
		s.cancel()
		s = h.openResumable(t, h.workspace.ID, cid, last, len(got)%2 == 0)
	}

	want := make([]string, total)
	for i := range want {
		want[i] = fmt.Sprintf("m%04d", i)
	}
	require.Equal(t, want, got)
}

func TestSSEResumeTooOldAsksToRefetch(t *testing.T) {
	t.Parallel()
	h := newE2EHarness(t)
	h.backend.SetEventReplaySize(3)
	holder, _ := h.connect(t)
	s, cid := h.connect(t)
	h.sendMessage("a")
	first := s.next(t)
	s.cancel()
	for _, id := range []string{"b", "c", "d", "e", "f"} {
		h.sendMessage(id)
	}
	for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
		require.Equal(t, id, holder.next(t).messageID(t))
	}

	back := h.openResumable(t, h.workspace.ID, cid, first.ID, false)
	f := back.next(t)
	require.Equal(t, pubsub.PayloadTypeResyncRequired, f.Type)
	require.Empty(t, f.ID, "resync_required must not move the client's last event ID")
	require.JSONEq(t, `{"reason":"too_old"}`, string(f.Payload))

	// The stream carries on with live events, with nothing replayed.
	h.sendMessage("g")
	require.Equal(t, "g", back.next(t).messageID(t))
}

func TestSSEResumeFromOtherServerRunAsksToRefetch(t *testing.T) {
	t.Parallel()
	h := newE2EHarness(t)
	s, _ := h.connect(t)
	h.sendMessage("a")
	first := s.next(t)
	_, n, _ := strings.Cut(first.ID, "-")

	for _, id := range []string{"0123456789ab-" + n, "not-an-id", first.ID + "0"} {
		back := h.openResumable(t, h.workspace.ID, uuid.New().String(), id, false)
		f := back.next(t)
		require.Equal(t, pubsub.PayloadTypeResyncRequired, f.Type, id)
		require.JSONEq(t, `{"reason":"unknown_id"}`, string(f.Payload), id)
		back.cancel()
	}
}

// TestSSEReplayRespectsSessionScoping checks that replayed prompts reach
// only the clients viewing their session, that a prompt which was resolved
// while the client was away is not replayed at all, and that a client that
// never reported a session gets no prompts from a replay.
func TestSSEReplayRespectsSessionScoping(t *testing.T) {
	t.Parallel()
	h := newE2EHarness(t)
	ctx := t.Context()
	holder, _ := h.connect(t)
	a, cidA := h.connect(t)
	b, cidB := h.connect(t)
	_, cidNew := h.connect(t)
	h.setCurrentSession(t, ctx, h.workspace.ID, cidA, "sA")
	h.setCurrentSession(t, ctx, h.workspace.ID, cidB, "sB")

	h.sendMessage("before")
	require.Equal(t, "before", holder.next(t).messageID(t))
	lastA := a.next(t)
	lastB := b.next(t)
	a.cancel()
	b.cancel()

	req := func(session, call string) {
		h.app.SendEvent(pubsub.Event[permission.PermissionRequest]{
			Type:    pubsub.CreatedEvent,
			Payload: permission.PermissionRequest{ID: "r-" + call, SessionID: session, ToolCallID: call, ToolName: "bash"},
		})
	}
	req("sA", "a-open")
	req("sA", "a-done")
	h.app.SendEvent(pubsub.Event[permission.PermissionNotification]{
		Type:    pubsub.CreatedEvent,
		Payload: permission.PermissionNotification{SessionID: "sA", ToolCallID: "a-done", Granted: true},
	})
	req("sB", "b-open")
	h.sendMessage("after")
	for range 5 {
		holder.next(t)
	}

	kinds := func(s *resumeStream) []string {
		var out []string
		for {
			f := s.next(t)
			switch f.Type {
			case pubsub.PayloadTypePermissionRequest:
				var ev pubsub.Event[proto.PermissionRequest]
				require.NoError(t, json.Unmarshal(f.Payload, &ev))
				out = append(out, ev.Payload.ToolCallID)
			case pubsub.PayloadTypeMessage:
				out = append(out, f.messageID(t))
				return out
			default:
				out = append(out, f.Type)
			}
		}
	}

	backA := h.openResumable(t, h.workspace.ID, cidA, lastA.ID, false)
	require.Equal(t, []string{"a-open", "after"}, kinds(backA),
		"A sees its open prompt, not the resolved one and not B's")

	backB := h.openResumable(t, h.workspace.ID, cidB, lastB.ID, false)
	require.Equal(t, []string{"b-open", "after"}, kinds(backB))

	// A client that never reported a session resumes without any prompt.
	backNew := h.openResumable(t, h.workspace.ID, cidNew, lastA.ID, false)
	require.Equal(t, []string{"after"}, kinds(backNew))
}

func parseUint(t *testing.T, s string) uint64 {
	t.Helper()
	var n uint64
	_, err := fmt.Sscanf(s, "%d", &n)
	require.NoError(t, err)
	return n
}

func backendStreams(h *e2eHarness) int {
	return backend.WorkspaceLiveStreamCountForTest(h.workspace)
}
