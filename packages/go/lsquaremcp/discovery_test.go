package lsquaremcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	lsquare "github.com/theagentexperiencecompany/lsquare/packages/go"
	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/contracttest"
	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/core"
	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/jsonv"
)

// The cases every SDK passes: packages/contract/tool-lists.json.

type listedTool struct {
	Name        string
	Title       string
	Description string
	InputSchema json.RawMessage
	Annotations *mcp.ToolAnnotations
}

type listCase struct {
	Name         string
	Connection   json.RawMessage
	Listed       []listedTool
	Descriptions *bool
	Event        json.RawMessage
}

var (
	prose    = regexp.MustCompile(`\{\s*"\$prose":\s*(\d+)\s*\}`)
	repeated = regexp.MustCompile(`\{\s*"\$repeat":\s*\[\s*"([^"]*)",\s*(\d+)\s*\]\s*\}`)
	joined   = regexp.MustCompile(`\{\s*"\$concat":\s*\[\s*"([^"]*)",\s*"([^"]*)"\s*\]\s*\}`)
)

// inFull expands the compact forms packages/contract/cases/README.md describes, in the text: a
// schema keeps its order, and a name its lone surrogate.
func inFull(text []byte) []byte {
	text = prose.ReplaceAllFunc(text, func(match []byte) []byte {
		length, _ := strconv.Atoi(string(prose.FindSubmatch(match)[1]))
		return []byte(`"` + strings.Repeat("lorem ipsum ", (length+11)/12)[:length] + `"`)
	})
	text = repeated.ReplaceAllFunc(text, func(match []byte) []byte {
		parts := repeated.FindSubmatch(match)
		times, _ := strconv.Atoi(string(parts[2]))
		return []byte(`"` + strings.Repeat(string(parts[1]), times) + `"`)
	})
	return joined.ReplaceAll(text, []byte(`"$1$2"`))
}

func TestTheSharedToolLists(t *testing.T) {
	text, err := os.ReadFile(filepath.Join(contracttest.Dir(t), "tool-lists.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		Connections []listCase
		Tools       []listCase
		Calls       []struct {
			Name             string
			InputSchema      json.RawMessage
			Args             json.RawMessage
			InputNames       []string
			UndeclaredInputs int
		}
		Results []struct {
			Name        string
			Result      json.RawMessage
			EmptyResult bool
		}
	}
	if err := json.Unmarshal(inFull(text), &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases.Connections) == 0 || len(cases.Tools) == 0 || len(cases.Calls) == 0 || len(cases.Results) == 0 {
		t.Fatal("no cases")
	}
	const capturedAt = "2026-10-28T00:00:00.000Z"
	sdk := jsonv.NewObject()
	sdk.Set("name", "lsquare")
	sdk.Set("version", "0.2.0")
	sdk.Set("language", "go")
	built := &core.Context{SDK: sdk, Patterns: core.ResolvePatterns(nil), MaxEventBytes: core.DefaultMaxEventBytes}
	var sent [][]byte
	check := func(t *testing.T, draft *core.Draft, failed *core.Failure, want []byte) {
		t.Helper()
		if failed != nil {
			t.Fatalf("dropped as %s", failed.Code)
		}
		event := jsonv.Marshal(draft.Event)
		sent = append(sent, event)
		var got, expected map[string]any
		if json.Unmarshal(event, &got) != nil || json.Unmarshal(want, &expected) != nil {
			t.Fatal("not JSON")
		}
		if got["capturedAt"] != capturedAt {
			t.Errorf("capturedAt is %v", got["capturedAt"])
		}
		delete(got, "capturedAt")
		delete(got, "sdk")
		if _, has := expected["eventId"]; !has {
			if id := fmt.Sprint(got["eventId"]); !regexp.MustCompile(`^t/[0-9a-f]{64}$`).MatchString(id) {
				t.Errorf("the ID is %s", id)
			}
			delete(got, "eventId")
		}
		if !reflect.DeepEqual(got, expected) {
			t.Errorf("the event is\n%s\nwant\n%s", asJSON(got), asJSON(expected))
		}
	}
	for _, c := range cases.Connections {
		t.Run(c.Name, func(t *testing.T) {
			value, _ := jsonv.Decode(c.Connection)
			record := value.(*jsonv.Object)
			record.Set("capturedAt", capturedAt)
			draft, failed := core.BuildConnection(record, built, false)
			check(t, draft, failed, c.Event)
		})
	}
	for _, c := range cases.Tools {
		t.Run(c.Name, func(t *testing.T) {
			tools := []any{}
			for _, tool := range c.Listed {
				if tool.Name == "" {
					continue // As the wrapper does.
				}
				listed := &mcp.Tool{Name: tool.Name, Title: tool.Title, Description: tool.Description, Annotations: tool.Annotations}
				if tool.InputSchema != nil {
					listed.InputSchema = tool.InputSchema
				}
				tools = append(tools, definitionOf(listed, c.Descriptions == nil || *c.Descriptions))
			}
			record := jsonv.NewObject()
			record.Set("capturedAt", capturedAt)
			record.Set("server", named(&mcp.Implementation{Name: "orders", Version: "1.0.0"}))
			record.Set("tools", tools)
			record.Set("digests", []any{"a"})
			draft, failed := core.BuildTools(record, built, false)
			check(t, draft, failed, c.Event)
			// The order of the parameters is the schema's, which a comparison of maps doesn't say.
			if strings.HasPrefix(c.Name, "a tool with its texts") {
				if got := asJSON(declaredNames(tools[0].(*jsonv.Object))); got != `["query","limit","since"]` {
					t.Errorf("the parameters are %s", got)
				}
			}
		})
	}
	for _, c := range cases.Calls {
		t.Run(c.Name, func(t *testing.T) {
			declared := declaredNames(definitionOf(&mcp.Tool{Name: "tool", InputSchema: c.InputSchema}, true))
			got := passedOf(declared, c.Args)
			if got == nil || asJSON(got.names) != asJSON(c.InputNames) || got.undeclared != c.UndeclaredInputs {
				t.Errorf("got %+v, want %v and %d", got, c.InputNames, c.UndeclaredInputs)
			}
		})
	}
	for _, c := range cases.Results {
		t.Run(c.Name, func(t *testing.T) {
			var result mcp.CallToolResult
			if err := json.Unmarshal(c.Result, &result); err != nil {
				t.Fatal(err)
			}
			if got := emptyResult(&result); got == nil || *got != c.EmptyResult {
				t.Errorf("got %s, want %v", asJSON(got), c.EmptyResult)
			}
			// The same, as the JSON mcp.AddTool leaves there.
			if result.StructuredContent != nil {
				result.StructuredContent = json.RawMessage(asJSON(result.StructuredContent))
				if got := emptyResult(&result); got == nil || *got != c.EmptyResult {
					t.Errorf("got %s from raw JSON, want %v", asJSON(got), c.EmptyResult)
				}
			}
		})
	}
	for i, verdict := range contracttest.Ingestion(t, sent) {
		if verdict != "valid" {
			t.Errorf("the ingestion rejects an event as %s: %s", verdict, sent[i])
		}
	}
}

// What a schema says that the shared cases don't have.
func TestWhatASchemaSaysOfItsParameters(t *testing.T) {
	many := func(count int) string {
		var members []string
		for i := range count {
			members = append(members, fmt.Sprintf(`"p%03d":{}`, i))
		}
		return `{"type":"object","properties":{` + strings.Join(members, ",") + `}}`
	}
	for _, test := range []struct {
		name   string
		schema any
		want   string
	}{
		{"none", nil, ""},
		{"not an object", json.RawMessage(`true`), ""},
		{"not JSON", json.RawMessage(`{`), ""},
		{"one that can't be written", map[string]any{"a": func() {}}, ""},
		{"a reference at the root", json.RawMessage(`{"type":"object","$ref":"#/$defs/a"}`), ""},
		{"no type", json.RawMessage(`{}`), ""},
		{"a map's keys, sorted as it is listed", map[string]any{"type": "object", "properties": map[string]any{"b": map[string]any{"type": "string"}, "a": map[string]any{}}}, `[{"name":"a"},{"name":"b","type":"string"}]`},
		{"array indices first, as in the other SDKs", json.RawMessage(`{"properties":{"b":{},"2":{},"1":{}}}`), `[{"name":"1"},{"name":"2"},{"name":"b"}]`},
		{"items of a reference", json.RawMessage(`{"properties":{"a":{"type":["array","null"],"items":{"$ref":"#/$defs/X"}}},"$defs":{"X":{"type":"object"}}}`), `[{"name":"a","type":"array|null","items":"object"}]`},
		{"a null constant, and an empty enum", json.RawMessage(`{"properties":{"a":{"const":null},"b":{"enum":[]}}}`), `[{"name":"a","enumCount":1},{"name":"b"}]`},
	} {
		value, known := definitionOf(&mcp.Tool{Name: "a", InputSchema: test.schema}, true).Get("parameters")
		got := ""
		if known {
			got = string(jsonv.Marshal(value))
		}
		if got != test.want {
			t.Errorf("%s: %s, want %s", test.name, got, test.want)
		}
	}
	// As many as an event carries, and one more, which the event then says it left out: its calls'
	// names aren't told by a list read in part.
	for count, want := range map[int]int{100: 100, 101: 101, 250: 101} {
		definition := definitionOf(&mcp.Tool{Name: "a", InputSchema: json.RawMessage(many(count))}, true)
		value, _ := definition.Get("parameters")
		if got := len(value.([]any)); got != want || (declaredNames(definition) != nil) != (count == 100) {
			t.Errorf("%d parameters: %d read, names %v", count, got, declaredNames(definition))
		}
	}
	// A hint the server gives, and a title among them.
	yes, no := true, false
	tool := &mcp.Tool{Name: "a", Annotations: &mcp.ToolAnnotations{Title: "A", ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: &no, OpenWorldHint: &yes}}
	if got := string(jsonv.Marshal(definitionOf(tool, true))); got != `{"name":"a","title":"A","annotations":{"readOnlyHint":true,"destructiveHint":false,"idempotentHint":true,"openWorldHint":true}}` {
		t.Errorf("the hints: %s", got)
	}
}

func TestTheNamesACallPassed(t *testing.T) {
	declared := []string{"query", "limit", "1"}
	for _, test := range []struct{ arguments, want string }{
		{``, `[] 0`},
		{` `, `[] 0`},
		{`{}`, `[] 0`},
		{`{"limit":1,"other":{"query":2},"query":{"limit":3},"1":4}`, `["1","limit","query"] 1`},
		{`{"query":1,"x":1,"query":2,"x":2}`, `["query"] 1`},
		{`{"qu\u0065ry":1}`, `["query"] 0`},
		{`null`, `none`},
		{`[1]`, `none`},
		{`"query"`, `none`},
		{`{"query":`, `none`},
	} {
		got := "none"
		if passed := passedOf(declared, []byte(test.arguments)); passed != nil {
			got = asJSON(passed.names) + " " + strconv.Itoa(passed.undeclared)
		}
		if got != test.want {
			t.Errorf("%s: %s, want %s", test.arguments, got, test.want)
		}
	}
}

// Through a real server and client.

// of are the events of a kind sent so far.
func (h *harness) of(kind string) []map[string]any {
	h.t.Helper()
	out := []map[string]any{}
	for _, event := range h.events() {
		if event["kind"] == kind {
			out = append(out, event)
		}
	}
	return out
}

// sent is everything LSquare was sent, as text.
func (h *harness) sent() string {
	_ = h.events()
	h.mu.Lock()
	defer h.mu.Unlock()
	var out strings.Builder
	for _, event := range h.raw {
		out.Write(event)
	}
	return out.String()
}

// arrived is how many events LSquare has been sent so far, without waiting for more.
func (h *harness) arrived() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.raw)
}

// connect is a client of the server, in memory.
func connect(t *testing.T, server *mcp.Server) *mcp.ClientSession {
	t.Helper()
	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	serving, err := server.Connect(context.Background(), serverTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serving.Close() })
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "0.9"}, nil).Connect(context.Background(), clientTransport, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func list(t *testing.T, session *mcp.ClientSession) *mcp.ListToolsResult {
	t.Helper()
	page, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func names(event map[string]any) string {
	var out []string
	tools, _ := event["tools"].([]any)
	for _, tool := range tools {
		out = append(out, fmt.Sprint(at(tool, "name")))
	}
	return strings.Join(out, ",")
}

// asks is an Identify that gives an organization, and keeps what it was asked.
type asks struct {
	mu    sync.Mutex
	calls []Call
}

func (a *asks) identify(_ context.Context, call Call) (*Identity, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.calls = append(a.calls, call)
	return &Identity{OrgID: "acme", UserID: "jane", ConversationID: "c1", Metadata: map[string]any{"plan": "pro"}}, nil
}

func (a *asks) lists() []Call {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []Call
	for _, call := range a.calls {
		if call.Request == "tools/list" {
			out = append(out, call)
		}
	}
	return out
}

// addOrders gives a server two tools: one from a struct, one with a schema written by hand.
func addOrders(server *mcp.Server) {
	addTools(server)
	server.RemoveTools("files", "raw")
	server.AddTool(orderTool("status", "The order's status."), func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
}

func orderTool(parameter, description string) *mcp.Tool {
	return &mcp.Tool{Name: "update_order", Title: "Update an order", InputSchema: json.RawMessage(
		`{"type":"object","properties":{"id":{"type":"string"},"` + parameter + `":{"type":"string","description":"` + description + `","enum":["warehouse-canary","shipped"],"default":"default-canary","examples":["example-canary"]}},"required":["id"],"additionalProperties":false}`)}
}

const discoveredTools = `[{"name":"search_orders","description":"Searches the orders of a customer. Ask [EMAIL_1] for access.","parameters":[` +
	`{"name":"query","type":"string","required":true,"description":"what to search for"},{"name":"token","type":"string"}]},` +
	`{"name":"update_order","title":"Update an order","parameters":[` +
	`{"name":"id","type":"string","required":true},{"name":"status","type":"string","enumCount":2,"description":"The order's status."}]}]`

func TestAListRecordsWhoConnectedAndTheTools(t *testing.T) {
	over := func(options *mcp.StreamableHTTPOptions, protocol string, each bool) func(t *testing.T, h *harness, options *Options) *mcp.ClientSession {
		return func(t *testing.T, h *harness, instrument *Options) *mcp.ClientSession {
			build := func() *mcp.Server {
				server := mcp.NewServer(&mcp.Implementation{Name: "orders", Version: "1.2.3"}, nil)
				addOrders(server)
				Instrument(server, h.client, instrument)
				return server
			}
			one := build()
			web := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
				if each {
					return build()
				}
				return one
			}, options))
			t.Cleanup(web.Close)
			return dial(t, &mcp.StreamableClientTransport{Endpoint: web.URL, HTTPClient: &http.Client{Transport: signedIn{}}}, protocol)
		}
	}
	for name, open := range map[string]func(t *testing.T, h *harness, options *Options) *mcp.ClientSession{
		"in memory": func(t *testing.T, h *harness, options *Options) *mcp.ClientSession {
			server := mcp.NewServer(&mcp.Implementation{Name: "orders", Version: "1.2.3"}, nil)
			addOrders(server)
			Instrument(server, h.client, options)
			return connect(t, server)
		},
		"over SSE": func(t *testing.T, h *harness, options *Options) *mcp.ClientSession {
			server := mcp.NewServer(&mcp.Implementation{Name: "orders", Version: "1.2.3"}, nil)
			addOrders(server)
			Instrument(server, h.client, options)
			web := httptest.NewServer(mcp.NewSSEHandler(func(*http.Request) *mcp.Server { return server }, nil))
			t.Cleanup(web.Close)
			return dial(t, &mcp.SSEClientTransport{Endpoint: web.URL}, legacy)
		},
		"over HTTP, with sessions":        over(nil, legacy, false),
		"over HTTP, without":              over(&mcp.StreamableHTTPOptions{Stateless: true}, legacy, false),
		"over HTTP, on the newest":        over(&mcp.StreamableHTTPOptions{Stateless: true}, modern, false),
		"a server built for each request": over(&mcp.StreamableHTTPOptions{Stateless: true}, modern, true),
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarnessWith(t, lsquare.Options{}, nil, func(*harness) {})
			asked := &asks{}
			session := open(t, h, &Options{Identify: asked.identify, ServerInfo: &mcp.Implementation{Name: "orders", Version: "1.2.3"}})
			list(t, session)
			list(t, session)

			connections := h.of("connection")
			if len(connections) != 1 {
				t.Fatalf("%d connections", len(connections))
			}
			event := connections[0]
			fields, app := "capturedAt,client,eventId,kind,orgId,protocolVersion,schemaVersion,sdk,server,source", any("test-agent")
			if name == "over HTTP, without" {
				// Nothing says which app a request of the older protocol comes from, without a session.
				fields, app = strings.Replace(fields, "client,", "", 1), nil
			}
			if got := keys(event); got != fields {
				t.Errorf("a connection's fields are %s, want %s", got, fields)
			}
			day := fmt.Sprint(event["capturedAt"])[:10]
			server := "orders"
			if event["orgId"] != "acme" || event["eventId"] != core.ConnectionID("acme", &server, day) || at(event, "client", "name") != app || at(event, "server", "version") != "1.2.3" {
				t.Errorf("the connection is %s", asJSON(event))
			}
			tools := h.of("tools")
			if len(tools) != 1 {
				t.Fatalf("%d lists of tools", len(tools))
			}
			if got, want := keys(tools[0]), "capturedAt,eventId,kind,redactions,schemaVersion,sdk,server,source,tools"; got != want {
				t.Errorf("a list's fields are %s, want %s", got, want)
			}
			var want any
			_ = json.Unmarshal([]byte(discoveredTools), &want)
			if !reflect.DeepEqual(tools[0]["tools"], want) {
				t.Errorf("the tools are\n%s\nwant\n%s", asJSON(tools[0]["tools"]), asJSON(want))
			}
			lists := asked.lists()
			if len(lists) != 2 || lists[0].ToolName != "" || string(lists[0].Arguments) != "{}" {
				t.Fatalf("Identify was asked %+v", asked.calls)
			}
			if strings.Contains(name, "HTTP") && lists[0].Header.Get("X-Org") != "acme" {
				t.Errorf("the header is %v", lists[0].Header)
			}
			if reported := h.reported(); len(reported) != 0 {
				t.Errorf("reported %v", reported)
			}

			// A call, in the same process: the names of what it passed, by the order it sent them.
			if _, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "update_order", Arguments: raw(`{"status":"shipped","id":"o1","intent":"because"}`)}); err != nil {
				t.Fatal(err)
			}
			call := h.of("tool_call")[0]
			if asJSON(call["inputNames"]) != `["status","id"]` || call["undeclaredInputs"] != nil || call["intent"] != "because" {
				t.Errorf("the call is %s", asJSON(call))
			}
			if last := asked.calls[len(asked.calls)-1]; last.Request != "tools/call" || last.ToolName != "update_order" {
				t.Errorf("Identify was asked about the call as %+v", last)
			}
		})
	}
}

// signedIn sends who is calling with each request, as an app's sign-in would.
type signedIn struct{}

func (signedIn) RoundTrip(request *http.Request) (*http.Response, error) {
	request = request.Clone(request.Context())
	request.Header.Set("X-Org", "acme")
	return http.DefaultTransport.RoundTrip(request)
}

func dial(t *testing.T, transport mcp.Transport, protocol string) *mcp.ClientSession {
	t.Helper()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "0.9"}, nil).Connect(context.Background(), transport, &mcp.ClientSessionOptions{ProtocolVersion: protocol})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// Once a day from a process, whichever of its server objects list them; a tool that changes is sent
// again, alone. Another server's are its own.
func TestAListIsSentOnceADay(t *testing.T) {
	asked := &asks{}
	h := newHarnessWith(t, lsquare.Options{}, nil, func(*harness) {})
	build := func(name string) *mcp.Server {
		server := mcp.NewServer(&mcp.Implementation{Name: name, Version: "1"}, nil)
		addOrders(server)
		Instrument(server, h.client, &Options{Identify: asked.identify, ServerInfo: &mcp.Implementation{Name: name, Version: "1"}})
		return server
	}
	first, second := build("orders"), build("orders")
	one, two := connect(t, first), connect(t, second)
	var wait sync.WaitGroup
	for range 8 {
		for _, session := range []*mcp.ClientSession{one, two} {
			wait.Add(1)
			go func() {
				defer wait.Done()
				_, _ = session.ListTools(context.Background(), nil)
			}()
		}
	}
	wait.Wait()
	if connections, tools := h.of("connection"), h.of("tools"); len(connections) != 1 || len(tools) != 1 || names(tools[0]) != "search_orders,update_order" {
		t.Fatalf("%d connections, %d lists", len(connections), len(tools))
	}
	handler := func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{}, nil
	}
	first.AddTool(orderTool("state", "The order's status."), handler)
	list(t, one)
	tools := h.of("tools")
	if len(tools) != 2 || names(tools[1]) != "update_order" || at(tools[1], "tools", 0, "parameters", 1, "name") != "state" {
		t.Fatalf("after a change: %s", asJSON(tools[1:]))
	}
	if tools[0]["eventId"] == tools[1]["eventId"] {
		t.Error("two lists of tools have the same ID")
	}
	list(t, connect(t, build("billing")))
	if connections, tools := h.of("connection"), h.of("tools"); len(connections) != 2 || len(tools) != 3 || at(tools[2], "server", "name") != "billing" || names(tools[2]) != "search_orders,update_order" {
		t.Errorf("another server: %d connections, lists %s", len(connections), asJSON(tools))
	}
}

// The pages of a listing: each one's tools, and one connection, from the first.
func TestEachPageOfAListIsRecorded(t *testing.T) {
	asked := &asks{}
	h := newHarnessWith(t, lsquare.Options{}, nil, func(h *harness) {
		h.server = mcp.NewServer(&mcp.Implementation{Name: "orders"}, &mcp.ServerOptions{PageSize: 1})
		addOrders(h.server)
		Instrument(h.server, h.client, &Options{Identify: asked.identify})
	})
	page := list(t, h.session)
	if _, err := h.session.ListTools(context.Background(), &mcp.ListToolsParams{Cursor: page.NextCursor}); err != nil {
		t.Fatal(err)
	}
	// Each page is recorded on its own, so either event can come first.
	tools := h.of("tools")
	if len(tools) == 2 && names(tools[0]) > names(tools[1]) {
		tools[0], tools[1] = tools[1], tools[0]
	}
	if len(tools) != 2 || names(tools[0]) != "search_orders" || names(tools[1]) != "update_order" {
		t.Errorf("the lists are %s", asJSON(tools))
	}
	if len(h.of("connection")) != 1 || len(asked.lists()) != 1 {
		t.Errorf("%d connections, Identify asked %d times", len(h.of("connection")), len(asked.lists()))
	}
}

// An Identify that gives no organization for a list: nothing is recorded of it, nothing reported,
// and one warning is logged. The tools are recorded all the same.
func TestAListWithoutAnOrganization(t *testing.T) {
	for name, test := range map[string]struct {
		identify func(ctx context.Context, call Call) (*Identity, error)
		why      string
	}{
		"none":        {func(context.Context, Call) (*Identity, error) { return nil, nil }, "gave no OrgID"},
		"only a user": {func(context.Context, Call) (*Identity, error) { return &Identity{UserID: "jane"}, nil }, "gave no OrgID"},
		"an error":    {func(context.Context, Call) (*Identity, error) { return nil, errors.New("no arguments") }, "returned an error"},
		"a panic": {func(_ context.Context, call Call) (*Identity, error) {
			return nil, errors.New(strings.Split(call.ToolName, "_")[1])
		}, "panicked"},
		"an ended thread": {func(context.Context, Call) (*Identity, error) { runtime.Goexit(); return nil, nil }, "panicked"},
		"an invalid ID":   {func(context.Context, Call) (*Identity, error) { return &Identity{OrgID: "a\x00b"}, nil }, "returned an invalid orgId"},
		"too slow": {func(ctx context.Context, _ Call) (*Identity, error) {
			<-ctx.Done()
			return &Identity{OrgID: "late"}, nil
		}, "took longer than its deadline"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			logged := &warnings{}
			h := newHarness(t, &Options{Identify: test.identify, Extras: Extras{DisableSessions: true, DisableIntent: true, DisableMissingTools: true}}, lsquare.Options{Logger: logged})
			began := time.Now()
			list(t, h.session)
			list(t, h.session)
			if took := time.Since(began); took > 900*time.Millisecond {
				t.Errorf("the lists took %v: they waited for Identify", took)
			}
			if events := h.events(); len(events) != 1 || events[0]["kind"] != "tools" {
				t.Errorf("sent %s", asJSON(events))
			}
			if reported := h.reported(); len(reported) != 0 {
				t.Errorf("reported %v", reported)
			}
			if got, want := logged.all(), "[lsquare] Identify "+test.why+" for a tools/list, which has no tool name or arguments: an organization that connects isn't recorded until its first call."; got != want {
				t.Errorf("logged:\n%s\nwant\n%s", got, want)
			}
		})
	}
	t.Run("no Identify", func(t *testing.T) {
		logged := &warnings{}
		h := newHarness(t, &Options{Extras: Extras{DisableSessions: true, DisableIntent: true, DisableMissingTools: true}}, lsquare.Options{Logger: logged})
		list(t, h.session)
		if events := h.events(); len(events) != 1 || events[0]["kind"] != "tools" || logged.all() != "" {
			t.Errorf("sent %s, logged %q", asJSON(events), logged.all())
		}
	})
}

// With the option off, a tools/list is only a tools/list, and a call's event is what it was.
func TestDiscoveryOff(t *testing.T) {
	asked := &asks{}
	h, _, _ := shop(t, modern, &Options{Discovery: Off, Identify: asked.identify, Tools: []*mcp.Tool{searchTool}})
	list(t, h.session)
	if _, err := h.call("weather", raw(`{"city":"Rome","other":1}`)); err != nil {
		t.Fatal(err)
	}
	event := h.one()
	if _, has := event["inputNames"]; has || event["undeclaredInputs"] != nil || event["kind"] != "tool_call" {
		t.Errorf("the event is %s", asJSON(event))
	}
	if len(asked.lists()) != 0 {
		t.Error("Identify was asked about a list")
	}
}

// Asked for each tool, and with no name for the connection.
func TestDiscoveryIsChosenPerTool(t *testing.T) {
	asked := &asks{}
	h := newHarnessWith(t, lsquare.Options{}, nil, func(h *harness) {
		addOrders(h.server)
		Instrument(h.server, h.client, &Options{Identify: asked.identify, Discovery: func(tool string) bool { return tool == "update_order" }})
	})
	list(t, h.session)
	_, _ = h.call("update_order", raw(`{"id":"1"}`))
	_, _ = h.call("search_orders", raw(`{"query":"x"}`))
	if tools := h.of("tools"); len(tools) != 1 || names(tools[0]) != "update_order" || len(h.of("connection")) != 0 || len(asked.lists()) != 0 {
		t.Errorf("tools %s, %d connections", asJSON(tools), len(h.of("connection")))
	}
	for _, call := range h.of("tool_call") {
		if _, has := call["inputNames"]; has != (call["toolName"] == "update_order") {
			t.Errorf("%v has names: %v", call["toolName"], has)
		}
	}
	logged := &warnings{}
	h = newHarness(t, &Options{Discovery: func(string) bool { panic("no") }, Extras: Extras{DisableSessions: true, DisableIntent: true, DisableMissingTools: true}}, lsquare.Options{Logger: logged})
	list(t, h.session)
	if events := h.events(); len(events) != 0 || logged.all() != "[lsquare] The Discovery function panicked: what it was asked about isn't recorded." {
		t.Errorf("sent %s, logged %s", asJSON(events), logged.all())
	}
}

func TestDescriptionsOffHoldsForAList(t *testing.T) {
	h := newHarnessWith(t, lsquare.Options{}, nil, func(h *harness) {
		addOrders(h.server)
		Instrument(h.server, h.client, &Options{Descriptions: func(tool string) bool { return tool != "update_order" }})
	})
	list(t, h.session)
	tools := h.of("tools")[0]
	want := `[{"name":"id","required":true,"type":"string"},{"enumCount":2,"name":"status","type":"string"}]`
	if keys(at(tools, "tools", 1).(map[string]any)) != "name,parameters" || asJSON(at(tools, "tools", 1, "parameters")) != want {
		t.Errorf("without descriptions: %s", asJSON(at(tools, "tools", 1)))
	}
	if at(tools, "tools", 0, "description") == nil || at(tools, "tools", 0, "parameters", 0, "description") == nil {
		t.Errorf("with them: %s", asJSON(at(tools, "tools", 0)))
	}
}

// With inputs off, a call has the names it passed, and no value of the call's, the schema's or a
// name the agent made up is anywhere in what is sent.
func TestNoValueIsSent(t *testing.T) {
	asked := &asks{}
	h := newHarnessWith(t, lsquare.Options{}, nil, func(h *harness) {
		addOrders(h.server)
		Instrument(h.server, h.client, &Options{Inputs: Off, Results: Off, Identify: asked.identify})
	})
	list(t, h.session)
	_, _ = h.call("search_orders", raw(`{"token":"token-canary","query":"query-canary"}`))
	// One the tool's schema doesn't name, which the SDK refuses.
	_, _ = h.call("update_order", raw(`{"id":"id-canary","name-canary":1,"other-canary":{"id":"deep-canary"}}`))
	sent := h.sent()
	if strings.Contains(sent, "canary") {
		t.Errorf("a value was sent: %s", sent)
	}
	// Each call's event is sent on its own, so they can arrive in either order.
	calls := h.of("tool_call")
	byTool := map[any]map[string]any{}
	for _, call := range calls {
		byTool[call["toolName"]] = call
	}
	first, second := byTool["search_orders"], byTool["update_order"]
	if len(calls) != 2 || asJSON(first["inputNames"]) != `["token","query"]` || first["input"] != nil || first["undeclaredInputs"] != nil {
		t.Errorf("the first call: %s", asJSON(calls))
	}
	if asJSON(second["inputNames"]) != `["id"]` || second["undeclaredInputs"] != float64(2) {
		t.Errorf("the second call: %s", asJSON(second))
	}
}

// Whether a call found anything is said of a completed one, with its results off too, as the tool
// gave it: never of a failed one, or where Discovery is off.
func TestWhetherACallFoundAnythingIsSent(t *testing.T) {
	type orders struct {
		Orders []string `json:"orders"`
		Total  int      `json:"total"`
	}
	type odd struct{ At hooks }
	answers := map[string]func() (*mcp.CallToolResult, error){
		"none": func() (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{StructuredContent: orders{Orders: []string{}}}, nil
		},
		"some": func() (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{StructuredContent: orders{Orders: []string{"order-canary"}, Total: 1}}, nil
		},
		"text": func() (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "[]"}}}, nil
		},
		"odd":    func() (*mcp.CallToolResult, error) { return &mcp.CallToolResult{StructuredContent: odd{}}, nil },
		"failed": func() (*mcp.CallToolResult, error) { return &mcp.CallToolResult{IsError: true}, nil },
		"broken": func() (*mcp.CallToolResult, error) { return nil, errors.New("down") },
	}
	said := func(options *Options, tool string) (map[string]any, *mcp.CallToolResult) {
		h := newHarnessWith(t, lsquare.Options{}, nil, func(h *harness) {
			for name, answer := range answers {
				h.server.AddTool(&mcp.Tool{Name: name, InputSchema: json.RawMessage(`{"type":"object","additionalProperties":false}`)}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) { return answer() })
			}
			mcp.AddTool(h.server, &mcp.Tool{Name: "typed"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, orders, error) {
				return nil, orders{Orders: []string{}}, nil
			})
			// A nil slice is null in the JSON, which doesn't say it was a list: the zero may be the answer.
			mcp.AddTool(h.server, &mcp.Tool{Name: "nil"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, orders, error) {
				return nil, orders{}, nil
			})
			Instrument(h.server, h.client, options)
		})
		list(t, h.session)
		reply, _ := h.call(tool, raw(`{}`))
		if strings.Contains(h.sent(), "canary") {
			t.Errorf("a value was sent: %s", h.sent())
		}
		return h.latest(), reply
	}
	for tool, want := range map[string]any{"none": true, "some": false, "text": true, "typed": true, "nil": false, "odd": nil, "failed": nil, "broken": nil, "get_more_tools": nil} {
		event, reply := said(&Options{Results: Off, Inputs: func(name string) bool { return name == "get_more_tools" }}, tool)
		if event["emptyResult"] != want || event["result"] != nil {
			t.Errorf("%s: %s", tool, asJSON(event))
		}
		if tool == "text" && (reply == nil || len(reply.Content) != 2) {
			t.Errorf("the reply has no ID line beside it: %s", asJSON(reply))
		}
	}
	if event, _ := said(&Options{Discovery: Off}, "none"); event["emptyResult"] != nil {
		t.Errorf("with Discovery off: %s", asJSON(event))
	}
}

// BeforeSend can change whether a call found anything, and leave it out.
func TestBeforeSendGetsWhetherACallFoundAnything(t *testing.T) {
	for _, given := range []*bool{nil, new(bool)} {
		var got *bool
		h := newHarness(t, nil, lsquare.Options{BeforeSend: func(_ context.Context, event *lsquare.Event) (*lsquare.Event, error) {
			if event.Kind == "tool_call" {
				got, event.EmptyResult = event.EmptyResult, given
			}
			return event, nil
		}})
		h.server.AddTool(orderTool("status", ""), func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{}, nil
		})
		if _, err := h.call("update_order", raw(`{"id":"1"}`)); err != nil {
			t.Fatal(err)
		}
		event := h.latest()
		if got == nil || !*got {
			t.Errorf("the hook got %s", asJSON(got))
		}
		if asJSON(event["emptyResult"]) != asJSON(given) {
			t.Errorf("given %s, the event is %s", asJSON(given), asJSON(event))
		}
	}
}

// hooks is a value only the app's own code can write.
type hooks struct{}

func (hooks) MarshalJSON() ([]byte, error) { return []byte(`"canary"`), nil }

// Where a call's names come from, and the calls that have none.
func TestWhatTellsACallsNames(t *testing.T) {
	none := Extras{DisableSessions: true, DisableIntent: true, DisableMissingTools: true}
	first := func(options *Options) map[string]any {
		h := newHarness(t, options, lsquare.Options{})
		if _, err := h.call("search_orders", raw(`{"query":"x"}`)); err != nil {
			t.Fatal(err)
		}
		return h.one()
	}
	if event := first(nil); asJSON(event["inputNames"]) != `["query"]` {
		t.Errorf("before any listing, by the wrapper's own: %v", event["inputNames"])
	}
	if _, has := first(&Options{Extras: none})["inputNames"]; has {
		t.Error("a tool never seen has its parameters known")
	}
	registered := &mcp.Tool{Name: "search_orders", InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{}}}`)}
	if event := first(&Options{Extras: none, Tools: []*mcp.Tool{registered}}); asJSON(event["inputNames"]) != `["query"]` {
		t.Errorf("as registered: %v", event["inputNames"])
	}

	// One that only Options.Tools has: the wrapper answers it, and nothing on the server declares it.
	missing := &mcp.Tool{Name: "get_more_tools", InputSchema: json.RawMessage(`{"type":"object","properties":{"need":{}}}`)}
	h, _, _ := shop(t, modern, &Options{Tools: []*mcp.Tool{missing}})
	list(t, h.session)
	// The wrapper's own inputs are taken out first: they aren't the tool's, nor others.
	_, _ = h.call("weather", raw(`{"city":"Rome","intent":"why","session_id":"`+newSessionID()+`"}`))
	if event := h.latest(); asJSON(event["inputNames"]) != `["city"]` || event["undeclaredInputs"] != nil {
		t.Errorf("weather: %s", asJSON(event))
	}
	// A tool's own session_id is.
	_, _ = h.call("checkout", raw(`{"session_id":"cs_1","item":"book"}`))
	if event := h.latest(); asJSON(event["inputNames"]) != `["session_id","item"]` {
		t.Errorf("checkout: %s", asJSON(event))
	}
	_, _ = h.call("get_more_tools", raw(`{"need":"a printer"}`))
	if event := h.latest(); event["extra"] != "missing_tools" || event["inputNames"] != nil || event["undeclaredInputs"] != nil {
		t.Errorf("get_more_tools: %s", asJSON(event))
	}
	_, _ = h.call("nothing", raw(`{"need":"a printer"}`))
	if event := h.latest(); event["inputNames"] != nil || event["undeclaredInputs"] != nil {
		t.Errorf("a tool that isn't there: %s", asJSON(event))
	}
	_, _ = h.call("same", nil)
	if event := h.latest(); asJSON(event["inputNames"]) != `[]` {
		t.Errorf("a call that passed nothing: %s", asJSON(event))
	}

	// Not on limited diagnostics.
	h = newHarness(t, &Options{Identify: func(context.Context, Call) (*Identity, error) { return nil, errors.New("no") }}, lsquare.Options{Logger: quiet{}})
	list(t, h.session)
	_, _ = h.call("search_orders", raw(`{"query":"x","other":1}`))
	if event := h.latest(); event["identity"] != "failed" || event["inputNames"] != nil || event["undeclaredInputs"] != nil {
		t.Errorf("limited diagnostics: %s", asJSON(event))
	}
}

// A list goes back as the server gives it, whatever is recorded of it.
func TestTheListsReplyIsUnchanged(t *testing.T) {
	for _, protocol := range []string{legacy, modern} {
		none := Extras{DisableSessions: true, DisableIntent: true, DisableMissingTools: true}
		recorded, _, _ := shop(t, protocol, &Options{Extras: none, Identify: (&asks{}).identify})
		plain := unwrapped(t, protocol, &seen{})
		if got, want := asJSON(list(t, recorded.session)), asJSON(list(t, plain.session)); got != want {
			t.Errorf("%s, without extras:\n%s\nwant\n%s", protocol, got, want)
		}
		with, _, _ := shop(t, protocol, &Options{Identify: (&asks{}).identify})
		without, _, _ := shop(t, protocol, &Options{Discovery: Off})
		if got, want := asJSON(list(t, with.session)), asJSON(list(t, without.session)); got != want {
			t.Errorf("%s, with them:\n%s\nwant\n%s", protocol, got, want)
		}
		// What is recorded is the server's own list, before the extras.
		if sent := with.sent(); strings.Contains(sent, "get_more_tools") || strings.Contains(sent, sessionDescription) || strings.Contains(sent, intentDescription) {
			t.Errorf("the extras are recorded as the server's: %s", sent)
		}
	}
	// Nor is an error changed, or anything recorded of it.
	h := newHarnessWith(t, lsquare.Options{}, nil, func(*harness) {})
	failure := errors.New("not now")
	s := serve(t, h, nil, func(*mcp.ListToolsRequest) (*mcp.ListToolsResult, error) { return nil, failure }, echoed)
	if _, err := s.handler(context.Background(), "tools/list", &mcp.ListToolsRequest{}); err != failure || len(h.events()) != 0 {
		t.Errorf("err %v, %d events", err, len(h.events()))
	}
	// A request without parameters, and a list with nothing where a tool should be.
	s = serve(t, h, &Options{Identify: (&asks{}).identify}, func(*mcp.ListToolsRequest) (*mcp.ListToolsResult, error) {
		return &mcp.ListToolsResult{Tools: []*mcp.Tool{nil, {}, {Name: "a", InputSchema: (json.RawMessage)(nil)}}}, nil
	}, echoed)
	if _, err := s.handler(context.Background(), "tools/list", &mcp.ListToolsRequest{}); err != nil || len(h.of("connection")) != 1 || names(h.of("tools")[0]) != "a" {
		t.Errorf("err %v, sent %s", err, asJSON(h.events()))
	}
	if reported := h.reported(); len(reported) != 0 {
		t.Errorf("reported %v", reported)
	}
}

// Flush and Shutdown wait for a list whose Identify is still running, and count only what it gave.
func TestFlushAndShutdownWaitForAList(t *testing.T) {
	start := func(t *testing.T, org string) (h *harness, release chan struct{}, calls *atomic.Int32) {
		release, calls = make(chan struct{}), &atomic.Int32{}
		h = newHarness(t, &Options{Identify: func(ctx context.Context, call Call) (*Identity, error) {
			calls.Add(1)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return &Identity{OrgID: org}, nil
		}}, lsquare.Options{Logger: quiet{}})
		return h, release, calls
	}
	bounded := func(wait time.Duration) context.Context {
		ctx, cancel := context.WithTimeout(context.Background(), wait)
		t.Cleanup(cancel)
		return ctx
	}
	t.Run("an answer that comes", func(t *testing.T) {
		h, release, _ := start(t, "acme")
		list(t, h.session)
		// Not in time for this one: the list's tools are sent, and nothing is pending or lost.
		if got := h.client.Flush(bounded(100 * time.Millisecond)); got.Pending != 0 || got.Failed != 0 || h.arrived() != 1 {
			t.Errorf("a flush meanwhile: %+v", got)
		}
		time.AfterFunc(50*time.Millisecond, func() { close(release) })
		if got := h.client.Flush(bounded(5 * time.Second)); got.Sent != 1 || got.Pending != 0 || got.Failed != 0 {
			t.Errorf("the flush that waited: %+v", got)
		}
		if len(h.of("connection")) != 1 || len(h.reported()) != 0 {
			t.Errorf("sent %s, reported %v", asJSON(h.events()), h.reported())
		}
	})
	t.Run("one that gives nothing", func(t *testing.T) {
		h, release, _ := start(t, "")
		list(t, h.session)
		_ = h.client.Flush(bounded(100 * time.Millisecond))
		time.AfterFunc(50*time.Millisecond, func() { close(release) })
		if got := h.client.Flush(bounded(5 * time.Second)); got != (lsquare.FlushResult{}) {
			t.Errorf("the flush: %+v", got)
		}
	})
	t.Run("a list with no event at all", func(t *testing.T) {
		h, release, _ := start(t, "")
		list(t, h.session)
		_ = h.events()
		// Its tools were sent, and Identify gives no organization: running, then over.
		list(t, h.session)
		if got := h.client.Flush(bounded(100 * time.Millisecond)); got != (lsquare.FlushResult{}) {
			t.Errorf("a flush meanwhile: %+v", got)
		}
		list(t, h.session)
		time.AfterFunc(50*time.Millisecond, func() { close(release) })
		if got := h.client.Shutdown(bounded(5 * time.Second)); got != (lsquare.FlushResult{}) {
			t.Errorf("the shutdown: %+v", got)
		}
	})
	t.Run("Shutdown", func(t *testing.T) {
		h, release, calls := start(t, "acme")
		list(t, h.session)
		_ = h.client.Flush(bounded(100 * time.Millisecond))
		time.AfterFunc(50*time.Millisecond, func() { close(release) })
		if got := h.client.Shutdown(bounded(5 * time.Second)); got.Sent != 1 || got.Failed != 0 {
			t.Errorf("the shutdown: %+v", got)
		}
		before := calls.Load()
		list(t, h.session)
		time.Sleep(20 * time.Millisecond)
		if calls.Load() != before || len(h.reported()) != 0 {
			t.Errorf("after Shutdown Identify was called %d times more, reported %v", calls.Load()-before, h.reported())
		}
	})
	t.Run("a Shutdown that doesn't wait", func(t *testing.T) {
		h, release, _ := start(t, "acme")
		list(t, h.session)
		_ = h.client.Flush(bounded(100 * time.Millisecond))
		if got := h.client.Shutdown(bounded(time.Millisecond)); got.Failed != 0 || got.Sent != 0 {
			t.Errorf("the shutdown: %+v", got)
		}
		// Identify answers after it, in time: its event is dropped, and nobody asked for it.
		close(release)
		time.Sleep(200 * time.Millisecond)
		if h.arrived() != 1 || len(h.reported()) != 0 {
			t.Errorf("%d events sent, reported %v", h.arrived(), h.reported())
		}
	})

}

// The reply waits for the list's events where a call's does, and no longer.
func TestFlushBeforeReplyHoldsForAList(t *testing.T) {
	asked := &asks{}
	h := newHarness(t, &Options{Identify: asked.identify, FlushBeforeReply: true}, lsquare.Options{})
	list(t, h.session)
	if sent := h.arrived(); sent != 2 {
		t.Errorf("%d events were sent before the reply", sent)
	}
	h = newHarness(t, &Options{FlushBeforeReply: true, Identify: func(ctx context.Context, _ Call) (*Identity, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}, lsquare.Options{FlushTimeout: 200 * time.Millisecond, Logger: quiet{}})
	began := time.Now()
	list(t, h.session)
	if took := time.Since(began); took < 150*time.Millisecond || took > 900*time.Millisecond {
		t.Errorf("a slow Identify held the reply for %v", took)
	}
}

// A list takes at most half of the hook limit: calls always have theirs.
func TestAListLeavesCallsTheirHooks(t *testing.T) {
	var lists, calls atomic.Int32
	release := make(chan struct{})
	h := newHarness(t, &Options{Identify: func(ctx context.Context, call Call) (*Identity, error) {
		if call.Request == "tools/list" {
			lists.Add(1)
			select {
			case <-release:
			case <-ctx.Done():
			}
		} else {
			calls.Add(1)
		}
		return &Identity{OrgID: "acme"}, nil
	}}, lsquare.Options{MaxConcurrentHooks: 4})
	for range 5 {
		list(t, h.session)
	}
	if _, err := h.call("search_orders", raw(`{"query":"x"}`)); err != nil {
		t.Fatal(err)
	}
	close(release)
	if event := h.latest(); lists.Load() != 2 || calls.Load() != 1 || event["orgId"] != "acme" {
		t.Errorf("%d lists and %d calls asked Identify, the call is %s", lists.Load(), calls.Load(), asJSON(event))
	}
	if reported := h.reported(); len(reported) != 0 {
		t.Errorf("reported %v", reported)
	}
}

// What Identify gives for a list says nothing of what a call's failed Identify needs from a capture.
func TestAListTeachesNothingOfTheIDs(t *testing.T) {
	h := newHarnessWith(t, lsquare.Options{}, nil, func(h *harness) {
		mcp.AddTool(h.server, &mcp.Tool{Name: "agent"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			h.client.Capture(ctx, lsquare.Turn{UserID: "jane", ConversationID: "c1", Question: "q"})
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil, nil
		})
		Instrument(h.server, h.client, &Options{Identify: func(_ context.Context, call Call) (*Identity, error) {
			if call.Request == "tools/list" {
				return &Identity{OrgID: "acme"}, nil
			}
			return nil, errors.New("no")
		}})
	})
	list(t, h.session)
	if len(h.of("connection")) != 1 {
		t.Fatal("no connection")
	}
	_, _ = h.call("agent", raw(`{}`))
	if event := h.latest(); event["identity"] != nil || event["userId"] != "jane" {
		t.Errorf("the capture's user was not enough: %s", asJSON(event))
	}
}

func TestBeforeSendGetsAList(t *testing.T) {
	var mu sync.Mutex
	got := map[string]lsquare.Event{}
	h := newHarnessWith(t, lsquare.Options{BeforeSend: func(_ context.Context, event *lsquare.Event) (*lsquare.Event, error) {
		mu.Lock()
		defer mu.Unlock()
		got[event.Kind] = *event
		switch event.Kind {
		case "connection":
			event.OrgID, event.EventID, event.UserID, event.Metadata, event.Intent = "other", "x", "jane", map[string]any{"a": 1}, "why"
			event.Client, event.ProtocolVersion = nil, ""
			event.Server = &lsquare.Named{Name: "renamed"}
		case "tools":
			event.OrgID, event.UserID = "other", "jane"
			tools := append([]lsquare.ToolDefinition(nil), event.Tools...)
			parameters := append([]lsquare.ToolParameter(nil), tools[1].Parameters...)
			tools[0].Description, tools[0].Parameters = "", nil
			parameters[0].Description, parameters[0].Type, parameters[1].Format = "for jane@acme.com", "warehouse-canary", "date-time"
			parameters[1].Description = strings.Repeat("a", 301)
			tools[1].Parameters = parameters
			event.Tools = append(tools, lsquare.ToolDefinition{Name: "added", Parameters: []lsquare.ToolParameter{}, Annotations: lsquare.ToolAnnotations{OpenWorldHint: new(bool)}}, lsquare.ToolDefinition{})
		case "tool_call":
			event.InputNames, event.UndeclaredInputs = append(event.InputNames, "jane@acme.com", ""), 0
		}
		return event, nil
	}}, nil, func(h *harness) {
		addOrders(h.server)
		Instrument(h.server, h.client, &Options{Identify: (&asks{}).identify, ServerInfo: &mcp.Implementation{Name: "orders", Version: "1"}})
	})
	list(t, h.session)
	_, _ = h.call("search_orders", raw(`{"query":"x","other":1}`))
	connection, tools, call := h.of("connection")[0], h.of("tools")[0], h.of("tool_call")[0]

	seen := got["connection"]
	if seen.OrgID != "acme" || seen.Client == nil || seen.Client.Name != "test-agent" || seen.Server.Name != "orders" || seen.ProtocolVersion == "" || seen.UserID != "" || seen.Metadata != nil {
		t.Errorf("the hook got the connection %+v", seen)
	}
	if keys(connection) != "capturedAt,eventId,kind,orgId,schemaVersion,sdk,server,source" || connection["orgId"] != "acme" || connection["eventId"] != seen.EventID || at(connection, "server", "name") != "renamed" {
		t.Errorf("the connection is %s", asJSON(connection))
	}

	seen = got["tools"]
	enum := seen.Tools[1].Parameters[1]
	if len(seen.Tools) != 2 || seen.Tools[0].Description != searchTool.Description || !seen.Tools[0].Parameters[0].Required || enum.EnumCount != 2 || enum.Type != "string" || seen.Tools[1].Title != "Update an order" {
		t.Errorf("the hook got the tools %+v", seen.Tools)
	}
	if keys(tools) != "capturedAt,dropped,eventId,kind,redactions,schemaVersion,sdk,server,source,tools,truncated" || at(tools, "dropped", "beforeSend.tools") != "missing_name" || asJSON(tools["truncated"]) != `["tools.parameters.description"]` {
		t.Errorf("the list is %s", asJSON(tools))
	}
	want := `[{"name":"search_orders"},{"name":"update_order","parameters":[{"description":"for [EMAIL_1]","name":"id","required":true},` +
		`{"description":"` + strings.Repeat("a", 300) + `…[+1 chars]","enumCount":2,"format":"date-time","name":"status","type":"string"}],"title":"Update an order"},` +
		`{"annotations":{"openWorldHint":false},"name":"added","parameters":[]}]`
	if text := asJSON(tools["tools"]); text != want {
		t.Errorf("the tools are\n%s\nwant\n%s", text, want)
	}

	seen = got["tool_call"]
	if fmt.Sprint(seen.InputNames, seen.UndeclaredInputs) != "[query jane@acme.com ] 1" && fmt.Sprint(seen.InputNames, seen.UndeclaredInputs) != "[query] 1" {
		t.Errorf("the hook got the names %q and %d", seen.InputNames, seen.UndeclaredInputs)
	}
	if asJSON(call["inputNames"]) != `["query","[EMAIL_1]"]` || call["undeclaredInputs"] != nil {
		t.Errorf("the call is %s", asJSON(call))
	}

	// Dropped by the hook: skipped, and not asked for again.
	var hooked atomic.Int32
	h = newHarness(t, &Options{Identify: (&asks{}).identify}, lsquare.Options{BeforeSend: func(context.Context, *lsquare.Event) (*lsquare.Event, error) {
		hooked.Add(1)
		return nil, nil
	}})
	list(t, h.session)
	if result := h.client.Flush(context.Background()); result.Sent != 0 || result.Failed != 0 || result.Pending != 0 || hooked.Load() != 2 {
		t.Errorf("the flush: %+v", result)
	}
	list(t, h.session)
	if len(h.events()) != 0 || hooked.Load() != 2 {
		t.Errorf("%d events, %d hooks", len(h.events()), hooked.Load())
	}
}

// What the queue refuses isn't remembered as sent: the next list tries again.
func TestAListTheQueueRefusesIsTriedAgain(t *testing.T) {
	h := newHarness(t, &Options{Identify: (&asks{}).identify}, lsquare.Options{MaxQueueBytes: 100})
	for range 2 {
		list(t, h.session)
		_ = h.client.Flush(context.Background())
	}
	if len(h.events()) != 0 || len(h.reported()) != 4 || !strings.HasPrefix(h.reported()[0], "queue_full") {
		t.Errorf("%d events, reported %v", len(h.events()), h.reported())
	}
}

// Whatever its Identify does, a list leaves nothing running.
func TestAListLeavesNoGoroutine(t *testing.T) {
	h := newHarness(t, &Options{Identify: func(ctx context.Context, _ Call) (*Identity, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}, lsquare.Options{Logger: quiet{}, MaxConcurrentHooks: 100})
	list(t, h.session)
	_ = h.events()
	before := runtime.NumGoroutine()
	for range 20 {
		list(t, h.session)
	}
	if during := runtime.NumGoroutine(); during < before+20 {
		t.Errorf("%d goroutines with 20 Identify running, %d before", during, before)
	}
	_ = h.events()
	for deadline := time.Now().Add(3 * time.Second); runtime.NumGoroutine() > before+2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines, %d before", runtime.NumGoroutine(), before)
		}
	}
}

// infos keeps what a dry run logs.
type infos struct {
	quiet
	mu    sync.Mutex
	lines []string
}

func (l *infos) Info(message string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, message)
}

// A dry run says what a list would send, by its fields and size, and nothing it holds.
func TestADryRunOfAList(t *testing.T) {
	logged := &infos{}
	client := lsquare.New(lsquare.Options{DryRun: lsquare.DryRunOn, Logger: logged})
	server := mcp.NewServer(&mcp.Implementation{Name: "orders", Version: "1"}, nil)
	addOrders(server)
	Instrument(server, client, &Options{Identify: (&asks{}).identify, ServerInfo: &mcp.Implementation{Name: "orders", Version: "1"}})
	session := connect(t, server)
	list(t, session)
	_ = client.Shutdown(context.Background())
	logged.mu.Lock()
	defer logged.mu.Unlock()
	if len(logged.lines) != 2 {
		t.Fatalf("logged %q", logged.lines)
	}
	for i, want := range []string{
		`^\[lsquare dry-run\] {"kind":"tools","eventId":"from the tools, the server and the day, hashed","fields":\["server","tools"\],"bytes":\d+,"tools":2,"redactions":{"email":1}}$`,
		`^\[lsquare dry-run\] {"kind":"connection","eventId":"from the organization, the server and the day, hashed","fields":\["client","orgId","protocolVersion","server"\],"bytes":\d+}$`,
	} {
		if !regexp.MustCompile(want).MatchString(logged.lines[i]) {
			t.Errorf("logged %s", logged.lines[i])
		}
	}
}
