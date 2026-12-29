package lsquaremcp

// The User-Agent of the request a call came in: what sent it, for a client that a stateless server
// has no name of.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	lsquare "github.com/theagentexperiencecompany/lsquare/packages/go"
)

const agent = "acme-agent/2.1.0 (cli)"

const askWeather = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"weather","arguments":{"city":"Rome"}}}`

// overHTTP is the shop, instrumented, and the URL it is served at.
func overHTTP(t *testing.T, before lsquare.Options, options *Options, serving *mcp.StreamableHTTPOptions) (*harness, string) {
	t.Helper()
	h := newHarnessWith(t, before, nil, func(h *harness) {
		addShop(h.server, &seen{})
		Instrument(h.server, h.client, options)
	})
	web := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return h.server }, serving))
	t.Cleanup(web.Close)
	return h, web.URL
}

// posted sends one message as a client on 2025-06-18 with this User-Agent, none when it is empty,
// and returns the reply.
func posted(t *testing.T, url, userAgent, message string) string {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, url, strings.NewReader(message))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Mcp-Protocol-Version", legacy)
	// Set to nothing, Go's client sends none of its own.
	request.Header.Set("User-Agent", userAgent)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("%d %v: %s", response.StatusCode, err, body)
	}
	return string(body)
}

func TestAStatelessServerRecordsEachRequestsUserAgent(t *testing.T) {
	h, url := overHTTP(t, lsquare.Options{}, nil, &mcp.StreamableHTTPOptions{Stateless: true})
	for _, sent := range []string{agent, "other/1", ""} {
		if reply := posted(t, url, sent, askWeather); strings.Contains(reply, agent) {
			t.Errorf("the reply says it: %s", reply)
		}
		event := h.latest()
		if got, has := event["userAgent"]; has != (sent != "") || has && got != sent {
			t.Errorf("sent %q, recorded %v", sent, got)
		}
		if _, has := event["client"]; has {
			t.Errorf("a client no one named: %v", event["client"])
		}
	}
	// A call to the wrapper's own tool has it too.
	posted(t, url, agent, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_more_tools","arguments":{"need":"Refund an order."}}}`)
	if event := h.latest(); event["extra"] != "missing_tools" || event["userAgent"] != agent {
		t.Errorf("get_more_tools: %v", event)
	}
}

func TestTheUserAgentStandsBesideTheClient(t *testing.T) {
	h, url := overHTTP(t, lsquare.Options{}, nil, nil)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test-agent", Version: "0.9"}, nil).Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: url}, &mcp.ClientSessionOptions{ProtocolVersion: legacy})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	if _, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "weather", Arguments: raw(`{"city":"Rome"}`)}); err != nil {
		t.Fatal(err)
	}
	event := h.latest()
	client, _ := event["client"].(map[string]any)
	if sent, _ := event["userAgent"].(string); client["name"] != "test-agent" || !strings.HasPrefix(sent, "Go-http-client/") {
		t.Errorf("client %v, User-Agent %v", event["client"], event["userAgent"])
	}
}

func TestNoUserAgentWithoutHTTPNorInLimitedDiagnostics(t *testing.T) {
	h, _, _ := shop(t, legacy, nil)
	if _, err := h.call("weather", map[string]any{"city": "Rome"}); err != nil {
		t.Fatal(err)
	}
	if event := h.one(); event["userAgent"] != nil {
		t.Errorf("in memory: %v", event["userAgent"])
	}
	h, url := overHTTP(t, lsquare.Options{}, &Options{Identify: func(context.Context, Call) (*Identity, error) {
		return nil, errors.New("no auth")
	}}, &mcp.StreamableHTTPOptions{Stateless: true})
	posted(t, url, agent, askWeather)
	if event := h.one(); event["identity"] != "failed" || event["userAgent"] != nil {
		t.Errorf("limited diagnostics: %v", event)
	}
}

func TestBeforeSendMayChangeTheUserAgentOrTakeItOut(t *testing.T) {
	for _, want := range []string{"acme-agent", ""} {
		h, url := overHTTP(t, lsquare.Options{BeforeSend: func(_ context.Context, event *lsquare.Event) (*lsquare.Event, error) {
			if event.UserAgent != agent {
				t.Errorf("the hook is given %q", event.UserAgent)
			}
			event.UserAgent = want
			return event, nil
		}}, nil, &mcp.StreamableHTTPOptions{Stateless: true})
		posted(t, url, agent, askWeather)
		if got, has := h.one()["userAgent"]; has != (want != "") || has && got != want {
			t.Errorf("set to %q, sent %v", want, got)
		}
	}
}
