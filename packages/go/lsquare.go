// Package lsquare sends LSquare what an MCP server's tools were called with and what they
// returned, and an agent's turns, redacted in the app before anything leaves it.
//
// Make one client, and hand it to the wrapper for your MCP server (package lsquaremcp, for the
// official Go SDK):
//
//	client := lsquare.New(lsquare.Options{APIKey: os.Getenv("LSQUARE_API_KEY")})
//	defer client.Shutdown(context.Background())
//	lsquaremcp.Instrument(server, client, nil)
//
// An agent records its turns with Capture:
//
//	client.Capture(ctx, lsquare.Turn{UserID: userID, ConversationID: conversationID, Question: question, Answer: answer})
//
// The client never returns an error and never panics into the app: a problem drops an event and
// is reported to Options.OnError, or logged.
package lsquare

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/core"
)

// Version is this SDK's version, sent with every event.
const Version = "0.1.0-beta.4"

// DefaultEndpoint is where events go unless Options.Endpoint or LSQUARE_ENDPOINT says otherwise.
const DefaultEndpoint = "https://ingest.lsquare.io"

// A Pattern is one of the built-in redaction patterns.
type Pattern string

const (
	// Email addresses, also URL-encoded.
	Email Pattern = "email"
	// Phone numbers: international with a leading +, or in a US format.
	Phone Pattern = "phone"
	// Card numbers that pass the Luhn check.
	Card Pattern = "card"
	// Keys and tokens of known formats, credentials in URLs, private keys, and the values under
	// secret key names such as password.
	Secret Pattern = "secret"
	// IPv4 and IPv6 addresses.
	IP Pattern = "ip"
)

// AllPatterns returns every built-in pattern: as Options.SkipRedaction, it turns built-in
// redaction off.
func AllPatterns() []Pattern { return []Pattern{Email, Phone, Card, Secret, IP} }

// DryRun says whether the client sends events.
type DryRun int

const (
	// DryRunFromEnv is the default: a dry run when LSQUARE_DRY_RUN is 1 or true.
	DryRunFromEnv DryRun = iota
	// DryRunOn runs the whole pipeline and sends nothing: each event is logged as one line with
	// its fields and size, never its content.
	DryRunOn
	// DryRunOff sends events, whatever LSQUARE_DRY_RUN says.
	DryRunOff
)

// Logger is where the client writes its warnings and its dry run lines. Each call gets one line.
type Logger interface {
	Info(message string)
	Warn(message string)
}

// Options configures a client. The zero value of each field is its default.
type Options struct {
	// APIKey is the LSquare project's API key. Without it, outside a dry run, the client is
	// disabled: it records nothing, and says so once.
	APIKey string
	// Endpoint is the base URL of the ingestion. It defaults to LSQUARE_ENDPOINT, then
	// DefaultEndpoint. It must use https, or http for localhost.
	Endpoint string
	// DryRun runs the whole pipeline but sends nothing, and needs no API key. It defaults to
	// LSQUARE_DRY_RUN, on when that is 1 or true.
	DryRun DryRun

	// FlushTimeout is how long Flush waits when its context has no deadline: 2 seconds by default.
	// Negative: it doesn't wait. Shutdown waits 5 seconds, or this when it is longer. It is also
	// how long a reply waits for its call's event at most, from when the tool returns, with
	// lsquaremcp's FlushBeforeReply or a Flush inside the tool.
	FlushTimeout time.Duration

	// BeforeSend gets every event the client takes (not one dropped before: an invalid ID, a full
	// queue, a daily limit, or its own deadline passing while it waited for a free hook), before
	// built-in redaction and sending. It may change the event and
	// return it, or return nil to drop it. What it returns is checked, shortened and redacted
	// like the app's own data, and is what is sent: an input, result or description it adds is
	// sent though the wrapper's own options left it out. An error or a panic drops the event.
	// ctx is done at the hook's deadline.
	BeforeSend func(ctx context.Context, event *Event) (*Event, error)
	// BeforeSendTimeout is the hook's deadline, counted from when the event was recorded. It
	// defaults to FlushTimeout, or 2 seconds when that is negative.
	BeforeSendTimeout time.Duration
	// MaxConcurrentHooks is how many BeforeSend calls, and how many Identify calls, run at once:
	// 16 by default. Tool lists take at most half of the Identify calls, so calls always have some.
	MaxConcurrentHooks int
	// BatchInterval is how long a partial batch waits, 5 seconds by default.
	// A negative duration sends ready events without waiting.
	BatchInterval time.Duration
	// MaxConcurrentRequests is how many requests to LSquare are in flight at once: 4 by default.
	// Other events wait, and go in batches. A request still unanswered at RequestTimeout is
	// given up and no longer counts, though a transport that ignores its context may still be
	// working on it.
	MaxConcurrentRequests int

	// SkipRedaction turns built-in patterns off. AllPatterns() turns built-in redaction off.
	SkipRedaction []Pattern
	// RedactKeys are more key names whose values are replaced whole, as for password: matched
	// lowercased, stripped to a-z0-9, by their end, so "name" also covers firstName (and fileName).
	RedactKeys []string

	// OnError is told of the events dropped, failed or still pending, with the event when it
	// was already redacted. It is called from the client's own goroutine, one call at a time, and
	// about 100 times a second at most (100 at once, then 100 a second, and 100 waiting for it):
	// Error.Suppressed counts the reports left out since the last one.
	// Without it, problems are logged, at most one line a minute.
	OnError func(err *Error, event *Event)
	// Logger defaults to standard error, so a stdio server's standard output stays clean.
	Logger Logger

	// MaxQueueEvents is how many events are held at once, waiting to be sent or in a request, with
	// the calls whose events are still being built: 10,000 by default. Past it, the oldest events
	// are dropped and reported as queue_full: first those not yet in a request, and never one
	// that is inside BeforeSend.
	MaxQueueEvents int
	// MaxQueueBytes is their size together: 10 MB by default. An event counts as its JSON, a call
	// still being built as its arguments, its result and the turn captured inside it. A call that
	// holds more than this by itself is not recorded.
	MaxQueueBytes int

	// The limits below are mostly for tests.

	// MaxEventBytes is the largest event sent: 256 KB by default, which is the ingestion's limit,
	// and never more. An event of limited diagnostics, which is a few hundred bytes, is sent
	// whatever this says.
	MaxEventBytes int
	// MaxAttempts counts the initial send and retries after network errors or 5xx responses. Defaults to 5.
	MaxAttempts int
	// RequestTimeout is how long one request may take: 10 seconds by default.
	RequestTimeout time.Duration
	// HTTPClient sends the requests, through a copy of it: redirects are never followed, whatever
	// its own policy, and its cookie jar isn't used. When nil and http.DefaultTransport is an
	// *http.Transport, New clones it so idle connections per host match MaxConcurrentRequests,
	// and Shutdown closes those idle connections.
	HTTPClient *http.Client
}

// FlushResult counts what became of the events a Flush or Shutdown waited for.
type FlushResult struct {
	// Sent and acknowledged by LSquare.
	Sent int
	// Completed without sending: a dry run, or BeforeSend returned nil.
	Skipped int
	// Dropped: see OnError for why.
	Failed int
	// Still waiting or in flight when it returned.
	Pending int
}

// An ErrorCode says why an event was dropped, failed or is still pending.
type ErrorCode string

const (
	// An ID that isn't a non-empty string of at most 512 bytes without NUL.
	CodeInvalidID ErrorCode = "invalid_id"
	// The event is larger than MaxEventBytes even without its largest parts, or its metadata is
	// larger than an event can carry.
	CodeTooLarge ErrorCode = "too_large"
	// The queue is full: the event, or an older one, was dropped.
	CodeQueueFull ErrorCode = "queue_full"
	// BeforeSend returned an error or panicked.
	CodeHookFailed ErrorCode = "hook_failed"
	// BeforeSend didn't finish by its deadline.
	CodeHookTimeout ErrorCode = "hook_timeout"
	// Building or redacting the event failed: it was dropped, never sent unredacted.
	CodeRedactionFailed ErrorCode = "redaction_failed"
	// The request failed, or LSquare answered with an error, after every attempt.
	CodeSendFailed ErrorCode = "send_failed"
	// LSquare rejected the event.
	CodeRejected ErrorCode = "rejected"
	// The project's daily limit was reached: events are dropped until ResetsAt.
	CodeQuotaExceeded ErrorCode = "quota_exceeded"
	// Sending resumed after a daily limit: Count events were dropped meanwhile.
	CodeQuotaDropped ErrorCode = "quota_dropped"
	// Still pending when Flush returned.
	CodePendingAfterFlush ErrorCode = "pending_after_flush"
	// Identify failed: the call was sent as limited diagnostics, or with the IDs of the turn
	// captured inside it, as the message says.
	CodeIdentifyFailed ErrorCode = "identify_failed"
	// Dropped by Shutdown, or recorded after it.
	CodeShutdown ErrorCode = "shutdown"
	// A bug in the SDK: the event was dropped.
	CodeInternal ErrorCode = "internal_error"
)

// Error is what OnError gets. Its message never contains event content.
type Error struct {
	Code    ErrorCode
	Message string
	// EventID is the event it is about, when it is about one.
	EventID string
	// Paths are the fields at fault, for invalid_id and too_large.
	Paths []string
	// Status is the HTTP status, when the error comes from a response.
	Status int
	// ResetsAt is when the daily limit resets, for quota_exceeded.
	ResetsAt string
	// Count is how many events were dropped, for quota_dropped.
	Count int
	// Suppressed is how many reports the rate limit dropped since the last one delivered.
	Suppressed int
}

func (e *Error) Error() string { return "lsquare: " + string(e.Code) + ": " + e.Message }

// Event is an event, as BeforeSend and OnError get it: a tool call's, a turn's, or what a server's
// tool list says, which is that an organization connected, or the tools listed.
//
// For a tool call, BeforeSend may change Intent, ToolDescription, ServerInstructions, Client,
// Server, UserAgent, ProtocolVersion, Input, InputNames, UndeclaredInputs, EmptyResult, Result, Error,
// Agent and Metadata. For a turn, it may change what Turn says (all of it but its IDs) and Metadata; for
// a connection, Client, Server and ProtocolVersion; for a list of tools, Server and Tools. The other
// fields say which event this is and how it went: changes to them are ignored.
type Event struct {
	// EventID is the event's ID: a call's, or a turn's, made from its conversation and turn IDs
	// when it has both. A connection's is made from its organization, its server's name and its day,
	// and a list of tools' from the server, the day and the tools: every process gives them the same.
	EventID string
	// Kind is "tool_call", "turn", "connection" (an organization's app asked a server for its
	// tools) or "tools" (the tools a server listed).
	Kind string
	// CapturedAt is when the call arrived, the turn was captured or the tools were listed, in UTC,
	// as RFC 3339 with milliseconds.
	CapturedAt string
	CallID     string
	ToolName   string
	// OrgID, UserID and ConversationID are a call's Identify returned, with those of the turn
	// captured inside the call winning, or a turn's own. A connection has only its OrgID, and a
	// list of tools none of them.
	OrgID          string
	UserID         string
	ConversationID string
	// Status is "completed" or "error".
	Status string
	// DurationMs is how long the call took, from its arrival until the tool returned: a reply
	// that waits for the event isn't counted.
	DurationMs float64
	// LimitedDiagnostics is set when Identify failed and no turn captured inside the call gave the
	// IDs it needed: the event is then sent with only its tool's name, status, duration and error
	// category. BeforeSend still gets the whole event, and what it changes in the content is left
	// out with the rest.
	LimitedDiagnostics bool
	// Round is "input_required" for a call that asked the client for input, "continuation" for
	// the call that brought it, and empty for a call of one round.
	Round string
	// SessionID is the task the call belongs to, with the extras, and SessionSource where the ID
	// came from: "sent" by the agent, "issued" with this call, or "protocol", the calling app's
	// conversation's or the connection's, as a hash. One sent or issued is as the agent has it, or,
	// where Identify gave an OrgID or a UserID, a hash of it with both.
	SessionID     string
	SessionSource string
	// Extra is "missing_tools" for a call to the wrapper's own get_more_tools tool.
	Extra string

	// Intent is why the agent made the call, as it said in the intent input, cut at 500
	// characters. Empty: the event has none, so BeforeSend takes it out by clearing it.
	Intent string
	// ToolDescription is the tool's description as agents were listed it, cut at 1,000 characters.
	ToolDescription string
	// ServerInstructions is the server's instructions as it gives them to clients, cut at 2,000
	// characters. Empty: the event has none, so BeforeSend takes them out by clearing it, and
	// can't send an empty text in their place. The same goes for ToolDescription.
	ServerInstructions string
	// Client and Server are what the calling app and the server call themselves.
	Client *Named
	Server *Named
	// UserAgent is the HTTP request's User-Agent, cut at 200 characters: what sent the call, for a
	// client that gave no name. It can be an HTTP library's, so it never fills Client. Clearing it
	// in BeforeSend takes it out.
	UserAgent       string
	ProtocolVersion string
	// Input is the call's arguments, as JSON; nil when inputs aren't recorded for the tool.
	Input json.RawMessage
	// InputNames are the names of the parameters the call passed, of those the tool declares,
	// whether or not inputs are recorded: never a value. Nil when the tool's parameters aren't
	// known; empty for a call that passed none of them.
	InputNames []string
	// UndeclaredInputs is how many it passed that the tool doesn't declare: what an agent called
	// them isn't recorded.
	UndeclaredInputs int
	// EmptyResult is whether a completed call's result held nothing, as [] or
	// {"orders":[],"total":0} do, whether or not results are recorded. Nil for any other call.
	EmptyResult *bool
	// Result is what the tool returned; nil when results aren't recorded for the tool.
	Result *Result
	// Error says how the call failed; nil when it completed.
	Error *CallError
	// Metadata is a call's Identify returned, merged with that of the turn captured inside the
	// call, or a turn's own: strings, numbers, booleans and nil.
	Metadata map[string]any

	// Turn is a turn event's turn, what Capture was given as shaped for the event; nil on a tool
	// call's. BeforeSend changes the turn's status, error and the rest of what it says here: on a
	// turn's event Error is nil and Status a copy, and its metadata is Metadata. Its IDs are the
	// event's: changes to them are ignored.
	Turn *Turn
	// Agent is a tool call's agent part, the turn captured inside the call, as shaped for the
	// event; nil without one. BeforeSend may change it, or remove it by setting it to nil: what it
	// says, not its turn ID. TurnRef is the call's reference to that turn, which it may not.
	Agent   *Turn
	TurnRef string

	// Tools are the tools a "tools" event says the server listed: a long list takes several events.
	Tools []ToolDefinition

	// Redactions counts the replacements built-in redaction made, per pattern: only on an event
	// OnError gets, since BeforeSend runs before redaction.
	Redactions map[Pattern]int
	// Dropped lists the values the SDK removed: path to reason.
	Dropped map[string]string
	// Truncated lists the fields shortened, or left out for size.
	Truncated []string

	// The order Metadata had in the event, for a hook that returns it changed or not.
	metadataOrder []string
}

// ToolDefinition is a tool as its server lists it to agents.
type ToolDefinition struct {
	Name string
	// Title and Description are the tool's texts, cut at 300 and 1,000 characters: empty where
	// descriptions are off for the tool.
	Title       string
	Description string
	// Parameters are what the tool's input schema declares, in its order: nil where the schema
	// doesn't say, empty for a tool that takes none.
	Parameters  []ToolParameter
	Annotations ToolAnnotations
}

// ToolParameter is one parameter of a tool, as its input schema declares it, without any of the
// values the schema holds.
type ToolParameter struct {
	Name string
	// Type is JSON Schema's type, or several joined by "|"; Items is the type of an array's items.
	Type     string
	Items    string
	Required bool
	// Format is such as "date-time" or "email".
	Format string
	// EnumCount is how many values it accepts, where the schema lists them: the values themselves
	// are never recorded.
	EnumCount int
	// Description is cut at 300 characters: empty where descriptions are off for the tool.
	Description string
}

// ToolAnnotations are MCP's hints on what a tool does, as the server lists them: nil for one it
// doesn't give, and for a ReadOnlyHint or IdempotentHint that is false, which means the same.
type ToolAnnotations struct {
	ReadOnlyHint    *bool
	DestructiveHint *bool
	IdempotentHint  *bool
	OpenWorldHint   *bool
}

// Named is a name and version, as clients and servers give them.
type Named struct {
	Name    string
	Version string
}

// Result is a tool's result, without anything binary: files are only their size.
type Result struct {
	// Content is the result's blocks. A result with an empty list of them and one with no list
	// are different events: nil is the second.
	Content []Block
	// StructuredContent is the result's structured content, as JSON; nil when it had none.
	StructuredContent json.RawMessage
	IsError           bool
}

// Block is one block of a result. A field a block doesn't have is nil.
type Block struct {
	// Type is "text", "image", "audio", "resource_link", "resource", or another kind, which keeps
	// only its type.
	Type string
	// Text is a text block's text, or an embedded text resource's.
	Text     *string
	URI      *string
	Name     *string
	MIMEType *string
	// Bytes is the size of an image, an audio clip or a binary resource: its data is never kept.
	Bytes *int64
}

// CallError says how a call failed.
type CallError struct {
	// Message is the error's text: recorded only when both inputs and results are recorded for the
	// tool, since it can quote either. A cancelled call's is the SDK's own sentence, always there.
	Message string
	// The event had a message, and it was empty: kept through a hook that leaves it so.
	emptyMessage bool
	// Type is the name of the Go type of an error the handler returned, when its type has a
	// name, and "panic" for a handler that panicked.
	Type string
	// Code is a JSON-RPC error's code, a float64, or nil when the error has none. BeforeSend may
	// set a number or a string.
	Code any
	// Category is "thrown", "tool_error", "protocol" or "timeout". BeforeSend can't change it.
	Category string
}

func corePatterns(skip []Pattern) []core.Pattern {
	out := make([]core.Pattern, len(skip))
	for i, pattern := range skip {
		out[i] = core.Pattern(pattern)
	}
	return core.ResolvePatterns(out)
}
