// Package lsquaremcp records every tool call of a server built with the official Go MCP SDK
// (github.com/modelcontextprotocol/go-sdk).
//
//	server := mcp.NewServer(&mcp.Implementation{Name: "orders", Version: "1.0.0"}, nil)
//	client := lsquare.New(lsquare.Options{APIKey: os.Getenv("LSQUARE_KEY")})
//	defer client.Shutdown(context.Background())
//	lsquaremcp.Instrument(server, client, &lsquaremcp.Options{
//		Identify: func(ctx context.Context, call lsquaremcp.Call) (*lsquaremcp.Identity, error) {
//			if call.TokenInfo == nil {
//				return nil, nil
//			}
//			return &lsquaremcp.Identity{UserID: call.TokenInfo.UserID}, nil
//		},
//	})
//
// Each call that reaches the middleware becomes one event: the tool and its description, the
// server's instructions, the arguments, the result, how it ended and how long it took, and who
// it was for. A tools/list gives events of its own, unless Options.Discovery is Off: that an
// organization connected, and the tools as listed, never a value their schemas hold. The tool runs
// unchanged, and its reply or error goes back as it came, but for what the extras do (see Extras):
// a tool whose listed schema refuses the inputs it doesn't name takes two more, session_id and
// intent, which never reach its handler, and its result may end with a line giving the agent a
// task ID. Before the tool, the wrapper reads the
// call (its tool, the calling app, the protocol version), copies its arguments when they are
// recorded or may have to be taken out of a failure's text (see Options.Errors), and asks the
// Choice functions; as the tool returns, it reads how the call ended and
// notes what the result holds, without waiting on anything; the event is built from there, in a
// goroutine of its own, which may end before or after the reply reaches the client. Whatever
// fails in recording only drops the event.
//
// To read a failed call, the wrapper reads a *jsonrpc.Error by its fields; of any other error it
// calls the Error method once (when its text is recorded) and errors.As, as the MCP SDK itself
// does afterwards to write the reply. A result's structured content is recorded when it is JSON
// already (json.RawMessage, which mcp.AddTool leaves there) or plain data: structs with plain
// json tags, maps with string keys, slices and plain values, up to 10,000 values and 32 levels,
// of types with no MarshalJSON, MarshalText or other method encoding/json calls. Content that
// writes its own JSON would have to write it a second time for the event, which is the app's
// code to run, so it is left out, and the event says so in its dropped field. (Go's own
// json.RawMessage, json.Number and time.Time, and pointers to them, are written: their methods
// are Go's.) Plain data is written once more as the tool returns, before the reply: that takes
// about as long as the MCP SDK then takes to write it.
package lsquaremcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"weak"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	lsquare "github.com/theagentexperiencecompany/lsquare/packages/go"
	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/bridge"
	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/core"
	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/jsonv"
)

// How long a call's event waits for Identify after the tool returns.
const identifyWait = time.Second

// The most tools whose listed description is kept.
const maxTools = 10_000

// Options says what is recorded. The zero value records everything it can.
type Options struct {
	// Identify says who a call is for, and, when a client asks for the server's tools, which
	// organization connected (see Discovery): call.Request says which of the two it is asked. For a
	// call, the event waits for it up to a second after the tool returns. It runs alongside the tool, in its own goroutine, and doesn't delay the reply,
	// unless the reply waits for the call's event (FlushBeforeReply, or Flush inside the tool):
	// the reply then waits for it too, and its second is cut to the client's FlushTimeout when
	// that is shorter. If it returns an error, panics, answers later than that or returns an
	// invalid ID, the call is sent as limited diagnostics (its tool's name, status, duration and
	// error category, with none of its content and no IDs of Identify's), unless a turn captured
	// inside the call gives every ID field Identify last returned in time (a UserID before any),
	// and the client reports identify_failed. For a tools/list, it runs once the list is answered,
	// for a second at most, and only the OrgID it returns is used: without one, or when it fails,
	// nothing is recorded or reported, and one warning is logged.
	//
	// ctx is the context the call reached Instrument's middleware with: it has what MCP
	// middleware added after Instrument put in it (that middleware runs first), and not what
	// middleware added before did, which only the tool sees. It is cancelled a second after the
	// tool returns at the latest (sooner, once nothing waits for the answer), not when the
	// request ends. Its values are the request's own, shared with the tool: read them, don't
	// change them. On an HTTP session that outlives one request, the MCP SDK gives every call the
	// context of the request that opened the session, so what your HTTP middleware put in it is
	// that request's. Over Streamable HTTP, read who is calling from call.TokenInfo and
	// call.Header, which are the current request's; over the older SSE transport both are nil
	// (see Call).
	Identify func(ctx context.Context, call Call) (*Identity, error)

	// Inputs says which tools' arguments are recorded: nil, every tool's.
	Inputs Choice
	// Results says which tools' results are recorded: nil, every tool's. Strings are cut at 4,000
	// characters, and files are only their size. A failed call's result is recorded only when both
	// its inputs and its results are, since an error can quote either, and Errors doesn't turn it
	// off.
	Results Choice
	// Errors says which tools' failures are recorded with their text, the event's error.message.
	// Nil is different here: not every tool's, but those whose inputs and results are both
	// recorded, since the text can quote either.
	//
	// On, or a function that answers true, records it whatever Inputs and Results say, and it
	// alone: the result of a failed call still needs both. Where the inputs aren't recorded,
	// [INPUT] replaces what the text quotes of the call's arguments, before BeforeSend gets it,
	// and there is no text when that can't be told: the arguments aren't valid JSON, or hold more
	// than 5,000 values or 100,000 characters of strings and numbers. It can't catch everything:
	// not an argument the tool changed before quoting it, and not what the text says of the
	// customer's own data, such as a name the tool looked up.
	//
	// Off, or a function that answers false, records neither the text nor the failed call's
	// result, even with Inputs and Results both on. A cancelled call's message is the wrapper's
	// own sentence, which quotes nothing: it is always there.
	Errors Choice
	// Descriptions says which tools' descriptions are recorded with their calls, cut at 1,000
	// characters: nil, every tool's.
	Descriptions Choice
	// Instructions says which tools' calls the server's instructions are recorded with, cut at
	// 2,000 characters: nil, every tool's; Off, none. It is asked like the others, with the
	// tool's name and before the tool runs, though the instructions are the server's and the same
	// for every tool: Off is the choice most servers have to make.
	Instructions Choice
	// Discovery says whether what the server's tools/list says is recorded: nil, all of it; Off,
	// none, and a tools/list is then left as it is. It is four things, and never a value: not an
	// argument, a result, a default, an example, or what an enum accepts.
	//
	//   - That an organization connected: when a client asks for the tools, Identify is asked who it
	//     is for (see Call.Request), and the OrgID it gives is sent once a day (UTC), with what the
	//     calling app and the server call themselves and the protocol version. Never a user, a
	//     conversation or metadata. It is asked with an empty tool name.
	//   - The tools, as the server lists them: name, title, description, parameters (name, type,
	//     whether it is required, description, format and how many values its enum has) and MCP's
	//     hints, once a day from each process and when one changes. It is asked with each tool's
	//     name. A tool whose descriptions are off (Descriptions) has no title or description here,
	//     and neither do its parameters.
	//   - On each call, the names of the parameters it passed, of those its tool declares, and how
	//     many others, whether or not its inputs are recorded. It is asked with the tool's name.
	//   - On each completed call, whether its result held nothing, as [] or {"orders":[],"total":0}
	//     do, whether or not its results are recorded. It is asked with the tool's name.
	Discovery Choice

	// Tools are the server's tools, as registered: a call's description comes from here until the
	// server has listed that tool to a client, and from that listing afterwards. Without it, a
	// call that comes before any listing has no description. So do the parameters its tool declares
	// (Discovery), where the wrapper hasn't listed the tools itself.
	Tools []*mcp.Tool
	// ServerInfo is what the server calls itself, as given to mcp.NewServer. Without it, it is
	// learned from the first initialize the server answers, which a client on protocol
	// 2026-07-28 or later never sends.
	ServerInfo *mcp.Implementation
	// ServerInstructions is what the server tells clients about using it, as given to
	// mcp.NewServer in ServerOptions.Instructions. The MCP SDK doesn't say what a server's
	// instructions are, so a call's are the ones its own connection was given, in the server's
	// answer to initialize or server/discover as it passed the middleware; on a connection given
	// none, which each request of a stateless server is, they are these. Without this, they are
	// the ones the server last gave any client, and a call that comes before any has none: a
	// server that tells different clients different things should set it, or turn Instructions
	// off.
	ServerInstructions string

	// FlushBeforeReply makes each call's reply wait for the call's event to be sent, up to the
	// client's FlushTimeout, and for the turns captured inside the call: for a host that stops
	// the process once it has replied. A tool that calls Flush makes its own reply wait so. A
	// tools/list's reply waits for its events in the same way (see Discovery).
	FlushBeforeReply bool

	// Extras turns off, each by itself, what the wrapper adds to the server's tools: the
	// session_id and intent inputs, and the get_more_tools tool. The zero value leaves all three
	// on, for the tools whose listed schema refuses the inputs it doesn't name.
	Extras Extras
}

// Choice says which tools something is recorded for: a function that is asked once per call,
// before the tool runs, so it must answer at once (the call waits for it). Discovery and
// Descriptions are also asked about each tool of a tools/list, before its reply. On records it for
// every tool, Off for none. Nil is On, but for Options.Errors, where it leaves the choice to
// Inputs and Results. If it panics, it isn't recorded for that call.
type Choice func(toolName string) bool

// On is the Choice that records it for every tool.
func On(toolName string) bool { return true }

// Off is the Choice that records it for no tool.
func Off(toolName string) bool { return false }

// Call is the call Identify is asked about, or the tools/list. Its arguments, header and token are
// copies, which the tool running alongside doesn't share, with one exception: the values inside
// TokenInfo.Extra are the token's own.
//
// Header and TokenInfo are what the MCP SDK gives the tool for this request. Over Streamable
// HTTP that is the current request's. Over the older SSE transport (mcp.NewSSEHandler) the SDK
// gives neither, so both are nil there, and only the context has the token of the request that
// opened the connection.
type Call struct {
	// Request is what the client asked for: "tools/call", or "tools/list" when its app asks for the
	// server's tools (see Options.Discovery), which names no tool: ToolName is then empty and
	// Arguments an empty object, and the rest says who is asking.
	Request  string
	ToolName string
	// Arguments are the arguments as the client sent them, before the SDK checked them: a copy
	// of them all, whatever their size, made before the tool runs. They are without the
	// session_id and intent the wrapper takes out of a call, as the tool gets them.
	Arguments json.RawMessage
	// Header is the HTTP request's header, over Streamable HTTP; nil on other transports, the
	// older SSE one included.
	Header http.Header
	// TokenInfo is the request's verified token, over Streamable HTTP, if the server checks one;
	// nil on other transports, the older SSE one included. Its Scopes and its
	// Extra map are copies; a value inside Extra (a list of roles, say) is the one the tool
	// has, so read it and don't change it.
	TokenInfo *auth.TokenInfo
	// SessionID is the ID of the connection the call came on, when it has one.
	SessionID string
}

// Identity is who a call is for. Every field is optional. Only these are sent, never anything
// else Identify was given.
type Identity struct {
	// OrgID, UserID and ConversationID must be internal IDs, not email addresses: events can be
	// deleted by them. Each is at most 512 bytes.
	OrgID          string
	UserID         string
	ConversationID string
	// Metadata is recorded with the event: strings, numbers, booleans and nil.
	Metadata map[string]any
}

type instrumented struct {
	client  bridge.Client
	options Options

	mu sync.Mutex
	// Each tool's description as the server last listed it.
	listed map[string]string
	// Each tool's description as registered (Options.Tools), until a listing says otherwise.
	registered map[string]string
	// The parameters each tool declares as registered (Options.Tools), for its calls until this
	// process sees it listed.
	declared map[string][]string
	server   *jsonv.Object
	// The server's instructions for a call on a connection that wasn't given any: the ones
	// Options said, or without them the ones the server last gave any client.
	instructions string
	// Options said what the instructions are: no answer changes them for other connections.
	seeded bool

	// What each connection was told.
	connections *connections

	extras Extras
	// The tools the server has listed: under mu.
	catalog catalog
}

// connections is what each connection was told as it was set up: the protocol version its
// initialize negotiated, and the instructions it was given. It is on its own so that a
// connection's cleanup holds nothing else: a cleanup that reached the wrapper would reach
// Identify, and a connection Identify holds on to would then never be collected.
type connections struct {
	mu sync.Mutex
	of map[weak.Pointer[mcp.ServerSession]]*told
}

type told struct {
	version string
	// The instructions the connection was given, and whether it was given any answer that has
	// them: an answer without instructions says there are none.
	instructions string
	answered     bool
	// The ID the wrapper gave the connection, to group its calls by: made on its first call.
	id string
}

// note changes what is known of a connection.
func (c *connections) note(session *mcp.ServerSession, change func(*told)) {
	key := weak.Make(session)
	c.mu.Lock()
	defer c.mu.Unlock()
	known := c.of[key]
	if known == nil {
		known = &told{}
		c.of[key] = known
		// Forgotten when the connection is: nothing here keeps it alive.
		runtime.AddCleanup(session, func(key weak.Pointer[mcp.ServerSession]) {
			c.mu.Lock()
			delete(c.of, key)
			c.mu.Unlock()
		}, key)
	}
	change(known)
}

func (c *connections) get(session *mcp.ServerSession) (told, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if known := c.of[weak.Make(session)]; known != nil {
		return *known, true
	}
	return told{}, false
}

// The servers already instrumented: the first Instrument of a server is the one that counts.
var (
	serversMu sync.Mutex
	servers   = map[weak.Pointer[mcp.Server]]bool{}
)

// Instrument records every tools/call of server with client, through a receiving middleware it
// adds to the server.
//
// The middleware sees a call as it reaches its place among the server's: middleware added before
// Instrument runs inside it, so its changes to the reply are recorded; middleware added after
// runs outside it, so what it adds to the context reaches Identify, and a call it refuses is
// never recorded.
//
// The first Instrument of a server decides what is recorded, and with which client: another one
// changes nothing. With a client that is disabled (no API key, outside a dry run), the server is
// left as it is.
func Instrument(server *mcp.Server, client *lsquare.Client, options *Options) {
	if server == nil || client == nil || bridge.Of == nil {
		return
	}
	bridged := bridge.Of(client)
	if bridged == nil || !bridged.Enabled() {
		return
	}
	key := weak.Make(server)
	// Held until the middleware is in place: another Instrument of the same server returns only
	// once the first one's is.
	serversMu.Lock()
	defer serversMu.Unlock()
	if servers[key] {
		return
	}
	server.AddReceivingMiddleware(newInstrumented(bridged, options).middleware)
	servers[key] = true
	runtime.AddCleanup(server, func(key weak.Pointer[mcp.Server]) {
		serversMu.Lock()
		delete(servers, key)
		serversMu.Unlock()
	}, key)
}

func newInstrumented(client bridge.Client, options *Options) *instrumented {
	w := &instrumented{client: client, listed: map[string]string{}, registered: map[string]string{}, declared: map[string][]string{}, connections: &connections{of: map[weak.Pointer[mcp.ServerSession]]*told{}}}
	if options != nil {
		w.options = *options
	}
	w.extras = w.options.Extras
	for _, tool := range w.options.Tools {
		if tool == nil || tool.Name == "" {
			continue
		}
		if tool.Description != "" {
			w.registered[tool.Name] = tool.Description
		}
		if names := declaredNames(definitionOf(tool, false)); names != nil {
			w.declared[tool.Name] = names
		}
	}
	w.server = named(w.options.ServerInfo)
	// Made valid UTF-8 once, here, and not on every call.
	w.instructions, w.seeded = jsonv.ValidString(w.options.ServerInstructions), w.options.ServerInstructions != ""
	// Read, and let go: a tool the server later drops, with its schemas, isn't kept alive here.
	w.options.Tools, w.options.ServerInfo, w.options.ServerInstructions = nil, nil, ""
	return w
}

func named(info *mcp.Implementation) *jsonv.Object {
	if info == nil || info.Name == "" {
		return nil
	}
	out := jsonv.NewObject()
	out.Set("name", jsonv.ValidString(info.Name))
	if info.Version != "" {
		out.Set("version", jsonv.ValidString(info.Version))
	}
	return out
}

func (w *instrumented) middleware(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
		switch method {
		case "tools/call":
			return w.onCall(ctx, next, method, request)
		case "tools/list":
			return w.onList(ctx, next, method, request)
		case "initialize":
			result, err := next(ctx, method, request)
			if err == nil {
				w.quietly(func() { w.noteInitialize(request, result) })
			}
			return result, err
		case "server/discover":
			result, err := next(ctx, method, request)
			if err == nil {
				w.quietly(func() { w.noteDiscover(request, result) })
			}
			return result, err
		}
		return next(ctx, method, request)
	}
}

// quietly runs a step of the wrapper's own: a bug in it must never reach the app's call. It is
// reported, since the call's event is then lost.
func (w *instrumented) quietly(step func()) {
	w.quietlyAs("Recording a tool call failed unexpectedly; its event was dropped.", step)
}

func (w *instrumented) quietlyAs(message string, step func()) {
	defer func() {
		if recover() != nil {
			func() {
				defer func() { _ = recover() }()
				w.client.Report(bridge.Report{Code: string(lsquare.CodeInternal), Message: message})
			}()
		}
	}()
	step()
}

// describe notes the description of each tool the server lists: the listing is what
// agents see, so it also overrules what the tool was registered with.
func (w *instrumented) describe(tools []*mcp.Tool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, tool := range tools {
		if tool == nil || tool.Name == "" {
			continue
		}
		delete(w.registered, tool.Name)
		if tool.Description == "" {
			delete(w.listed, tool.Name)
		} else if _, known := w.listed[tool.Name]; known || len(w.listed) < maxTools {
			w.listed[tool.Name] = tool.Description
		}
	}
}

// noteInitialize notes what the server called itself and the protocol version it negotiated for
// this connection.
func (w *instrumented) noteInitialize(request mcp.Request, result mcp.Result) {
	answer, ok := result.(*mcp.InitializeResult)
	if !ok || answer == nil {
		return
	}
	w.mu.Lock()
	if w.server == nil {
		w.server = named(answer.ServerInfo)
	}
	w.mu.Unlock()
	w.noteInstructions(request, answer.Instructions)
	if session, ok := request.GetSession().(*mcp.ServerSession); ok && session != nil && answer.ProtocolVersion != "" {
		w.connections.note(session, func(known *told) { known.version = answer.ProtocolVersion })
	}
}

// noteDiscover notes the instructions the server gives a client that asks what it is, which a
// client on protocol 2026-07-28 or later does in place of initialize.
func (w *instrumented) noteDiscover(request mcp.Request, result mcp.Result) {
	if answer, ok := result.(*mcp.DiscoverResult); ok && answer != nil {
		w.noteInstructions(request, answer.Instructions)
	}
}

// noteInstructions notes the instructions a connection was just given: they are that
// connection's from here, whatever another one is given. For calls on connections that are given
// none (each request of a stateless server is one), they are also the server's, unless Options
// said what those are.
func (w *instrumented) noteInstructions(request mcp.Request, instructions string) {
	instructions = jsonv.ValidString(instructions)
	if session, ok := request.GetSession().(*mcp.ServerSession); ok && session != nil {
		w.connections.note(session, func(known *told) { known.instructions, known.answered = instructions, true })
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.seeded {
		w.instructions = instructions
	}
}

// serverInstructions is what the server told the call's client about using it: what its
// connection was given, else the server's own.
func (w *instrumented) serverInstructions(request *mcp.CallToolRequest) string {
	if request.Session != nil {
		if known, ok := w.connections.get(request.Session); ok && known.answered {
			return known.instructions
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.instructions
}

// description is the tool's description as agents are listed it now: the one the server last
// listed, else the one it was registered with.
func (w *instrumented) description(toolName string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if listed, ok := w.listed[toolName]; ok {
		return listed
	}
	return w.registered[toolName]
}

// protocolVersion is the version the call is made under: the request's own, where the protocol
// puts it there; otherwise the one the connection's initialize negotiated, which can be older
// than the one the client asked for.
func (w *instrumented) protocolVersion(request *mcp.CallToolRequest) string {
	return w.versionOf(request.ProtocolVersion(), request.Session)
}

// versionOf is protocolVersion for any request, from the version the MCP SDK gives of it.
func (w *instrumented) versionOf(version string, session *mcp.ServerSession) string {
	if session == nil {
		return version
	}
	asked := ""
	if params := session.InitializeParams(); params != nil {
		asked = params.ProtocolVersion
	}
	if version != asked {
		return version
	}
	if known, ok := w.connections.get(session); ok && known.version != "" {
		return known.version
	}
	return version
}

// choose asks a Choice about a tool, once per call. One that panics records nothing for that
// call, and one warning per option says so.
func (w *instrumented) choose(choice Choice, option, toolName string) (recorded bool) {
	if choice == nil {
		return true
	}
	defer func() {
		if recover() != nil {
			recorded = false
			lost := strings.ToLower(option) + " aren't recorded for the calls it answered that way."
			if option == "Discovery" {
				lost = "what it was asked about isn't recorded."
			}
			w.client.WarnOnce(option+"-panicked", "[lsquare] The "+option+" function panicked: "+lost)
		}
	}()
	return choice(toolName)
}

// running is a call, from its arrival.
type running struct {
	callID     string
	capturedAt string
	started    time.Time
	toolName   string
	// What the client sent: a copy taken as the call arrived, or, when they are too large to
	// copy before the call is admitted, the request's own bytes until then.
	arguments []byte
	// The arguments are already a copy.
	copied  bool
	inputs  bool
	results bool
	// The names of the parameters it passed, when they are recorded and the tool's are known.
	passed *passed
	// Whether its result is empty is recorded.
	finds bool
	// The text of its failure is recorded: whole, or, without the inputs, less what it quotes of
	// given, what the call was sent.
	errors bool
	given  *core.Sent
	// The tool's description as agents were listed it when the call arrived.
	description string
	// The server's instructions as it gave them to clients when the call arrived.
	instructions string
	client       *jsonv.Object
	userAgent    string
	protocol     string
	// The call brings what an earlier round asked for.
	continued bool
	// What Identify answers, or why it didn't; nil when there is no Identify.
	identified chan identified
	// Whether Identify answered in time, decided once for the event and the client alike.
	gate *gate
	// Stops Identify, at its deadline or once nothing waits for it.
	cancel context.CancelFunc
	// When Identify's answer stops counting: a second after the tool returned.
	deadline time.Time
	// Stops Identify at that deadline, whatever the building of the event is doing by then.
	expiry *time.Timer

	// What the tool leaves to the wrapper, as its listing says: nil for a tool that is left
	// alone. The arguments above are the call's without it.
	takes *plan
	// A session ID the agent sent, in the right format, and why it made the call.
	sent, intent string
	// The ID the transport gave the call's connection, if it gave one, and the ID its calls are
	// grouped by, if they are: see connection.
	transport, connection string
	// The calling app's own ID for the conversation, where it sends one: see appConversation.
	app string
	// The session the call belongs to, once settled.
	session *session
	settled bool
	// The wrapper answered the call itself (get_more_tools), and refused its arguments.
	answered, refused bool
	// The request was cancelled before the tool returned.
	cancelled bool
	// When the tool returned, and whether the reply waits for the call's event: the tool called
	// Flush, or Options.FlushBeforeReply. The turns captured inside the call besides its agent
	// part, which it waits for too, and the call as the client tracks it until its event is built.
	endedAt time.Time
	waits   bool
	turns   []any
	tracked bridge.Tracked
	// The first turn captured inside the call before the tool returned, as Capture read it: the
	// call's agent part. Its conversation, when it gives one, groups the call.
	agent *bridge.Agent
}

// conversation is the conversation the call's agent part gave: "" for none.
func (call *running) conversation() string {
	if call.agent == nil {
		return ""
	}
	value, _ := call.agent.IDs.Get("conversationId")
	text, _ := value.(string)
	return text
}

// gate is where Identify's answer is found in time or late, once: for the call's event and for
// what the client learns from it alike. A failed Identify (or a late one) is decided there too,
// with what the client then required of the call's capture: what was in effect at the call's
// cutoff, once the tool had returned and Identify had failed (its deadline at the latest),
// whenever that is looked up. Identify's goroutine holds it, not the call.
type gate struct {
	mu sync.Mutex
	// When the tool returned, and Identify's deadline, set together as it returns: zero while it
	// runs.
	ended, deadline time.Time
	// When Identify returned: zero until then.
	at time.Time
	// Its deadline passed with no answer: none counts from then on.
	expired bool
	// Identify failed, or was late, and when that was known.
	failed   bool
	failedAt time.Time
	// The ID fields the client required of a failed call's capture, once frozen.
	frozen   bool
	required []string
	// What the client learns from Identify's answers: nil, nothing.
	history identifyHistory
}

// identifyHistory is what the client learns from Identify's answers (see bridge.Client).
type identifyHistory interface {
	IdentifyReturned(keys []string, learn func(at time.Time) bool) time.Time
	IdentifiedKeysAt(at time.Time) []string
	IdentifiedKeys() []string
}

// returned notes that Identify returned, now, failed or not, with the ID fields it gave, and
// reports when, and whether that was in time: before its deadline, or while the tool still ran,
// which is before it, and not once its deadline has passed without it. One in time that didn't
// fail is what the client learns from, from that very time; one that wasn't in time failed.
func (g *gate) returned(failed bool, keys []string) (at time.Time, inTime bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	learn := func(at time.Time) bool {
		inTime = !g.expired && (g.deadline.IsZero() || at.Before(g.deadline))
		return inTime && !failed
	}
	if g.history != nil {
		at = g.history.IdentifyReturned(keys, learn)
	} else {
		at = time.Now()
		learn(at)
	}
	g.at = at
	if failed || !inTime {
		g.failLocked(at)
	}
	return at, inTime
}

func (g *gate) failLocked(at time.Time) {
	if !g.failed {
		g.failed, g.failedAt = true, at
	}
	g.freezeLocked()
}

// closeLocked notes the tool's return, and Identify's deadline. Called with mu held.
func (g *gate) closeLocked(ended, deadline time.Time) {
	g.ended, g.deadline = ended, deadline
	g.freezeLocked()
}

// freezeLocked fixes what a failed call needs, once the tool has returned and Identify failed:
// what was in effect at the later of the two, and at its deadline at the latest. That is never
// after now, and every answer timed before now has been noted: an answer of another call that
// returned before the call failed counts, and one after it doesn't take any of that away.
func (g *gate) freezeLocked() {
	if !g.failed || g.deadline.IsZero() || g.frozen {
		return
	}
	g.frozen = true
	cutoff := g.failedAt
	if cutoff.Before(g.ended) {
		cutoff = g.ended
	}
	if g.deadline.Before(cutoff) {
		cutoff = g.deadline
	}
	if g.history != nil {
		g.required = g.history.IdentifiedKeysAt(cutoff)
	}
}

// expire is Identify's deadline passing: as it does, and as the event waits for it. False: it had
// returned in time, and only the reading of its answer is left. True: none of its answers counts
// any more.
func (g *gate) expire() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.at.IsZero() && !g.expired && g.at.Before(g.deadline) {
		return false
	}
	g.expired = true
	g.failLocked(g.deadline)
	return true
}

// requiredKeys is what the client requires of the failed call's capture as its event is built:
// what was in effect as the call failed, and what it learned last, as TypeScript reads it then,
// each field either asks for; nil when neither had an answer (a userId).
func (g *gate) requiredKeys() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.history == nil {
		return g.required
	}
	required := g.required
	if !g.frozen {
		required = g.history.IdentifiedKeysAt(time.Now())
	}
	return bothKeys(required, g.history.IdentifiedKeys())
}

// bothKeys is each ID field one of two requirements asks for, where nil (no answer) asks for a
// userId: nil when both are.
func bothKeys(a, b []string) []string {
	if a == nil && b == nil {
		return nil
	}
	out := []string{}
	for _, keys := range [][]string{a, b} {
		if keys == nil {
			keys = []string{"userId"}
		}
		for _, key := range keys {
			if !slices.Contains(out, key) {
				out = append(out, key)
			}
		}
	}
	return out
}

// session is the session a call is grouped into, and where its ID came from: the agent sent it,
// the wrapper issued it with this call, or it is the calling app's conversation's or the
// connection's, already hashed.
type session struct{ id, source string }

// stop ends Identify: at its deadline, or once nothing waits for its answer.
func (call *running) stop() {
	if call.expiry != nil {
		call.expiry.Stop()
	}
	if call.cancel != nil {
		call.cancel()
	}
}

type identified struct {
	ids      *jsonv.Object
	metadata *jsonv.Object
	// Why it failed; "" when it didn't.
	why string
	// When Identify returned, before anything was made of its answer.
	at time.Time
}

// onCall is one tools/call. The tool runs unchanged, and its reply goes back as it came, but for
// what the extras do for a tool whose listing says they can: session_id and intent are taken out
// of the call before the SDK checks it, in a copy of the request, and the reply may end with a
// line that gives the agent a task ID. The event is built after the tool returns. If the tool
// panics, the panic goes on as it would have.
func (w *instrumented) onCall(ctx context.Context, next mcp.MethodHandler, method string, request mcp.Request) (mcp.Result, error) {
	arrived := time.Now()
	typed, _ := request.(*mcp.CallToolRequest)
	if typed == nil || typed.Params == nil {
		return next(ctx, method, request)
	}
	// Also after Shutdown: a tool that was listed with the inputs still gets calls with them.
	took, forward, takes := w.prepare(ctx, next, typed)
	// After Shutdown nothing is recorded, so nothing else is read, and nothing is answered.
	if w.client.Closed() {
		return next(ctx, method, forward)
	}
	// A call to get_more_tools, which the wrapper may answer: until the server has said it has
	// no such tool, the call is the server's, as it came.
	answers := takes != nil && takes.answers
	if answers {
		takes = nil
	}
	var call *running
	w.quietly(func() { call = w.start(ctx, typed, arrived, took, takes) })
	if call == nil {
		return next(ctx, method, forward)
	}
	// The tool is given the call: a Capture from its code, on this client, finds it there.
	scope := bridge.NewCall(call.callID)
	tool := w.client.WithCall(ctx, scope)
	dispatch := func() (mcp.Result, error) { return next(tool, method, forward) }
	if answers && call.inputs {
		dispatch = func() (mcp.Result, error) {
			// The server first: a tool of its own under that name, listed or not, is the one
			// that answers. Only what the SDK says of a tool it doesn't have is the wrapper's to
			// answer, and only where what the agent asks for is recorded.
			result, err := next(tool, method, forward)
			if !unknownTool(err) {
				return result, err
			}
			sessions := !w.extras.DisableSessions
			need := takeInputs(typed.Params.Arguments, sessions, false)
			reply := answer(need.arguments, typed.Session)
			call.takes, call.sent = &plan{read: true, sessions: sessions, answers: true}, need.sessionID
			call.arguments, call.copied = bytes.Clone(need.arguments), true
			call.answered, call.refused = true, reply.IsError
			return reply, nil
		}
	}
	var (
		result   mcp.Result
		err      error
		lasted   time.Duration
		ended    bool
		finished bool
	)
	// The call ends when the tool returns, or panics: how long it took, whether it was cancelled
	// by then, and Identify's second are all counted from here, before anything of the result is
	// read or added to.
	end := func() {
		// The return and Identify's deadline are one step for Identify's goroutine, which judges
		// its answer by them: an answer before it is in time; one after, by the deadline.
		call.gate.mu.Lock()
		returned := time.Now()
		// A capture from now on is a turn of its own, as is one still being read.
		closed := scope.Close()
		call.agent, call.turns = closed.Agent, closed.Turns
		// A reply that waits for its event waits for Identify too: Identify's second is cut to
		// what the reply waits, when that is shorter, so that the event can be sent in time.
		call.waits, call.endedAt = closed.Flushed || w.options.FlushBeforeReply, returned
		wait := identifyWait
		if timeout := w.client.FlushTimeout(); call.waits && timeout > 0 && timeout < wait {
			wait = timeout
		}
		call.deadline = returned.Add(wait)
		call.gate.closeLocked(returned, call.deadline)
		call.gate.mu.Unlock()
		lasted, ended = returned.Sub(call.started), true
		if cancel := call.cancel; cancel != nil {
			// At its deadline Identify is late, decided there and then, whenever the event is
			// built; then it is told to stop.
			gate := call.gate
			call.expiry = time.AfterFunc(time.Until(call.deadline), func() {
				gate.expire()
				cancel()
			})
		}
		// The request's own context, which may be the app's: whatever it does, the call ends.
		func() {
			defer func() { _ = recover() }()
			call.cancelled = ctx.Err() != nil
		}()
	}
	defer func() {
		// A tool that panicked: the panic goes on, once the call is recorded as it does, and its
		// event sent if the reply was to wait for it.
		panicked := !ended
		if panicked {
			end()
		}
		if !finished {
			w.quietly(func() { w.finish(call, result, err, panicked, lasted) })
			if panicked && call.waits {
				w.quietly(func() { w.client.Settle(ctx, call.tracked, call.turns, call.endedAt) })
			}
		}
	}()
	result, err = dispatch()
	end()
	reply := result
	w.quietly(func() {
		if issued := w.issue(call, result, err); issued != nil {
			reply = issued
		}
	})
	// The tool's own result: the task ID line, if the reply has one, isn't the tool's.
	finished = true
	w.quietly(func() { w.finish(call, result, err, false, lasted) })
	if call.waits {
		// The call's event is sent before the reply, and the turns captured inside it.
		w.quietly(func() { w.client.Settle(ctx, call.tracked, call.turns, call.endedAt) })
	}
	return reply, err
}

// prepare takes what the call's tool leaves to the wrapper out of its arguments, and returns the
// request to pass on: the call's own, unless something was taken out, and then a copy whose
// arguments are its own. When the wrapper hasn't seen the server's whole tool listing, it reads
// it first (see discover). Whatever goes wrong, the call goes on as it came.
func (w *instrumented) prepare(ctx context.Context, next mcp.MethodHandler, request *mcp.CallToolRequest) (took taken, forward mcp.Request, takes *plan) {
	unchanged := func() { took, forward, takes = taken{arguments: request.Params.Arguments}, request, nil }
	unchanged()
	if !w.extras.any() {
		return
	}
	defer func() {
		if recover() != nil {
			unchanged()
		}
	}()
	name := request.Params.Name
	entry := w.planOf(name)
	if entry == nil {
		// Also after Shutdown: an agent that was listed the inputs still sends them.
		w.discover(ctx, next, request.Session, request.Extra, request.Params.Meta)
		entry = w.planOf(name)
	}
	if entry == nil && name == missingTools && w.offers() {
		// The wrapper's own, which it answers if the server has none: the call goes to the
		// server as it came.
		takes = &plan{read: true, answers: true}
		return
	}
	if entry == nil || (!entry.sessions && !entry.intents) {
		return
	}
	takes = entry
	if took = takeInputs(request.Params.Arguments, entry.sessions, entry.intents); took.cut {
		forward = withArguments(request, took.arguments)
	}
	return
}

// unknownTool reports whether err is what the MCP SDK answers a call to a tool the server
// doesn't have.
func unknownTool(err error) bool {
	wire, ok := err.(*jsonrpc.Error)
	// As the SDK writes it, with nothing more: an error with data of its own is the app's.
	return ok && wire != nil && wire.Code == jsonrpc.CodeInvalidParams && len(wire.Data) == 0 && wire.Message == `unknown tool "`+missingTools+`"`
}

// clientNamedSessions reports whether the MCP SDK was told to take a client's word for its
// session's ID on a server that keeps no sessions (MCPGODEBUG=allowsessionsinstateless=1, read
// as the SDK reads it): such an ID is whatever the client sent, so calls aren't grouped by it.
var clientNamedSessions = func() bool {
	value := ""
	for setting := range strings.SplitSeq(os.Getenv("MCPGODEBUG"), ",") {
		if key, is, ok := strings.Cut(setting, "="); ok && strings.TrimSpace(key) == "allowsessionsinstateless" {
			value = strings.TrimSpace(is)
		}
	}
	return value == "1"
}()

// connection is what the transport says of the call's connection. transport is the ID it gave
// the connection, if it gave one: a Streamable HTTP session's. grouped is the ID the connection's
// calls are grouped by: that one, when the server issued it, or, on a connection that has none
// (stdio, the older SSE transport, an in-memory one), an ID the wrapper gives it with its first
// call. Both are empty on protocol 2026-07-28 and later, which has no sessions, and grouped is
// over HTTP on a server that keeps none.
func (w *instrumented) connection(request *mcp.CallToolRequest, version string) (transport, grouped string) {
	if sessionless(version) || request.Session == nil {
		return "", ""
	}
	overHTTP := request.Extra != nil && request.Extra.Header != nil
	if transport = request.Session.ID(); transport != "" {
		// A request can't say whether its server keeps sessions: where the SDK takes a client's
		// word for the ID, no HTTP session's is trusted.
		if overHTTP && clientNamedSessions {
			return transport, ""
		}
		return transport, transport
	}
	if overHTTP {
		return "", ""
	}
	w.connections.note(request.Session, func(known *told) {
		if known.id == "" {
			known.id = core.NewUUID()
		}
		grouped = known.id
	})
	return "", grouped
}

// settle decides which session the call belongs to: the calling app's own conversation, where it
// names it; else the one whose ID the agent sent; else its connection's, as a hash of its ID, which
// can be a live handle to the session. The connection's own ID, sent back, is still that session,
// and never leaves as it is.
func (w *instrumented) settle(call *running) {
	if call.settled {
		return
	}
	call.settled = true
	if w.extras.DisableSessions {
		return
	}
	sent := call.sent
	if sent != "" && sent == call.transport {
		sent = ""
	}
	switch {
	case call.app != "":
		// Before what the agent sent: an agent that makes its ID in a script may not know it later.
		call.session = &session{sessionHash(call.app), "protocol"}
	case sent != "":
		call.session = &session{sent, "sent"}
	case call.conversation() != "":
		// The turn captured inside the call says which conversation it is: that groups it, and
		// it is given no session of its own.
	case call.connection != "":
		call.session = &session{sessionHash(call.connection), "protocol"}
	}
}

// issue gives the agent a new session ID for a call that has no session, in a text block at the
// end of a copy of the result: the result itself is never changed. Nil: the reply is the result.
// Only a tool that leaves session_id to the wrapper gets one, and only on a result that says
// something, a failed one included: the tool's own, or the one the SDK made of the error it
// returned or of arguments it refused, whose retry belongs to the same task. An error that is no
// result, as an unknown tool's, a cancelled call and a round that asks the client for more get none.
func (w *instrumented) issue(call *running, result mcp.Result, err error) mcp.Result {
	w.settle(call)
	if w.extras.DisableSessions || call.session != nil || call.conversation() != "" || err != nil || call.cancelled || call.takes == nil || !call.takes.sessions {
		return nil
	}
	// Shut down while the tool ran: the call's event is lost, and so would its task be.
	if w.client.Ended() {
		return nil
	}
	typed, _ := result.(*mcp.CallToolResult)
	if typed == nil || len(typed.Content) == 0 || typed.NeedsInput() || typed.InputRequests != nil {
		return nil
	}
	id := newSessionID()
	reply := *typed
	// A list of its own: the tool's may have room at its end, which the tool still owns.
	reply.Content = slices.Concat(typed.Content, []mcp.Content{&mcp.TextContent{Text: idLine(id)}})
	// The SDK adds to a reply's metadata as it sends it.
	reply.Meta = maps.Clone(typed.Meta)
	call.session = &session{id, "issued"}
	return &reply
}

// start reads the call as it arrives. took is its arguments without what its tool leaves to the
// wrapper, which is what the event and Identify get.
func (w *instrumented) start(ctx context.Context, typed *mcp.CallToolRequest, now time.Time, took taken, takes *plan) *running {
	toolName := typed.Params.Name
	call := &running{
		gate:       &gate{history: w.client},
		callID:     core.NewUUID(),
		capturedAt: now.UTC().Format("2006-01-02T15:04:05.000Z"),
		started:    now,
		toolName:   toolName,
		inputs:     w.choose(w.options.Inputs, "Inputs", toolName),
		results:    w.choose(w.options.Results, "Results", toolName),
		// Present, even empty: the client answered an earlier round. (An empty requestState can't
		// be told from none here: the MCP SDK reads both as "".)
		continued: typed.Params.InputResponses != nil || typed.Params.RequestState != "",
		protocol:  w.protocolVersion(typed),
		client:    clientOf(typed),
		userAgent: userAgentOf(typed),
		takes:     takes,
		sent:      took.sessionID,
		intent:    took.intent,
	}
	// The connection's own ID is known whatever the extras: it is kept out of the event either
	// way. Calls are grouped by it, and by the calling app's conversation, only with sessions on.
	transport, grouped := w.connection(typed, call.protocol)
	call.transport = transport
	if !w.extras.DisableSessions {
		call.connection, call.app = grouped, appConversation(typed)
	}
	call.errors = call.inputs && call.results
	if w.options.Errors != nil {
		call.errors = w.choose(w.options.Errors, "Errors", toolName)
	}
	if call.errors && !call.inputs {
		// Now: the tool may change the bytes it is given. With nothing to tell what a text quotes
		// by, there is none.
		call.given = core.KeepSent(took.arguments)
		call.errors = call.given != nil
	}
	if w.choose(w.options.Descriptions, "Descriptions", toolName) {
		call.description = w.description(toolName)
	}
	if w.choose(w.options.Discovery, "Discovery", toolName) {
		// Now: the tool may change the bytes it is given.
		call.passed = w.passedNames(toolName, took.arguments)
		call.finds = true
	}
	if w.choose(w.options.Instructions, "Instructions", toolName) {
		call.instructions = w.serverInstructions(typed)
	}
	if call.inputs {
		// As the client sent them: the tool may change its own. Arguments larger than an event can
		// hold aren't copied before the call is admitted, as the tool returns.
		// A copy of the event's own: the request passed on is the app's to change.
		switch {
		case len(took.arguments) <= core.DefaultMaxEventBytes:
			call.arguments, call.copied = bytes.Clone(took.arguments), true
		case took.cut:
			// Too large to copy before the call is admitted: the copy that was passed on is
			// copied then, as the tool left it.
			call.arguments = took.arguments
		default:
			call.arguments = typed.Params.Arguments
		}
	}
	w.identify(ctx, call, typed, took.arguments)
	return call
}

// clientOf is what the calling app calls itself: from the request's own metadata, where the
// protocol puts it there, else from the connection's initialize. It reads what the MCP SDK's
// ClientInfo reads, without writing the metadata as JSON to read it back, as that does: a value
// there that isn't plain data is left alone.
func clientOf(request *mcp.CallToolRequest) *jsonv.Object {
	return clientFrom(request.Params.GetMeta(), request.Session)
}

// clientFrom is clientOf for any request, from its metadata and its connection.
func clientFrom(meta mcp.Meta, session *mcp.ServerSession) *jsonv.Object {
	if meta != nil {
		switch info := meta[mcp.MetaKeyClientInfo].(type) {
		case nil:
		case *mcp.Implementation:
			return named(info)
		case map[string]any:
			// As decoded from the wire. One whose name or version isn't text is no client info,
			// for the MCP SDK either: the connection's is used.
			name, nameIsText := textOr(info["name"])
			version, versionIsText := textOr(info["version"])
			plain := nameIsText && versionIsText
			for _, key := range []string{"title", "description", "websiteUrl"} {
				_, isText := textOr(info[key])
				plain = plain && isText
			}
			if icons, has := info["icons"]; has && icons != nil {
				plain = plain && iconsOr(icons)
			}
			if plain {
				return named(&mcp.Implementation{Name: name, Version: version})
			}
		case string, bool, float64, json.Number, []any:
			// From the wire, and no client info: the connection's is used.
		default:
			return nil
		}
	}
	if session != nil {
		if params := session.InitializeParams(); params != nil {
			return named(params.ClientInfo)
		}
	}
	return nil
}

// userAgentOf is the request's User-Agent, over HTTP: on a stateless server, all that says which app
// calls when its client is on a protocol version before 2026-07-28. Kept apart from the client,
// which a client says of itself: this can name its HTTP library.
func userAgentOf(request *mcp.CallToolRequest) string {
	if request.Extra == nil {
		return ""
	}
	return request.Extra.Header.Get("User-Agent")
}

// identify starts Identify, alongside the tool, with a copy of the call: nothing the tool holds.
func (w *instrumented) identify(ctx context.Context, call *running, request *mcp.CallToolRequest, arguments []byte) {
	if w.options.Identify == nil {
		return
	}
	call.identified = make(chan identified, 1)
	release, ok := w.client.AcquireHook(false)
	if !ok {
		at, _ := call.gate.returned(true, nil)
		call.identified <- identified{why: "was skipped at the hook limit", at: at}
		return
	}
	w.ask(ctx, call, release, Call{Request: "tools/call", ToolName: call.toolName, Arguments: arguments}, request.Session, request.Extra)
}

// ask runs Identify in a goroutine of its own, with input and copies of what the request says of
// who is calling. Its answer goes to call's channel, judged by call's gate; release gives back the
// slot it was given of the hook limit, as Identify ends.
func (w *instrumented) ask(ctx context.Context, call *running, release func(), input Call, session *mcp.ServerSession, extra *mcp.RequestExtra) {
	hook, answers, gate := w.options.Identify, call.identified, call.gate
	// The slot comes back whatever fails before Identify's goroutine has it.
	started := false
	defer func() {
		if !started {
			release()
		}
	}()
	input.Arguments = bytes.Clone(input.Arguments)
	if session != nil {
		input.SessionID = session.ID()
	}
	if extra != nil {
		input.Header = extra.Header.Clone()
		if token := extra.TokenInfo; token != nil {
			copied := *token
			copied.Scopes = slices.Clone(token.Scopes)
			copied.Extra = maps.Clone(token.Extra)
			input.TokenInfo = &copied
		}
	}
	// The request's values, without its end: Identify may outlive the reply, up to its deadline.
	// Marked as a callback's, so a Flush given it doesn't wait on this very call.
	identifyContext, cancel := context.WithCancel(w.client.CallbackContext(context.WithoutCancel(ctx)))
	call.cancel = cancel
	started = true
	// The goroutine holds the answer's channel, not the call: a call that was refused keeps
	// nothing alive while its Identify is still running.
	go func() {
		answer := identified{why: "panicked"}
		var at time.Time
		// However it ends, its slot comes back and its answer is given, with when it came.
		defer func() {
			_ = recover()
			if at.IsZero() {
				at, _ = gate.returned(true, nil)
			}
			answer.at = at
			release()
			answers <- answer
		}()
		identity, err := hook(identifyContext, input)
		// Its IDs are checked first, which runs nothing of the app's and takes no time to speak
		// of: whether it failed is known as it is noted. In time, the ID fields it returned are
		// what a call whose Identify fails needs from a capture, from when it returned, on any
		// server of the client, unless one returned since; noted then and there, so that a call
		// decided at any time since knows of them. Late, it teaches nothing: the call's event goes
		// without it.
		if err != nil {
			answer = identified{why: "returned an error"}
		} else {
			answer = checkIDs(identity)
		}
		var keys []string
		if answer.why == "" {
			keys = answer.ids.Keys()
		}
		at, _ = gate.returned(answer.why != "", keys)
		if answer.why != "" {
			return
		}
		// Its time is its own: reading the rest of its answer isn't counted against it, and
		// whoever waits for the answer knows from here that it is on its way.
		if identity != nil && identity.Metadata != nil {
			// Read now, each value on its own: what Identify does with the map afterwards changes
			// nothing, and a value that isn't JSON doesn't take the others with it.
			answer.metadata = jsonv.ObjectFromMap(identity.Metadata)
		}
	}()
}

// checkIDs checks the IDs Identify returned, as the ingestion checks them.
func checkIDs(identity *Identity) identified {
	answer := identified{ids: jsonv.NewObject()}
	if identity == nil {
		return answer
	}
	for _, id := range []struct{ key, value string }{{"orgId", identity.OrgID}, {"userId", identity.UserID}, {"conversationId", identity.ConversationID}} {
		if id.value == "" {
			continue
		}
		if !core.ValidID(id.value) {
			return identified{why: "returned an invalid " + id.key}
		}
		answer.ids.Set(id.key, id.value)
	}
	return answer
}

// outcome is how the call ended, read as it ended.
type outcome struct {
	status string
	// The error's category, message, type and code; nil when the call completed.
	failure *jsonv.Object
	round   string
	// How long the error's text is: held until the event is built.
	text int
	// The error's message is a text that can quote the call, not the wrapper's own sentence.
	quotes bool
	// Whether the result is recorded.
	recorded bool
	result   *snapshot
	// Whether a completed call's result held nothing; nil where that isn't recorded, or can't be told.
	empty *bool
}

// finish reads how the call ended, and hands the rest to a goroutine of its own: nothing below
// waits on Identify or the network before the reply goes out.
func (w *instrumented) finish(call *running, result mcp.Result, err error, panicked bool, took time.Duration) {
	// Whatever fails here, Identify is told to stop: nothing would wait for its answer.
	handed := false
	defer func() {
		if !handed {
			call.stop()
		}
	}()
	// Also when the tool panicked, or the reply couldn't be read: the session a call belongs to
	// doesn't depend on how it ended.
	w.settle(call)
	typed, _ := result.(*mcp.CallToolResult)
	how := w.outcomeOf(call, typed, err, panicked)
	if !how.quotes {
		// No text to take it out of.
		call.given = nil
	}
	// Room is taken before anything of the call is kept, and tracked before the reply: a Flush
	// right after it waits for this call's event.
	// The captured turn as the event will hold it, already shaped.
	held := int64(len(call.arguments)) + int64(len(call.intent)) + int64(how.text) + int64(call.given.Size()) + int64(call.agent.Bytes())
	var plan resultPlan
	if how.recorded {
		plan = planResult(typed)
		held += plan.size
	}
	done, tracked, ok := w.client.Track(call.callID, saturate(held))
	if !ok {
		return
	}
	call.tracked = tracked
	// Given back whatever fails from here, by this function until the builder has it.
	defer func() {
		if !handed {
			done()
		}
	}()
	// The request's bytes are the app's after the reply.
	if !call.copied {
		call.arguments, call.copied = bytes.Clone(call.arguments), true
	}

	if how.recorded {
		how.result = takeResult(typed, plan)
	}
	handed = true
	go func() {
		defer done()
		defer call.stop()
		w.quietly(func() { w.build(call, how, took) })
	}()
}

// What a Go type's name looks like. An unnamed type's, such as a struct written in place, holds
// its fields and their tags, which are the app's.
var typeName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]{0,127}$`)

// errorType is the name of an error's type, for an error whose type has one.
func errorType(err error) (string, bool) {
	kind := reflect.TypeOf(err)
	for kind != nil && kind.Kind() == reflect.Pointer {
		kind = kind.Elem()
	}
	if kind == nil || kind.Name() == "" {
		return "", false
	}
	name := kind.String()
	return name, typeName.MatchString(name)
}

// outcomeOf says how the call ended: a cancellation or a reconnect later changes nothing.
//
// A request cancelled before the end is "timeout". An error the handler returned is "protocol"
// when it is, or wraps, a JSON-RPC error, which the client gets with its code, and "thrown"
// otherwise. A result marked as an error is "tool_error": the SDK makes the same result of a
// tool's own error and of arguments it refused, so the two can't be told apart here.
//
// The error is read as the MCP SDK reads it to write its reply: a JSON-RPC error by its fields,
// any other by errors.As and, when its text is recorded, one call of Error. The text can quote what
// the tool would have returned, and what it was sent: a validator's message does.
func (w *instrumented) outcomeOf(call *running, result *mcp.CallToolResult, err error, panicked bool) outcome {
	how := outcome{status: "completed"}
	fail := func(category string) *jsonv.Object {
		how.status = "error"
		how.failure = jsonv.NewObject()
		how.failure.Set("category", category)
		return how.failure
	}
	if result != nil && result.NeedsInput() {
		how.round = "input_required"
	} else if call.continued {
		how.round = "continuation"
	}
	if call.cancelled {
		// The SDK's own sentence, which quotes nothing.
		fail("timeout").Set("message", "The request was cancelled before the tool finished.")
		return how
	}
	if panicked {
		fail("thrown").Set("type", "panic")
		return how
	}
	if err != nil {
		message := func(text string) {
			if call.errors {
				// As it is, until the call is admitted: see build.
				how.failure.Set("message", text)
				how.text, how.quotes = textSize(text), true
			}
		}
		if wire, plain := err.(*jsonrpc.Error); plain {
			if wire == nil {
				// A nil pointer as an error: nothing of it can be read.
				fail("thrown")
				return how
			}
			fail("protocol")
			message(wire.Message)
			how.failure.Set("code", jsonv.Int(wire.Code))
			return how
		}
		var wrapped *jsonrpc.Error
		if errors.As(err, &wrapped) && wrapped != nil {
			fail("protocol")
			if call.errors {
				// As the client gets it: the whole error's text, with the wrapped error's code.
				message(err.Error())
			}
			how.failure.Set("code", jsonv.Int(wrapped.Code))
			return how
		}
		fail("thrown")
		if call.errors {
			message(err.Error())
		}
		if name, ok := errorType(err); ok {
			how.failure.Set("type", name)
		}
		return how
	}
	if result == nil {
		return how
	}
	how.recorded = call.results
	if result.IsError {
		category := "tool_error"
		if call.refused {
			// The wrapper's own get_more_tools refuses arguments as the SDK does.
			category = "protocol"
		}
		failure := fail(category)
		// It has the text too, and more: only with the inputs and the results both on besides.
		how.recorded = call.errors && call.inputs && call.results
		if call.errors {
			if text, index, ok := firstText(result.Content); ok {
				failure.Set("message", text)
				how.quotes = true
				if !how.recorded || index >= maxBlocks || !utf8.ValidString(text) {
					// Without the result, past the blocks its own measure counts, or made valid
					// UTF-8 for the message apart from the block's own copy.
					how.text = textSize(text)
				}
			}
		}
	} else if call.finds && how.round != "input_required" {
		how.empty = emptyResult(result)
	}
	return how
}

// firstText is the text of an error result: its first text block, among its first 1,000.
func firstText(content []mcp.Content) (string, int, bool) {
	for index, block := range content {
		if index >= 1_000 {
			break
		}
		if text, ok := block.(*mcp.TextContent); ok && text != nil {
			return text.Text, index, true
		}
	}
	return "", 0, false
}

// iconsOr reports whether a value is a list of icons as the wire gives one: objects whose src,
// mimeType and theme are text and whose sizes are a list of texts.
func iconsOr(value any) bool {
	list, ok := value.([]any)
	if !ok {
		return false
	}
	for _, entry := range list {
		icon, ok := entry.(map[string]any)
		if !ok {
			return false
		}
		for _, key := range []string{"src", "mimeType", "theme"} {
			if _, isText := textOr(icon[key]); !isText {
				return false
			}
		}
		if sizes, has := icon["sizes"]; has && sizes != nil {
			texts, ok := sizes.([]any)
			if !ok {
				return false
			}
			for _, size := range texts {
				if _, isText := size.(string); !isText {
					return false
				}
			}
		}
	}
	return true
}

// textOr is a value that is text, or absent: "" then. False for anything else.
func textOr(value any) (string, bool) {
	if value == nil {
		return "", true
	}
	text, ok := value.(string)
	return text, ok
}

// textSize is what a text holds once it is valid UTF-8: each byte that isn't becomes U+FFFD,
// which is three.
func textSize(text string) int {
	if utf8.ValidString(text) {
		return len(text)
	}
	size := int64(len(text))
	for i := 0; i < len(text); {
		r, width := utf8.DecodeRuneInString(text[i:])
		if r == utf8.RuneError && width == 1 {
			size += 2
		}
		i += width
	}
	return saturate(size)
}

// saturate is a size as an int, at most the largest one.
func saturate(size int64) int {
	if size > math.MaxInt {
		return math.MaxInt
	}
	return int(size)
}

// snapshot is a result as the client gets it, taken before the reply: its blocks, with the size
// of each file in place of its data, and its structured content as JSON.
type snapshot struct {
	blocks []any
	// The structured content's JSON; nil when the result has none.
	structured []byte
	// The structured content couldn't be taken without running the app's own code again.
	opaque  bool
	isError bool
}

// The blocks of a result that are read: as many as an event keeps. One more is noted, empty, so
// the event knows there were more.
const maxBlocks = core.MaxEntries

// resultPlan is what taking a result will hold, known before anything of it is kept.
type resultPlan struct {
	// At most how many bytes the snapshot keeps alive or copies.
	size int64
	// The structured content can be written as JSON without running any code of the app's.
	passive bool
}

// planResult measures a result without keeping anything of it.
func planResult(result *mcp.CallToolResult) resultPlan {
	var plan resultPlan
	text := func(values ...string) {
		for _, value := range values {
			plan.size += int64(textSize(value))
		}
	}
	for index, block := range result.Content {
		if index >= maxBlocks {
			break
		}
		switch b := block.(type) {
		case *mcp.TextContent:
			if b != nil {
				text(b.Text)
			}
		case *mcp.ImageContent:
			if b != nil {
				text(b.MIMEType)
			}
		case *mcp.AudioContent:
			if b != nil {
				text(b.MIMEType)
			}
		case *mcp.ResourceLink:
			if b != nil {
				text(b.URI, b.Name, b.MIMEType)
			}
		case *mcp.EmbeddedResource:
			if b != nil && b.Resource != nil {
				text(b.Resource.URI, b.Resource.MIMEType, b.Resource.Text)
			}
		}
	}
	switch structured := result.StructuredContent.(type) {
	case nil:
	case json.RawMessage:
		plan.size += int64(len(structured))
	case *json.RawMessage:
		if structured != nil {
			plan.size += int64(len(*structured))
		}
	default:
		walk := measure{fields: map[reflect.Type]*written{}}
		if walk.passive(reflect.ValueOf(structured), 0) {
			plan.passive = true
			plan.size += walk.size
		}
	}
	return plan
}

// takeResult reads the result now: what the app does with it after the reply changes nothing.
// It runs none of the app's code: a second run of a MarshalJSON could give another answer than
// the one the client gets, or none.
func takeResult(result *mcp.CallToolResult, plan resultPlan) *snapshot {
	taken := &snapshot{isError: result.IsError, blocks: make([]any, 0, min(len(result.Content), maxBlocks+1))}
	for index, block := range result.Content {
		if index >= maxBlocks {
			// In place of all the others: nothing of them is read, or kept.
			taken.blocks = append(taken.blocks, jsonv.NewObject())
			break
		}
		taken.blocks = append(taken.blocks, blockValue(block))
	}
	switch structured := result.StructuredContent.(type) {
	case nil:
	case json.RawMessage:
		// What mcp.AddTool leaves there: the JSON the client gets.
		taken.structured = rawCopy(structured)
	case *json.RawMessage:
		// The same, by its pointer: none is written as null, as for the value.
		if structured == nil {
			taken.structured = rawCopy(nil)
		} else {
			taken.structured = rawCopy(*structured)
		}
	default:
		taken.opaque = true
		if plan.passive {
			if encoded, err := json.Marshal(structured); err == nil {
				taken.structured, taken.opaque = encoded, false
			}
		}
	}
	return taken
}

// rawCopy is JSON the result holds already, copied: with none there, the client is sent null.
func rawCopy(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return []byte("null")
	}
	return bytes.Clone(raw)
}

var (
	rawMessage = reflect.TypeFor[json.RawMessage]()
	jsonNumber = reflect.TypeFor[json.Number]()
	timeTime   = reflect.TypeFor[time.Time]()
)

// The methods encoding/json calls on a value to write it, in one Go version or another:
// MarshalJSON and MarshalText in all, MarshalJSONTo and AppendText from Go 1.27, and IsZero for a
// field tagged omitzero.
var marshalHooks = [...]string{"MarshalJSON", "MarshalJSONTo", "MarshalText", "AppendText", "IsZero"}

// hooked reports whether a type, or its pointer, has a method encoding/json may call.
func hooked(kind reflect.Type) bool {
	has := func(t reflect.Type) bool {
		for _, name := range marshalHooks {
			if _, ok := t.MethodByName(name); ok {
				return true
			}
		}
		return false
	}
	if has(kind) {
		return true
	}
	if kind.Kind() == reflect.Pointer || kind.Kind() == reflect.Interface {
		return false
	}
	return has(reflect.PointerTo(kind))
}

// written is the fields of a struct type that encoding/json writes, each by its path through
// the structs embedded in it. ok is false for a type whose fields can't be told from its
// declaration alone: two of them, at any depth, would be written under one name, and which one
// wins is the encoder's to decide.
type written struct {
	ok     bool
	fields [][]int
	// What their names take in the JSON, with their quotes and colons.
	names int64
}

// A field's name in the JSON that every encoder reads the same way, and that needs no escaping.
var plainName = regexp.MustCompile(`^[A-Za-z0-9_.-]*$`)

// writtenFields reads a struct type's fields as encoding/json does: an exported field under its
// name or its tag's, not one tagged "-"; an embedded struct's fields as the outer struct's own.
// Only tags every Go version reads the same way are read: a name of letters, digits, "_", "."
// and "-", with omitempty or omitzero. With any other tag (a quoted name, string, an option
// only a later encoding/json knows), which fields are written is the encoder's to say.
func writtenFields(kind reflect.Type) *written {
	out := &written{}
	names := map[string]bool{}
	var read func(kind reflect.Type, path []int, depth int) bool
	read = func(kind reflect.Type, path []int, depth int) bool {
		if depth > 8 {
			return false
		}
		for i := 0; i < kind.NumField(); i++ {
			field := kind.Field(i)
			embedded := field.Type
			if embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}
			if field.Anonymous {
				if !field.IsExported() && embedded.Kind() != reflect.Struct {
					continue
				}
			} else if !field.IsExported() {
				continue
			}
			tag := field.Tag.Get("json")
			if tag == "-" {
				continue
			}
			name, options, _ := strings.Cut(tag, ",")
			if !plainName.MatchString(name) {
				return false
			}
			for options != "" {
				var option string
				option, options, _ = strings.Cut(options, ",")
				if option != "omitempty" && option != "omitzero" {
					return false
				}
			}
			index := append(slices.Clone(path), i)
			if field.Anonymous && name == "" && embedded.Kind() == reflect.Struct {
				if !read(embedded, index, depth+1) {
					return false
				}
				continue
			}
			if name == "" {
				name = field.Name
			}
			if names[name] {
				return false
			}
			names[name] = true
			out.fields = append(out.fields, index)
			// Its quotes, its colon and a comma.
			out.names += int64(len(name)) + 4
		}
		return true
	}
	out.ok = read(kind, nil, 0)
	return out
}

// measure walks a value to see whether it is passive, and how large its JSON is at most.
type measure struct {
	seen   int
	size   int64
	fields map[reflect.Type]*written
}

// passive reports whether a value can be written as JSON without running any code of the app's:
// it is made of structs, maps with string keys, slices, arrays, strings, numbers, booleans and
// nil, none of a type with a method encoding/json may call (json.RawMessage, json.Number and
// time.Time apart, whose methods are Go's). Of a struct it reads the fields encoding/json
// writes and no other: a field left out of the JSON may be one the app is changing meanwhile.
// It looks at no more than 10,000 values, 32 levels deep: past that the answer is no.
func (m *measure) passive(value reflect.Value, depth int) bool {
	if m.seen++; m.seen > 10_000 || depth > 32 {
		return false
	}
	// A comma, or a bracket's other half.
	m.size++
	if !value.IsValid() {
		m.size += 4
		return true
	}
	kind := value.Type()
	if kind.Kind() == reflect.Pointer && (kind.Elem() == rawMessage || kind.Elem() == jsonNumber || kind.Elem() == timeTime) {
		// A pointer to one of Go's own: an optional timestamp, say.
		if value.IsNil() {
			m.size += 4
			return true
		}
		value, kind = value.Elem(), kind.Elem()
	}
	switch kind {
	case rawMessage:
		m.size += rawSize(value.Bytes())
		return true
	case jsonNumber:
		m.size += int64(value.Len()) + 2
		return true
	case timeTime:
		m.size += 40
		return true
	}
	if hooked(kind) {
		return false
	}
	switch value.Kind() {
	case reflect.Bool:
		m.size += 5
		return true
	case reflect.Int8, reflect.Uint8:
		m.size += 4
		return true
	case reflect.Int16, reflect.Uint16:
		m.size += 6
		return true
	case reflect.Int32, reflect.Uint32:
		m.size += 11
		return true
	case reflect.Int, reflect.Int64, reflect.Uint, reflect.Uint64, reflect.Uintptr:
		m.size += 20
		return true
	case reflect.Float32, reflect.Float64:
		// A float's longest: its digits, point, exponent and signs.
		m.size += 25
		return true
	case reflect.String:
		m.size += jsonStringSize(value.String())
		return true
	case reflect.Pointer, reflect.Interface:
		if value.IsNil() {
			m.size += 4
			return true
		}
		return m.passive(value.Elem(), depth+1)
	case reflect.Slice, reflect.Array:
		if value.Kind() == reflect.Slice && value.IsNil() {
			m.size += 4
			return true
		}
		m.size += 2
		if element := kind.Elem(); element.Kind() == reflect.Uint8 {
			if hooked(element) {
				return false
			}
			// A slice of bytes is written as base64 text; an array of them as numbers.
			if value.Kind() == reflect.Slice {
				m.size += (int64(value.Len()) + 2) / 3 * 4
			} else {
				m.size += int64(value.Len()) * 4
			}
			return true
		}
		for i := 0; i < value.Len(); i++ {
			if !m.passive(value.Index(i), depth+1) {
				return false
			}
		}
		return true
	case reflect.Map:
		if kind.Key().Kind() != reflect.String || hooked(kind.Key()) {
			return false
		}
		if value.IsNil() {
			m.size += 4
			return true
		}
		m.size += 2
		for iter := value.MapRange(); iter.Next(); {
			m.size += jsonStringSize(iter.Key().String()) + 1
			if !m.passive(iter.Value(), depth+1) {
				return false
			}
		}
		return true
	case reflect.Struct:
		fields := m.fields[kind]
		if fields == nil {
			fields = writtenFields(kind)
			m.fields[kind] = fields
		}
		if !fields.ok {
			return false
		}
		m.size += 2 + fields.names
		for _, index := range fields.fields {
			// Through a nil pointer to an embedded struct there is no field: nothing is written.
			field, err := value.FieldByIndexErr(index)
			if err != nil {
				continue
			}
			if !m.passive(field, depth+1) {
				return false
			}
		}
		return true
	}
	return false
}

// rawSize is the most JSON takes once encoding/json has written it inside other JSON: it
// escapes <, > and & and the line separators there too, and writes none as null.
func rawSize(raw []byte) int64 {
	if len(raw) == 0 {
		return 4
	}
	size := int64(len(raw))
	for i := 0; i < len(raw); i++ {
		switch c := raw[i]; {
		case c == '<', c == '>', c == '&':
			size += 5
		case c == 0xe2 && i+2 < len(raw) && raw[i+1] == 0x80 && (raw[i+2] == 0xa8 || raw[i+2] == 0xa9):
			size += 3
		}
	}
	return size
}

// jsonStringSize is the most a string takes as JSON, with its quotes: what encoding/json
// escapes takes six bytes (a control character, <, > and &, a line separator, a byte that isn't
// UTF-8), or two where there is a short escape (a quote, a backslash, a tab, a line's end).
func jsonStringSize(text string) int64 {
	size := int64(len(text)) + 2
	for i := 0; i < len(text); {
		c := text[i]
		if c < utf8.RuneSelf {
			switch {
			case c == '"', c == '\\', c == '\n', c == '\r', c == '\t', c == '\b', c == '\f':
				size++
			case c < 0x20, c == '<', c == '>', c == '&':
				size += 5
			}
			i++
			continue
		}
		r, width := utf8.DecodeRuneInString(text[i:])
		switch {
		case r == utf8.RuneError && width == 1:
			size += 5
		case r == 0x2028 || r == 0x2029:
			size += 3
		}
		i += width
	}
	return size
}

func blockValue(block mcp.Content) *jsonv.Object {
	out := jsonv.NewObject()
	file := func(kind, mimeType string, data []byte) {
		out.Set("type", kind)
		out.Set("mimeType", jsonv.ValidString(mimeType))
		out.Set("data", jsonv.Blob{Bytes: int64(len(data))})
	}
	text := func(key, value string) {
		if value != "" {
			out.Set(key, jsonv.ValidString(value))
		}
	}
	// Another kind, or a block that is nil, keeps only a type: its fields could hold anything.
	out.Set("type", "unknown")
	switch b := block.(type) {
	case *mcp.TextContent:
		if b != nil {
			out.Set("type", "text")
			out.Set("text", jsonv.ValidString(b.Text))
		}
	case *mcp.ImageContent:
		if b != nil {
			file("image", b.MIMEType, b.Data)
		}
	case *mcp.AudioContent:
		if b != nil {
			file("audio", b.MIMEType, b.Data)
		}
	case *mcp.ResourceLink:
		if b != nil {
			out.Set("type", "resource_link")
			text("uri", b.URI)
			text("name", b.Name)
			text("mimeType", b.MIMEType)
		}
	case *mcp.EmbeddedResource:
		if b != nil {
			out.Set("type", "resource")
			if b.Resource != nil {
				resource := jsonv.NewObject()
				resource.Set("uri", jsonv.ValidString(b.Resource.URI))
				if b.Resource.MIMEType != "" {
					resource.Set("mimeType", jsonv.ValidString(b.Resource.MIMEType))
				}
				if b.Resource.Text != "" {
					resource.Set("text", jsonv.ValidString(b.Resource.Text))
				} else if b.Resource.Blob != nil {
					resource.Set("blob", jsonv.Blob{Bytes: int64(len(b.Resource.Blob))})
				}
				out.Set("resource", resource)
			}
		}
	case *mcp.ToolUseContent:
		out.Set("type", "tool_use")
	case *mcp.ToolResultContent:
		out.Set("type", "tool_result")
	}
	return out
}

// value is the snapshot as the result's JSON, its structured content read now.
func (s *snapshot) value() *jsonv.Object {
	out := jsonv.NewObject()
	out.Set("content", s.blocks)
	if s.opaque {
		out.Set("structuredContent", jsonv.NotJSON{})
	} else if s.structured != nil {
		structured, err := jsonv.Decode(s.structured)
		if err != nil {
			structured = jsonv.NotJSON{}
		}
		out.Set("structuredContent", structured)
	}
	if s.isError {
		out.Set("isError", true)
	}
	return out
}

// who waits for Identify's answer, until its deadline: one that came later doesn't count, though
// it came before anyone looked.
func (call *running) who() *identified {
	if call.identified == nil {
		return nil
	}
	late := &identified{why: "took longer than its deadline"}
	timer := time.NewTimer(time.Until(call.deadline))
	defer timer.Stop()
	var answer identified
	select {
	case answer = <-call.identified:
	case <-timer.C:
		if call.gate.expire() {
			return late
		}
		// Back in time: only the reading of its answer is left, which is the SDK's own work.
		answer = <-call.identified
	}
	// At its deadline it is late, as in the other SDKs.
	if !answer.at.Before(call.deadline) {
		return late
	}
	return &answer
}

// build waits for Identify, at most a second after the tool returned, builds the call's record
// and hands it to the client.
func (w *instrumented) build(call *running, how outcome, took time.Duration) {
	who := call.who()
	call.stop()
	record := jsonv.NewObject()
	record.Set("callId", call.callID)
	record.Set("capturedAt", call.capturedAt)
	record.Set("toolName", jsonv.ValidString(call.toolName))
	record.Set("status", how.status)
	record.Set("durationMs", jsonv.Int(int64(math.Round(float64(max(took, 0))/float64(time.Millisecond)))))
	var diagnostic *bridge.Report
	ids := jsonv.NewObject()
	record.Set("diagnostics", false)
	// The IDs: Identify's, then the capture's inside the call, which win, each by itself. One the
	// capture gives that isn't valid drops the event, as invalid_id.
	captured := jsonv.NewObject()
	if call.agent != nil {
		captured = call.agent.IDs
	}
	if call.session != nil {
		id := call.session.id
		if call.session.source != "protocol" && who != nil {
			// Tied to what Identify gave, the same on every call of a conversation. The capture's
			// IDs stand in only where Identify failed: they are the one call's, which would leave
			// its session for them. Read before they join Identify's, below.
			whose := who.ids
			if who.why != "" {
				whose = captured
			}
			id = tied(id, whose)
		}
		record.Set("sessionId", id)
		record.Set("sessionSource", call.session.source)
	}
	if who != nil {
		if who.why != "" {
			// Limited diagnostics, unless a capture inside the call gave each ID Identify last
			// returned in time, on any server of the client (a userId before any answer).
			needed := call.gate.requiredKeys()
			if needed == nil {
				needed = []string{"userId"}
			}
			supplied := call.agent != nil
			for _, key := range needed {
				value, _ := captured.Get(key)
				text, isText := value.(string)
				supplied = supplied && isText && core.ValidID(text)
			}
			sent := "as limited diagnostics"
			if supplied {
				sent = "with Capture's IDs"
			}
			record.Set("diagnostics", !supplied)
			diagnostic = &bridge.Report{Code: string(lsquare.CodeIdentifyFailed), Message: "Identify " + who.why + "; the call was sent " + sent + "."}
		} else {
			ids = who.ids
			if who.metadata != nil {
				record.Set("metadata", who.metadata)
			}
		}
	}
	for i := 0; i < captured.Len(); i++ {
		key, value := captured.At(i)
		ids.Set(key, value)
	}
	record.Set("ids", ids)
	if call.agent != nil {
		record.Set("agent", call.agent.Shaped)
		// The turn's reference, from its conversation and turn ID and the call's org.
		var org *string
		if value, has := ids.Get("orgId"); has {
			text, _ := value.(string)
			org = &text
		}
		conversation, _ := captured.Get("conversationId")
		text, _ := conversation.(string)
		turnID := call.agent.Shaped.TurnID()
		if ref, ok := core.TurnRef(org, text, turnID); ok {
			record.Set("turnRef", ref)
		}
	}
	w.mu.Lock()
	server := w.server
	w.mu.Unlock()
	if server != nil {
		record.Set("server", server)
	}
	if call.client != nil {
		record.Set("client", call.client)
	}
	if call.userAgent != "" {
		record.Set("userAgent", jsonv.ValidString(call.userAgent))
	}
	if call.protocol != "" {
		record.Set("protocolVersion", jsonv.ValidString(call.protocol))
	}
	// Recorded whether or not inputs are: turning the extra off is what stops it.
	if call.intent != "" {
		record.Set("intent", jsonv.ValidString(masked(call.intent, call.transport).(string)))
	}
	// The wrapper's own tool has the wrapper's description, which says nothing of the server.
	if call.description != "" && !call.answered {
		record.Set("toolDescription", jsonv.ValidString(call.description))
	}
	// Nor are the parameters of the wrapper's own tool the server's.
	if call.passed != nil && !call.answered {
		record.Set("inputNames", call.passed.names)
		record.Set("undeclaredInputs", jsonv.Int(int64(call.passed.undeclared)))
	}
	if how.empty != nil && !call.answered {
		record.Set("emptyResult", *how.empty)
	}
	if call.instructions != "" {
		// Valid UTF-8 already: made so once, as they were noted.
		record.Set("serverInstructions", call.instructions)
	}
	if call.answered {
		record.Set("extra", "missing_tools")
	}
	if call.inputs {
		holder := jsonv.NewObject()
		if len(bytes.TrimSpace(call.arguments)) > 0 {
			arguments, err := jsonv.Decode(call.arguments)
			if err != nil {
				arguments = jsonv.NotJSON{}
			}
			holder.Set("value", masked(arguments, call.transport))
		}
		record.Set("input", holder)
	}
	if how.failure != nil {
		if message, ok := how.failure.Get("message"); ok {
			if text, isText := message.(string); isText {
				text, known := jsonv.ValidString(text), true
				if how.quotes && !call.inputs {
					text, known = call.given.TakenOut(text)
				}
				if known {
					how.failure.Set("message", text)
				} else {
					how.failure.Delete("message")
				}
			}
		}
		record.Set("error", how.failure)
	}
	if how.round != "" {
		record.Set("round", how.round)
	}
	if how.result != nil {
		holder := jsonv.NewObject()
		holder.Set("value", how.result.value())
		record.Set("result", holder)
	}
	w.client.Record(record, diagnostic)
}

// masked is a call's input, or its intent, without the ID of the connection it came on: that ID
// is a live handle to the session, so wherever a text repeats it, the event has its hash, as it
// does for the session. Only what a text says changes: no key, and nothing of the JSON.
func masked(value jsonv.Value, id string) jsonv.Value {
	if id == "" {
		return value
	}
	switch v := value.(type) {
	case string:
		if strings.Contains(v, id) {
			return strings.ReplaceAll(v, id, sessionHash(id))
		}
	case []jsonv.Value:
		for i, item := range v {
			v[i] = masked(item, id)
		}
	case *jsonv.Object:
		for _, key := range slices.Clone(v.Keys()) {
			item, _ := v.Get(key)
			v.Set(key, masked(item, id))
		}
	}
	return value
}
