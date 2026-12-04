package server

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/crush/internal/message"
	"github.com/charmbracelet/crush/internal/pubsub"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// rawSSE is an event stream read block by block, exactly as it came off the
// wire.
type rawSSE struct {
	blocks chan string
}

// openRawSSE opens the workspace's event stream and returns its blocks (the
// text between blank lines) as they arrive. The channel closes when the
// stream ends.
func (h *e2eHarness) openRawSSE(t *testing.T, workspaceID string) *rawSSE {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	q := url.Values{"client_id": []string{uuid.New().String()}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		h.httpSrv.URL+"/v1/workspaces/"+workspaceID+"/events?"+q.Encode(), nil)
	require.NoError(t, err)
	resp, err := h.httpSrv.Client().Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	s := &rawSSE{blocks: make(chan string, 4096)}
	h.sseWG.Go(func() {
		defer resp.Body.Close()
		defer close(s.blocks)
		r := bufio.NewReader(resp.Body)
		var block strings.Builder
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if line == "\n" {
				s.blocks <- block.String()
				block.Reset()
				continue
			}
			block.WriteString(line)
		}
	})
	t.Cleanup(cancel)
	return s
}

func (s *rawSSE) next(t *testing.T, timeout time.Duration) (string, bool) {
	t.Helper()
	select {
	case b, ok := <-s.blocks:
		return b, ok
	case <-time.After(timeout):
		return "", false
	}
}

func TestSSEKeepaliveSentOnIdleStream(t *testing.T) {
	t.Parallel()
	h := newE2EHarness(t)
	h.srv.keepalive = 20 * time.Millisecond

	s := h.openRawSSE(t, h.workspace.ID)
	// The host theme and client session replays come first; skip to the
	// first keepalive.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case b := <-s.blocks:
			if b == ": keepalive\n" {
				return
			}
		case <-deadline:
			t.Fatal("no keepalive on an idle stream")
		}
	}
}

func TestSSEKeepaliveDisabled(t *testing.T) {
	t.Parallel()
	h := newE2EHarness(t)
	h.srv.keepalive = 0

	s := h.openRawSSE(t, h.workspace.ID)
	// Drain whatever the stream replays on connect, then expect silence.
	for {
		b, ok := s.next(t, 300*time.Millisecond)
		if !ok {
			return
		}
		require.NotContains(t, b, "keepalive")
	}
}

// TestSSEKeepaliveDoesNotSplitEvents publishes events while keepalives fire
// as fast as possible and checks that every block on the wire is either
// one whole data line or one whole comment.
func TestSSEKeepaliveDoesNotSplitEvents(t *testing.T) {
	t.Parallel()
	h := newE2EHarness(t)
	h.srv.keepalive = time.Millisecond

	s := h.openRawSSE(t, h.workspace.ID)
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 200 {
			h.app.SendEvent(pubsub.Event[message.Message]{
				Type:    pubsub.UpdatedEvent,
				Payload: message.Message{ID: fmt.Sprintf("m-%d", i), SessionID: "s", Role: message.Assistant},
			})
			time.Sleep(time.Millisecond)
		}
	})

	var events, comments int
	deadline := time.After(10 * time.Second)
	for events < 200 {
		select {
		case b := <-s.blocks:
			switch {
			case b == ": keepalive\n":
				comments++
			case strings.HasPrefix(b, "data: {") && strings.Count(b, "\n") == 1 && strings.HasSuffix(b, "}\n"):
				if strings.Contains(b, `"id":"m-`) {
					events++
				}
			default:
				t.Fatalf("malformed block on the stream: %q", b)
			}
		case <-deadline:
			t.Fatalf("timed out after %d events", events)
		}
	}
	wg.Wait()
	require.Positive(t, comments)
}

func TestKeepaliveFromEnv(t *testing.T) {
	t.Setenv("CRUSH_SERVER_KEEPALIVE", "")
	require.Equal(t, DefaultKeepalive, keepaliveFromEnv())
	t.Setenv("CRUSH_SERVER_KEEPALIVE", "3")
	require.Equal(t, 3*time.Second, keepaliveFromEnv())
	t.Setenv("CRUSH_SERVER_KEEPALIVE", "0")
	require.Zero(t, keepaliveFromEnv())
	t.Setenv("CRUSH_SERVER_KEEPALIVE", "-1")
	require.Equal(t, DefaultKeepalive, keepaliveFromEnv())
	t.Setenv("CRUSH_SERVER_KEEPALIVE", "soon")
	require.Equal(t, DefaultKeepalive, keepaliveFromEnv())
}
