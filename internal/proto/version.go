package proto

import "slices"

// APIVersion is the version of the client/server API. It starts at 1 and is
// bumped only when a change breaks existing clients, such as removing or
// renaming a route, a field, or an event type, or changing what one means.
// Adding a route, field, event, or [Capability] is not a breaking change.
const APIVersion = 1

// Capability names an optional feature a server supports. Clients
// feature-detect by looking for the name in [VersionInfo.Capabilities]
// instead of comparing Crush versions.
type Capability string

// Capabilities the server can advertise. To advertise a new feature, add a
// constant here and list it in [Capabilities].
const (
	// CapabilityAutoApprove is the per-session auto-approve endpoint.
	CapabilityAutoApprove Capability = "auto_approve"
	// CapabilityBackgroundJobs is the list of a session's running
	// background jobs.
	CapabilityBackgroundJobs Capability = "background_jobs"
	// CapabilityHostContext is the host-context endpoints, which carry
	// what the user has open in the host.
	CapabilityHostContext Capability = "host_context"
	// CapabilityHostTheme is the host theme endpoints and event.
	CapabilityHostTheme Capability = "host_theme"
	// CapabilityPermissionMode is the endpoint that sets a workspace's
	// permission mode.
	CapabilityPermissionMode Capability = "permission_mode"
	// CapabilityPinentry is GPG passphrase prompts answered by the client.
	CapabilityPinentry Capability = "pinentry"
	// CapabilityQuestions is question batches answered by the client.
	CapabilityQuestions Capability = "questions"
	// CapabilitySSE is the server-sent events stream of a workspace.
	CapabilitySSE Capability = "sse"
	// CapabilitySSHPrompts is SSH credential prompts answered by the
	// client.
	CapabilitySSHPrompts Capability = "ssh_prompts"
)

// Capabilities returns the capabilities this build of the server supports,
// sorted and without duplicates.
func Capabilities() []Capability {
	caps := []Capability{
		CapabilityAutoApprove,
		CapabilityBackgroundJobs,
		CapabilityHostContext,
		CapabilityHostTheme,
		CapabilityPermissionMode,
		CapabilityPinentry,
		CapabilityQuestions,
		CapabilitySSE,
		CapabilitySSHPrompts,
	}
	slices.Sort(caps)
	return slices.Compact(caps)
}

// VersionInfo represents version information about the server.
//
// APIVersion and Capabilities are absent from servers that predate them. A
// client that gets zero for APIVersion and no capabilities should assume the
// oldest API and fall back on [VersionInfo.Version].
type VersionInfo struct {
	Version      string       `json:"version"`
	Commit       string       `json:"commit"`
	BuildID      string       `json:"build_id"`
	GoVersion    string       `json:"go_version"`
	Platform     string       `json:"platform"`
	APIVersion   int          `json:"api_version"`
	Capabilities []Capability `json:"capabilities"`
}

// Has reports whether the server advertises capability c.
func (v VersionInfo) Has(c Capability) bool {
	return slices.Contains(v.Capabilities, c)
}
