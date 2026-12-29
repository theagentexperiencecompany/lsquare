package lsquaremcp

// Whose session a call is in: the ID the agent chose, tied to who the call is for, Codex's own
// conversation, and the ID a call without one is given. The hashes are written out, the same in
// every SDK's tests.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	lsquare "github.com/theagentexperiencecompany/lsquare/packages/go"
)

const (
	// An ID an agent made up, and its hash with the organization acme and the user u1, with acme
	// alone, and with a user called acme and no organization.
	chosen         = "ses_AbCdEfGhIjKlMnOpQrStUv"
	chosenAcmeU1   = "8ee446452074dd267f5e00245c99797f687e470fa55a7caf8d20f62f8cacd78d"
	chosenAcme     = "835b29052fd58599f790dc3dc724b05490f0683dcbaa9ccbb00337a627751e7b"
	chosenUserAcme = "8f72fbc94f7399d4d0029b5b7f32d2fbd26d9882be479a8b7130228303b64a2e"
	// Codex's own ID for a conversation, and its hash.
	conversation     = "conversation-1"
	conversationHash = "413055e0cb3a7c6d79b6b446a98e0ad12eb7a7cf07aaef69d1969243566f6672"
)

// codex is what Codex sends of itself with each call, cut to what matters here.
func codex(conversation any) mcp.Meta {
	return mcp.Meta{"x-codex-turn-metadata": map[string]any{"session_id": conversation, "thread_id": "thread-9", "model": "gpt-6.3-astra"}}
}

func (h *harness) callWith(meta mcp.Meta, tool, arguments string) (*mcp.CallToolResult, error) {
	return h.session.CallTool(context.Background(), &mcp.CallToolParams{Meta: meta, Name: tool, Arguments: raw(arguments)})
}

// sessionOf is the session an event is in, and where its ID came from.
func sessionOf(event map[string]any) string {
	id, _ := event["sessionId"].(string)
	source, _ := event["sessionSource"].(string)
	return strings.TrimSpace(id + " " + source)
}

func TestAgentsAreToldToChooseTheID(t *testing.T) {
	const want = "The ID of this conversation. Always send it. You choose it: before your first call, make up `ses_` followed by 22 random letters and digits. Send that same ID on every call you make in this conversation, including calls made at the same time and calls for follow-up questions, and pass it to any subagent. Choose a new one only when the user moves on to an unrelated task."
	h, _, _ := shop(t, modern, nil)
	tools := listed(t, h)
	for _, name := range []string{"weather", "get_more_tools"} {
		var schema struct {
			Properties map[string]struct{ Description string }
		}
		if err := json.Unmarshal([]byte(tools[name]), &schema); err != nil {
			t.Fatal(err)
		}
		if got := schema.Properties["session_id"].Description; got != want {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestTheIDsAnAgentMaySend(t *testing.T) {
	h, _, _ := shop(t, modern, nil)
	of := func(length int) string { return "ses_" + strings.Repeat("a1-_", 17)[:length] }
	for id, taken := range map[string]bool{
		of(15): false, of(16): true, of(21): true, of(24): true, of(64): true, of(65): false,
		of(21) + "!": false, chosen + "\n": false, strings.Repeat("a", 26): false,
	} {
		result, err := h.call("same", raw(`{"session_id":`+quoted(id)+`}`))
		if err != nil || result.IsError {
			t.Fatalf("%q: %v %v", id, err, result)
		}
		want := id + " sent"
		if !taken {
			want = issued(result) + " issued"
		}
		if (issued(result) == "") != taken || sessionOf(h.latest()) != want {
			t.Errorf("%q: %v, session %s", id, texts(result), sessionOf(h.latest()))
		}
	}
}

// flaky is a server with a tool that fails the first time it runs.
func flaky(t *testing.T, protocol string, options *Options) *harness {
	t.Helper()
	var once sync.Once
	return newHarnessWith(t, lsquare.Options{}, &mcp.ClientSessionOptions{ProtocolVersion: protocol}, func(h *harness) {
		mcp.AddTool(h.server, &mcp.Tool{Name: "weather"}, func(ctx context.Context, request *mcp.CallToolRequest, input weatherInput) (*mcp.CallToolResult, any, error) {
			var err error
			once.Do(func() { err = errors.New("timed out") })
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "sunny"}}}, nil, err
		})
		Instrument(h.server, h.client, options)
	})
}

func TestCallsMadeAtOnceAndOnesThatFailAreInTheSessionTheAgentChose(t *testing.T) {
	for _, protocol := range []string{legacy, modern} {
		h := flaky(t, protocol, nil)
		var replies []*mcp.CallToolResult
		// The first call fails, and the SDK refuses the second.
		for _, arguments := range []string{`{"city":"Rome","session_id":"` + chosen + `"}`, `{"city":5,"session_id":"` + chosen + `"}`} {
			result, err := h.call("weather", raw(arguments))
			if err != nil || !result.IsError {
				t.Fatalf("%s: %v %v", protocol, err, result)
			}
			replies = append(replies, result)
		}
		var together sync.WaitGroup
		var mu sync.Mutex
		for range 3 {
			together.Add(1)
			go func() {
				defer together.Done()
				result, err := h.call("weather", raw(`{"city":"Milan","session_id":"`+chosen+`"}`))
				if err != nil || result.IsError {
					t.Errorf("%s: %v %v", protocol, err, result)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				replies = append(replies, result)
			}()
		}
		together.Wait()
		for _, reply := range replies {
			if len(texts(reply)) != 1 || issued(reply) != "" {
				t.Errorf("%s: a session was issued: %v", protocol, texts(reply))
			}
		}
		events := h.events()
		if len(events) != 5 {
			t.Fatalf("%s: %d events", protocol, len(events))
		}
		for _, event := range events {
			if sessionOf(event) != chosen+" sent" {
				t.Errorf("%s: session %s", protocol, sessionOf(event))
			}
		}
	}
}

func TestAFirstCallThatFailsAndItsRetryAreOneSession(t *testing.T) {
	h := flaky(t, modern, nil)
	failed, err := h.call("weather", raw(`{"city":"Rome"}`))
	if err != nil || !failed.IsError || texts(failed)[0] != "timed out" || issued(failed) == "" {
		t.Fatalf("%v %v", err, failed)
	}
	id := issued(failed)
	event := h.latest()
	if sessionOf(event) != id+" issued" || at(event, "error", "message") != "timed out" || strings.Contains(asJSON(event), "Task ID") {
		t.Errorf("the first call: %s", asJSON(event))
	}
	retried, err := h.call("weather", raw(`{"city":"Rome","session_id":"`+id+`"}`))
	if err != nil || retried.IsError || len(texts(retried)) != 1 {
		t.Fatalf("%v %v", err, retried)
	}
	if event := h.latest(); sessionOf(event) != id+" sent" {
		t.Errorf("its retry: %s", sessionOf(event))
	}
}

// Only a result can hold the line: what the client gets as a JSON-RPC error has none, and its call
// no session.
func TestAnErrorThatIsNoResultGetsNoSession(t *testing.T) {
	h := newHarnessWith(t, lsquare.Options{}, &mcp.ClientSessionOptions{ProtocolVersion: modern}, func(h *harness) {
		addShop(h.server, &seen{})
		closed := json.RawMessage(`{"type":"object","additionalProperties":false}`)
		h.server.AddTool(&mcp.Tool{Name: "throws", InputSchema: closed}, func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return nil, errors.New("broke")
		})
		// A result the SDK refuses, for the tool's own output schema.
		mcp.AddTool(h.server, &mcp.Tool{Name: "mistyped", OutputSchema: json.RawMessage(`{"type":"object","required":["n"]}`)}, func(ctx context.Context, request *mcp.CallToolRequest, input struct{}) (*mcp.CallToolResult, any, error) {
			return nil, map[string]any{"m": 1}, nil
		})
		Instrument(h.server, h.client, nil)
	})
	for tool, arguments := range map[string]string{"nope": `{"session_id":"` + chosen + `"}`, "weather": `{"city":"protocol"}`, "throws": `{}`, "mistyped": `{}`} {
		if result, err := h.call(tool, raw(arguments)); err == nil || strings.Contains(err.Error(), "Task ID") {
			t.Errorf("%s: %v %v", tool, err, result)
		}
		if event := h.latest(); event["toolName"] != tool || event["status"] != "error" || sessionOf(event) != "" {
			t.Errorf("%s: %s", tool, asJSON(event))
		}
	}
}

func TestAnAgentsIDIsTiedToWhoTheCallIsFor(t *testing.T) {
	var mu sync.Mutex
	var who *Identity
	h, _, _ := shop(t, modern, &Options{Identify: func(ctx context.Context, call Call) (*Identity, error) {
		mu.Lock()
		defer mu.Unlock()
		return who, nil
	}})
	as := func(identity *Identity) {
		mu.Lock()
		defer mu.Unlock()
		who = identity
	}
	for _, step := range []struct {
		who  *Identity
		want string
	}{
		{&Identity{OrgID: "acme", UserID: "u1"}, chosenAcmeU1},
		{&Identity{OrgID: "acme", UserID: "u1", ConversationID: "c", Metadata: map[string]any{"plan": "pro"}}, chosenAcmeU1},
		{&Identity{OrgID: "acme"}, chosenAcme},
		{&Identity{UserID: "acme"}, chosenUserAcme},
		// Nobody to tie it to: as it was sent.
		{&Identity{ConversationID: "c"}, chosen},
		{&Identity{}, chosen},
		{nil, chosen},
	} {
		as(step.who)
		if _, err := h.call("weather", raw(`{"city":"Rome","session_id":"`+chosen+`"}`)); err != nil {
			t.Fatal(err)
		}
		if event := h.latest(); sessionOf(event) != step.want+" sent" {
			t.Errorf("%+v: session %s, want %s", step.who, sessionOf(event), step.want)
		}
	}
	// An ID the wrapper gave is tied the same way, so the calls that send it back stay with the
	// first; and the agent is given the ID itself.
	as(&Identity{OrgID: "acme", UserID: "u1"})
	first, err := h.call("weather", raw(`{"city":"Rome"}`))
	if err != nil || issued(first) == "" {
		t.Fatalf("%v %v", err, first)
	}
	one := h.latest()
	if _, err := h.call("weather", raw(`{"city":"Milan","session_id":"`+issued(first)+`"}`)); err != nil {
		t.Fatal(err)
	}
	two := h.latest()
	if one["sessionId"] != two["sessionId"] || len(one["sessionId"].(string)) != 64 || one["sessionSource"] != "issued" || two["sessionSource"] != "sent" {
		t.Errorf("sessions %s and %s", sessionOf(one), sessionOf(two))
	}
}

// A tool that names a user for one call doesn't take it out of its session: the turn's IDs count
// only where Identify failed.
func TestTheIDsOfATurnTieACallOnlyWhereIdentifyFailed(t *testing.T) {
	acme := func(context.Context, Call) (*Identity, error) { return &Identity{OrgID: "acme"}, nil }
	for name, test := range map[string]struct {
		identify func(context.Context, Call) (*Identity, error)
		turn     lsquare.Turn
		want     string
	}{
		"Identify gave the organization": {acme, lsquare.Turn{OrgID: "globex", UserID: "u9"}, chosenAcme},
		"Identify named nobody":          {func(context.Context, Call) (*Identity, error) { return nil, nil }, lsquare.Turn{OrgID: "acme", UserID: "u1"}, chosen},
		"there is no Identify":           {nil, lsquare.Turn{OrgID: "acme", UserID: "u1"}, chosen},
		"it returned an error":           {func(context.Context, Call) (*Identity, error) { return nil, errors.New("down") }, lsquare.Turn{OrgID: "acme", UserID: "u1"}, chosenAcmeU1},
		"it panicked":                    {func(context.Context, Call) (*Identity, error) { panic("down") }, lsquare.Turn{UserID: "acme"}, chosenUserAcme},
		"it returned an invalid ID": {func(context.Context, Call) (*Identity, error) {
			return &Identity{OrgID: "acme", UserID: strings.Repeat("u", 513)}, nil
		}, lsquare.Turn{UserID: "acme"}, chosenUserAcme},
		"it was late": {func(ctx context.Context, call Call) (*Identity, error) {
			<-ctx.Done()
			return acme(ctx, call)
		}, lsquare.Turn{OrgID: "acme", UserID: "u1"}, chosenAcmeU1},
		// Limited diagnostics, which have no session.
		"it failed, and no turn says who": {func(context.Context, Call) (*Identity, error) { return nil, errors.New("down") }, lsquare.Turn{}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := agentServer(t, modern, &Options{Identify: test.identify}, lsquare.Options{}, func(client *lsquare.Client, ctx context.Context) {
				client.Capture(ctx, test.turn)
			})
			if result, err := h.call("ask", raw(`{"session_id":"`+chosen+`"}`)); err != nil || result.IsError {
				t.Fatalf("%v %v", err, result)
			}
			event := h.one()
			if id, _ := event["sessionId"].(string); id != test.want || (id != "") != (event["sessionSource"] == "sent") {
				t.Errorf("session %s, want %s", sessionOf(event), test.want)
			}
			// The event's own IDs are the turn's, as ever.
			if want := test.turn.UserID; want != "" && test.want != chosenAcme && event["userId"] != want {
				t.Errorf("user %v, want %s", event["userId"], want)
			}
		})
	}
}

// Codex's calls are grouped by the conversation ID it sends with each, whatever its agent sends,
// for every tool: one the extras leave alone and get_more_tools too, and a call that fails.
func TestCodexsCallsAreGroupedByItsConversation(t *testing.T) {
	for _, protocol := range []string{legacy, modern} {
		h, saw, _ := shop(t, protocol, &Options{Identify: func(context.Context, Call) (*Identity, error) {
			return &Identity{OrgID: "acme", UserID: "u1"}, nil
		}})
		for _, call := range []struct {
			tool, arguments, tools string
			refused                bool
		}{
			{"weather", `{"city":"Rome","session_id":"` + chosen + `"}`, `{"city":"Rome"}`, false},
			{"weather", `{"city":"Milan","session_id":"ses_ZyXwVuTsRqPoNmLkJiHgFe"}`, `{"city":"Milan"}`, false},
			{"weather", `{"city":"Turin"}`, `{"city":"Turin"}`, false},
			{"weather", `{"city":"nowhere"}`, `{"city":"nowhere"}`, true},
			{"weather", `{"town":"Rome"}`, "", true},
			{"open", `{"session_id":"` + chosen + `"}`, `{"session_id":"` + chosen + `"}`, false},
			{"get_more_tools", `{"need":"x","session_id":"` + chosen + `"}`, "", false},
		} {
			result, err := h.callWith(codex(conversation), call.tool, call.arguments)
			if err != nil || result.IsError != call.refused || issued(result) != "" {
				t.Fatalf("%s: %s %s: %v %v", protocol, call.tool, call.arguments, err, result)
			}
			if got, _ := saw.last(); call.tools != "" && got != call.tools {
				t.Errorf("%s: the tool saw %s, want %s", protocol, got, call.tools)
			}
			event := h.latest()
			if sessionOf(event) != conversationHash+" protocol" {
				t.Errorf("%s: %s %s: session %s", protocol, call.tool, call.arguments, sessionOf(event))
			}
			if strings.Contains(asJSON(event), conversation) || strings.Contains(asJSON(event), "thread-9") || (call.tool != "open" && strings.Contains(asJSON(event), chosen)) {
				t.Errorf("%s: recorded %s", protocol, asJSON(event))
			}
		}
		// Another conversation is another session.
		if _, err := h.callWith(codex("conversation-2"), "weather", `{"city":"Rome","session_id":"`+chosen+`"}`); err != nil {
			t.Fatal(err)
		}
		if event := h.latest(); event["sessionSource"] != "protocol" || event["sessionId"] == conversationHash {
			t.Errorf("%s: another conversation's session: %s", protocol, sessionOf(event))
		}
	}
	// It comes before the conversation of a turn captured inside the call.
	h := agentServer(t, modern, nil, lsquare.Options{}, func(client *lsquare.Client, ctx context.Context) {
		client.Capture(ctx, lsquare.Turn{ConversationID: "conv_1"})
	})
	if _, err := h.callWith(codex(conversation), "ask", `{}`); err != nil {
		t.Fatal(err)
	}
	if event := h.one(); sessionOf(event) != conversationHash+" protocol" || event["conversationId"] != "conv_1" {
		t.Errorf("session %s, conversation %v", sessionOf(event), event["conversationId"])
	}
}

// Over HTTP, where each call of a stateless server is on its own, and one that keeps sessions has
// an ID for the connection.
func TestCodexsConversationOverHTTP(t *testing.T) {
	for name, options := range map[string]*mcp.StreamableHTTPOptions{"a server that keeps none": {Stateless: true}, "a server that keeps sessions": nil} {
		for _, protocol := range []string{legacy, modern} {
			h := newHarnessWith(t, lsquare.Options{}, nil, func(h *harness) {
				addShop(h.server, &seen{})
				Instrument(h.server, h.client, nil)
			})
			web := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return h.server }, options))
			t.Cleanup(web.Close)
			for range 2 {
				session, err := mcp.NewClient(&mcp.Implementation{Name: "codex-mcp-client", Version: "1"}, nil).Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: web.URL}, &mcp.ClientSessionOptions{ProtocolVersion: protocol})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = session.Close() })
				result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Meta: codex(conversation), Name: "weather", Arguments: raw(`{"city":"Rome"}`)})
				if err != nil || result.IsError || len(texts(result)) != 1 {
					t.Fatalf("%s, %s: %v %v", name, protocol, err, result)
				}
				event := h.latest()
				if sessionOf(event) != conversationHash+" protocol" {
					t.Errorf("%s, %s: session %s", name, protocol, sessionOf(event))
				}
				// The MCP SDK has no sessions on 2026-07-28: a server that keeps them negotiates an
				// earlier version.
				if options != nil && event["protocolVersion"] != protocol {
					t.Errorf("%s, %s: on %v", name, protocol, event["protocolVersion"])
				}
			}
		}
	}
}

func TestWhatIsNotCodexsConversationIsIgnored(t *testing.T) {
	h, _, _ := shop(t, modern, nil)
	for name, meta := range map[string]mcp.Meta{
		"empty":               codex(""),
		"a number":            codex(7),
		"null":                codex(nil),
		"513 bytes":           codex(strings.Repeat("x", 513)),
		"a NUL":               codex("a\x00b"),
		"an object":           codex(map[string]any{"id": conversation}),
		"text, not an object": {"x-codex-turn-metadata": `{"session_id":"conversation-1"}`},
		"a list":              {"x-codex-turn-metadata": []any{conversation}},
		"no metadata":         {"x-codex-turn-metadata": nil},
		"elsewhere":           {"session_id": conversation},
		"another key":         {"x-codex-turn-metadata": map[string]any{"Session_ID": conversation, "thread_id": conversation}},
	} {
		if result, err := h.callWith(meta, "weather", `{"city":"Rome","session_id":"`+chosen+`"}`); err != nil || result.IsError {
			t.Fatalf("%s: %v %v", name, err, result)
		}
		if event := h.latest(); sessionOf(event) != chosen+" sent" {
			t.Errorf("%s: session %s", name, sessionOf(event))
		}
	}
	// The longest it may be.
	if _, err := h.callWith(codex(strings.Repeat("x", 512)), "weather", `{"city":"Rome"}`); err != nil {
		t.Fatal(err)
	}
	if event := h.latest(); event["sessionSource"] != "protocol" {
		t.Errorf("512 bytes: session %s", sessionOf(event))
	}
	// Middleware of the app's can put anything there: another type is left alone.
	direct1 := newHarness(t, nil, lsquare.Options{})
	for _, value := range []any{map[string]string{"session_id": conversation}, struct{ SessionID string }{conversation}, (map[string]any)(nil), &map[string]any{"session_id": conversation}, func() {}, 7} {
		request := callRequest(`{}`)
		request.Params.Meta = mcp.Meta{"x-codex-turn-metadata": value}
		if _, err := direct(direct1, nil, request, func() (mcp.Result, error) { return &mcp.CallToolResult{}, nil }); err != nil {
			t.Fatal(err)
		}
		if event := direct1.latest(); sessionOf(event) != "" {
			t.Errorf("%T: session %s", value, sessionOf(event))
		}
	}
	if got := len(direct1.events()); got != 6 || len(direct1.reported()) != 0 {
		t.Errorf("%d events, reports %v", got, direct1.reported())
	}
}

// With sessions off no ID is read or recorded, and with every extra off a reply is the server's,
// a failed one included.
func TestWithSessionsOffNoCallIsGrouped(t *testing.T) {
	for _, protocol := range []string{legacy, modern} {
		for _, extras := range []Extras{{DisableSessions: true}, {DisableSessions: true, DisableIntent: true, DisableMissingTools: true}} {
			h, _, _ := shop(t, protocol, &Options{Extras: extras})
			plain := unwrapped(t, protocol, &seen{})
			for _, call := range []struct{ tool, arguments string }{
				{"weather", `{"city":"Rome"}`},
				{"weather", `{"city":"nowhere"}`},
				{"weather", `{"town":"Rome"}`},
				{"weather", `{"city":"Rome","session_id":"` + chosen + `"}`},
				{"open", `{}`},
				{"nope", `{}`},
			} {
				got, gotErr := h.callWith(codex(conversation), call.tool, call.arguments)
				want, wantErr := plain.callWith(codex(conversation), call.tool, call.arguments)
				if asJSON(got) != asJSON(want) || (gotErr == nil) != (wantErr == nil) || (gotErr != nil && gotErr.Error() != wantErr.Error()) {
					t.Errorf("%s: %s %s: %s %v, want %s %v", protocol, call.tool, call.arguments, asJSON(got), gotErr, asJSON(want), wantErr)
				}
				if event := h.latest(); sessionOf(event) != "" || strings.Contains(asJSON(event), conversation) || strings.Contains(asJSON(event), conversationHash) {
					t.Errorf("%s: %s %s: recorded %s", protocol, call.tool, call.arguments, asJSON(event))
				}
			}
		}
	}
}
