package lsquaremcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	lsquare "github.com/theagentexperiencecompany/lsquare/packages/go"
)

type customerInput struct {
	Customer string `json:"customer"`
}

// addFailingTools adds a tool for each way a call fails, named after it. Each says which customer
// it was asked for, and whose account that is.
func addFailingTools(server *mcp.Server) {
	schema := json.RawMessage(`{"type":"object","properties":{"customer":{},"note":{}},"additionalProperties":false}`)
	text := func(arguments json.RawMessage) string {
		var input customerInput
		_ = json.Unmarshal(arguments, &input)
		return "No orders for " + input.Customer + ", see Rossi"
	}
	for name, fail := range map[string]func(string) (*mcp.CallToolResult, error){
		"protocol": func(text string) (*mcp.CallToolResult, error) {
			return nil, &jsonrpc.Error{Code: -32000, Message: text}
		},
		"wrapped": func(text string) (*mcp.CallToolResult, error) {
			return nil, fmt.Errorf("%s: %w", text, &jsonrpc.Error{Code: -32001, Message: "gone"})
		},
		"plain": func(text string) (*mcp.CallToolResult, error) { return nil, errors.New(text) },
		"result": func(text string) (*mcp.CallToolResult, error) {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: text}}}, nil
		},
	} {
		server.AddTool(&mcp.Tool{Name: name, InputSchema: schema}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return fail(text(request.Params.Arguments))
		})
	}
	server.AddTool(&mcp.Tool{Name: "scribbles", InputSchema: schema}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		failure := errors.New(text(request.Params.Arguments))
		for i := range request.Params.Arguments {
			request.Params.Arguments[i] = '#'
		}
		return nil, failure
	})
	mcp.AddTool(server, &mcp.Tool{Name: "typed"}, func(ctx context.Context, request *mcp.CallToolRequest, input customerInput) (*mcp.CallToolResult, any, error) {
		return nil, nil, errors.New("No orders for " + input.Customer + ", see Rossi")
	})
	server.AddTool(&mcp.Tool{Name: "works", InputSchema: schema}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, nil
	})
}

func newFailing(t *testing.T, options *Options, before lsquare.Options) *harness {
	t.Helper()
	return newHarnessWith(t, before, nil, func(h *harness) {
		addFailingTools(h.server)
		Instrument(h.server, h.client, options)
	})
}

var acme = map[string]any{"customer": "Acme Ltd"}

// Every way a call fails, under each choice of Errors: its text, whole or without what it quotes
// of the arguments, and its result, which needs the inputs and the results both.
func TestErrorsSaysWhichFailuresHaveTheirText(t *testing.T) {
	const whole, blanked = "No orders for Acme Ltd, see Rossi", "No orders for [INPUT], see Rossi"
	// The MCP SDK's own refusal prints a number as Go does.
	const refused = `validating "arguments": validating root: validating /properties/customer: type: 1.2345678e+07 has type "integer", want "string"`
	for _, test := range []struct {
		name    string
		options Options
		text    string
		refusal string
		result  bool
	}{
		{"nil, both on", Options{}, whole, refused, true},
		{"nil, inputs off", Options{Inputs: Off}, "", "", false},
		{"nil, results off", Options{Results: Off}, "", "", false},
		{"nil, both off", Options{Inputs: Off, Results: Off}, "", "", false},
		{"on, both on", Options{Errors: On}, whole, refused, true},
		{"on, inputs off", Options{Errors: On, Inputs: Off}, blanked, strings.Replace(refused, "1.2345678e+07", "[INPUT]", 1), false},
		{"on, results off", Options{Errors: On, Results: Off}, whole, refused, false},
		{"on, both off", Options{Errors: On, Inputs: Off, Results: Off}, blanked, strings.Replace(refused, "1.2345678e+07", "[INPUT]", 1), false},
		{"off, both on", Options{Errors: Off}, "", "", false},
		{"off, both off", Options{Errors: Off, Inputs: Off, Results: Off}, "", "", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			h := newFailing(t, &test.options, lsquare.Options{})
			// Each tool's error as the event has it, but for its message.
			failures := map[string]map[string]any{
				"protocol":  {"category": "protocol", "code": float64(-32000)},
				"wrapped":   {"category": "protocol", "code": float64(-32001)},
				"plain":     {"category": "thrown", "type": "errors.errorString"},
				"scribbles": {"category": "thrown", "type": "errors.errorString"},
				"result":    {"category": "tool_error"},
				"typed":     {"category": "tool_error"},
				"refused":   {"category": "tool_error"},
			}
			for tool, want := range failures {
				arguments, text := acme, test.text
				switch tool {
				case "refused":
					tool, arguments, text = "typed", map[string]any{"customer": 12345678}, test.refusal
				case "wrapped":
					if text != "" {
						text += ": " + (&jsonrpc.Error{Code: -32001, Message: "gone"}).Error()
					}
				}
				if text != "" {
					want["message"] = text
				}
				_, _ = h.call(tool, arguments)
				event := h.latest()
				if got := asJSON(event["error"]); event["toolName"] != tool || got != asJSON(want) {
					t.Errorf("%v: the error is %s, want %s", event["toolName"], got, asJSON(want))
				}
				if _, has := event["result"]; has != (test.result && want["category"] == "tool_error") {
					t.Errorf("%s: the result is %v", tool, event["result"])
				}
				if _, has := event["input"]; has != (test.options.Inputs == nil) {
					t.Errorf("%s: the input is %v", tool, event["input"])
				}
			}
			if reported := h.reported(); len(reported) != 0 {
				t.Errorf("reported %v", reported)
			}
		})
	}
}

// A function is asked once per call, whatever the tool, and one that panics turns the text off,
// with one warning.
func TestErrorsIsChosenPerTool(t *testing.T) {
	log := &warnings{}
	asked := map[string]int{}
	h := newFailing(t, &Options{Inputs: Off, Errors: func(tool string) bool {
		asked[tool]++
		if tool == "result" {
			panic("no")
		}
		return tool == "plain"
	}}, lsquare.Options{Logger: log})
	for _, tool := range []string{"plain", "protocol", "result", "result", "works"} {
		_, _ = h.call(tool, acme)
		message := at(h.latest(), "error", "message")
		if tool == "plain" && message != "No orders for [INPUT], see Rossi" || tool != "plain" && message != nil {
			t.Errorf("%s: the message is %v", tool, message)
		}
	}
	if got, want := fmt.Sprint(asked), "map[plain:1 protocol:1 result:2 works:1]"; got != want {
		t.Errorf("asked %s, want %s", got, want)
	}
	if got, want := log.all(), "[lsquare] The Errors function panicked: errors aren't recorded for the calls it answered that way."; got != want {
		t.Errorf("warned %q, want %q", got, want)
	}
	// With the inputs and the results on, it takes the error result with it.
	h = newFailing(t, &Options{Errors: func(string) bool { panic("no") }}, lsquare.Options{Logger: quiet{}})
	_, _ = h.call("result", acme)
	if event := h.latest(); asJSON(event["error"]) != `{"category":"tool_error"}` || event["result"] != nil {
		t.Errorf("error %v, result %v", event["error"], event["result"])
	}
}

// The text as it was leaves the wrapper for nobody: neither BeforeSend, nor OnError with the event
// that couldn't be sent, nor the log.
func TestTheOriginalTextIsSeenByNobody(t *testing.T) {
	refuses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer refuses.Close()
	log := &warnings{}
	var mu sync.Mutex
	var hooked, told []string
	note := func(into *[]string, event *lsquare.Event) {
		mu.Lock()
		defer mu.Unlock()
		*into = append(*into, asJSON(event))
	}
	client := lsquare.New(lsquare.Options{
		APIKey: "lsq_test", Endpoint: refuses.URL, DryRun: lsquare.DryRunOff, Logger: log,
		BeforeSend: func(ctx context.Context, event *lsquare.Event) (*lsquare.Event, error) {
			note(&hooked, event)
			return event, nil
		},
		OnError: func(err *lsquare.Error, event *lsquare.Event) { note(&told, event) },
	})
	h := newHarnessWith(t, lsquare.Options{}, nil, func(h *harness) {
		addFailingTools(h.server)
		Instrument(h.server, client, &Options{Errors: On, Inputs: Off})
	})
	for _, tool := range []string{"protocol", "plain", "result"} {
		_, _ = h.call(tool, acme)
	}
	client.Flush(context.Background())
	client.Shutdown(context.Background())
	mu.Lock()
	defer mu.Unlock()
	if len(hooked) != 3 || len(told) != 3 {
		t.Fatalf("BeforeSend got %d events, OnError %d", len(hooked), len(told))
	}
	for _, event := range append(hooked, told...) {
		if strings.Contains(event, "Acme") || !strings.Contains(event, "No orders for [INPUT], see Rossi") {
			t.Errorf("the app got %s", event)
		}
	}
	if strings.Contains(log.all(), "Acme") {
		t.Errorf("logged %q", log.all())
	}
}

// A cancelled call's sentence quotes nothing: it is whole under every choice.
func TestACancelledCallsSentenceIsAlwaysWhole(t *testing.T) {
	const sentence = "The request was cancelled before the tool finished."
	for name, options := range map[string]*Options{"on": {Errors: On, Inputs: Off}, "off": {Errors: Off}, "nil": {Inputs: Off, Results: Off}} {
		h := newHarness(t, nil, lsquare.Options{})
		ctx, cancel := context.WithCancel(context.Background())
		handler := newInstrumented(bridgeOf(h.client), options).middleware(func(context.Context, string, mcp.Request) (mcp.Result, error) {
			cancel()
			return nil, errors.New("cancelled: Acme Ltd")
		})
		_, _ = handler(ctx, "tools/call", callRequest(`{"q":"request","r":"cancelled","s":"Acme Ltd"}`))
		if event := h.one(); asJSON(event["error"]) != asJSON(map[string]any{"category": "timeout", "message": sentence}) {
			t.Errorf("%s: the error is %v", name, event["error"])
		}
	}
}

// Limited diagnostics have no text, and a panic only its type, with Errors on too.
func TestErrorsOnAddsNoTextWhereThereIsNone(t *testing.T) {
	h := newFailing(t, &Options{Errors: On, Inputs: Off, Identify: func(context.Context, Call) (*Identity, error) { return nil, errors.New("no session") }}, lsquare.Options{})
	_, _ = h.call("protocol", acme)
	if event := h.one(); event["identity"] != "failed" || asJSON(event["error"]) != `{"category":"protocol"}` {
		t.Errorf("identity %v, error %v", event["identity"], event["error"])
	}
	h = newHarness(t, nil, lsquare.Options{})
	func() {
		defer func() { _ = recover() }()
		_, _ = direct(h, &Options{Errors: On, Inputs: Off}, callRequest(`{"q":"Acme"}`), func() (mcp.Result, error) { panic("Acme") })
	}()
	if event := h.one(); asJSON(event["error"]) != `{"category":"thrown","type":"panic"}` {
		t.Errorf("the error is %v", event["error"])
	}
}

// With arguments whose text can't be told, the event goes without the failure's.
func TestAFailureWhoseArgumentsCantBeReadHasNoText(t *testing.T) {
	h := newHarness(t, nil, lsquare.Options{})
	for _, arguments := range []string{`{"q":"Acme"`, `{"q":[` + strings.Repeat("0,", 5_000) + `0]}`, `{"q":"` + strings.Repeat("Acme ", 60_000) + `"}`} {
		asked := 0
		want := errors.New("No Acme")
		_, err := direct(h, &Options{Errors: On, Inputs: Off}, callRequest(arguments), func() (mcp.Result, error) {
			asked++
			return nil, want
		})
		if err != want || asked != 1 {
			t.Errorf("the reply is %v, after %d calls", err, asked)
		}
		if event := h.latest(); asJSON(event["error"]) != `{"category":"thrown","type":"errors.errorString"}` {
			t.Errorf("%.20s: the error is %v", arguments, event["error"])
		}
	}
}

// Arguments larger than an event can be are read before the tool runs, and only for what is
// looked for in them: the tool may write over them. What the wrapper takes out of a call for
// itself was never sent to the tool, whose text can't quote it.
func TestLargeArgumentsAreTakenOutToo(t *testing.T) {
	h := newFailing(t, &Options{Errors: On, Inputs: Off}, lsquare.Options{})
	_, _ = h.call("scribbles", map[string]any{"customer": "Acme Ltd", "note": strings.Repeat("\u5f20", 99_000), "intent": "Rossi"})
	if event := h.latest(); at(event, "error", "message") != "No orders for [INPUT], see Rossi" || event["intent"] != "Rossi" {
		t.Errorf("error %v, intent %v", event["error"], event["intent"])
	}
}

// What is kept to take out of a failure's text counts against the queue's limits, and only until
// the call is known to have none.
func TestWhatIsKeptForAFailuresTextIsCounted(t *testing.T) {
	h := newFailing(t, &Options{Errors: On, Inputs: Off}, lsquare.Options{MaxQueueBytes: 4_000})
	long := map[string]any{"customer": "Acme Ltd", "note": strings.Repeat("x", 6_000)}
	_, _ = h.call("works", long)
	if event := h.one(); event["status"] != "completed" {
		t.Errorf("the event is %v", event)
	}
	_, _ = h.call("plain", long)
	if events := h.events(); len(events) != 1 {
		t.Errorf("%d events", len(events))
	}
	if reported := h.reported(); len(reported) != 1 || !strings.HasPrefix(reported[0], "queue_full: ") {
		t.Errorf("reported %v", reported)
	}
	// So does an error result's text, whose result isn't recorded.
	h = newHarness(t, nil, lsquare.Options{MaxQueueBytes: 4_000})
	_, _ = direct(h, &Options{Errors: On, Results: Off}, callRequest(`{}`), func() (mcp.Result, error) {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: strings.Repeat("x", 6_000)}}}, nil
	})
	if events := h.events(); len(events) != 0 {
		t.Errorf("%d events", len(events))
	}
}

// An error is asked for its text once with Errors on, and not at all with it off.
func TestErrorsAsksAnErrorForItsTextOnce(t *testing.T) {
	h := newHarness(t, nil, lsquare.Options{})
	off, on := 0, 0
	_, _ = direct(h, &Options{Errors: Off}, callRequest(`{}`), func() (mcp.Result, error) { return nil, counted{&off} })
	_, _ = direct(h, &Options{Errors: On, Inputs: Off, Results: Off}, callRequest(`{}`), func() (mcp.Result, error) { return nil, counted{&on} })
	if _ = h.events(); off != 0 || on != 1 {
		t.Errorf("asked %d times with the text off, %d times with it on", off, on)
	}
}
