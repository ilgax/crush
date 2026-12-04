package proto

// ResyncRequired is the payload of a resync_required event. The server sends
// it, once, to a client that asked to resume its event stream when it cannot:
// the client has to refetch the state it keeps (sessions, messages, pending
// prompts) before it trusts the events that follow.
type ResyncRequired struct {
	// Reason is "too_old" when the events the client missed are no longer
	// buffered, or "unknown_id" when the ID it sent is not one this server
	// gave out (another server run, or a malformed ID).
	Reason string `json:"reason"`
}
