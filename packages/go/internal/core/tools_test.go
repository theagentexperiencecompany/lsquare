package core

import (
	"fmt"
	"strings"
	"testing"

	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/contracttest"
	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/jsonv"
)

// The shared cases, packages/contract/tool-lists.json, are run in lsquaremcp, which reads the tools.

func parse(t *testing.T, text string) *jsonv.Object {
	t.Helper()
	value, err := jsonv.Decode([]byte(text))
	if err != nil {
		t.Fatalf("%v: %s", err, text)
	}
	return value.(*jsonv.Object)
}

func listContext(t *testing.T, maxBytes int) *Context {
	return &Context{SDK: parse(t, `{"name":"lsquare","version":"0.2.0","language":"go"}`), Patterns: ResolvePatterns(nil), MaxEventBytes: maxBytes}
}

func toolsRecord(t *testing.T, tools string) *jsonv.Object {
	return parse(t, `{"capturedAt":"`+caseCapturedAt+`","server":{"name":"orders","version":"1"},"digests":["a"],"tools":`+tools+`}`)
}

func accepted(t *testing.T, events ...*jsonv.Object) {
	t.Helper()
	var sent [][]byte
	for _, event := range events {
		sent = append(sent, jsonv.Marshal(event))
	}
	for i, verdict := range contracttest.Ingestion(t, sent) {
		if verdict != "valid" {
			t.Errorf("the ingestion rejects an event as %s: %s", verdict, sent[i])
		}
	}
}

func parametersOf(count int, description string) string {
	list := make([]string, count)
	for i := range list {
		list[i] = fmt.Sprintf(`{"name":"p%03d","type":"string","description":%q}`, i, description)
	}
	return "[" + strings.Join(list, ",") + "]"
}

// Only what an event has a place for is kept of a tool, whatever a record or a hook gives.
func TestAToolKeepsNothingElse(t *testing.T) {
	draft, failed := BuildTools(toolsRecord(t, `[
		{"name":"a","default":"canary","inputSchema":{"canary":1},"title":7,"description":["canary"],"annotations":{"title":"canary","readOnlyHint":"canary","openWorldHint":false},"parameters":[
			{"name":"p","type":"canary","items":"string|canary","format":"a canary","enum":["canary"],"default":"canary","enumCount":-1,"required":"canary"},
			{"name":"q","type":"string|null","items":"object","format":"date-time","enumCount":2,"required":true,"example":"canary"},
			{"name":"r","type":"string|string|string|string|string|string|string|string|string|string|string","enumCount":1.5,"required":false},
			{"name":"`+strings.Repeat("n", 129)+`"},{"name":""},{"type":"string"},"canary"]},
		{"name":"a\u0000b"},{"name":""},{"title":"canary"},null,"canary",
		{"name":"b","annotations":{"title":"x"},"parameters":{"canary":1}}]`), listContext(t, DefaultMaxEventBytes), false)
	if failed != nil {
		t.Fatal(failed.Code)
	}
	want := `[{"name":"a","parameters":[{"name":"p"},{"name":"q","type":"string|null","items":"object","required":true,"format":"date-time","enumCount":2},{"name":"r"}],"annotations":{"openWorldHint":false}},{"name":"b"}]`
	if got := string(jsonv.Marshal(field(draft.Event, "tools"))); got != want {
		t.Errorf("the tools are\n%s\nwant\n%s", got, want)
	}
	if text := string(jsonv.Marshal(draft.Event)); strings.Contains(text, "canary") {
		t.Errorf("a value is in the event: %s", text)
	}
	accepted(t, draft.Event)
}

// A list too big for an event loses its parameters' descriptions, then its parameters.
func TestAListIsMadeToFit(t *testing.T) {
	tools := `[{"name":"a","description":"kept","parameters":` + parametersOf(60, strings.Repeat("d", 200)) + `},{"name":"b","title":"B"}]`
	for _, test := range []struct {
		maxBytes  int
		truncated string
	}{
		{DefaultMaxEventBytes, ``},
		{5_000, `["tools.parameters.description"]`},
		{1_200, `["tools.parameters.description","tools.parameters"]`},
	} {
		draft, failed := BuildTools(toolsRecord(t, tools), listContext(t, test.maxBytes), false)
		if failed != nil {
			t.Fatalf("%d bytes: %s", test.maxBytes, failed.Code)
		}
		got := ""
		if value := field(draft.Event, "truncated"); value != nil {
			got = string(jsonv.Marshal(value))
		}
		if size := jsonv.Size(draft.Event); got != test.truncated || size > test.maxBytes {
			t.Errorf("%d bytes: truncated %s, %d bytes", test.maxBytes, got, size)
		}
		text := string(jsonv.Marshal(draft.Event))
		if strings.Contains(text, "ddd") != (test.truncated == "") || strings.Contains(text, `"p059"`) == strings.Contains(test.truncated, `"tools.parameters"`) || !strings.Contains(text, "kept") {
			t.Errorf("%d bytes: %s", test.maxBytes, text)
		}
		accepted(t, draft.Event)
	}
	if _, failed := BuildTools(toolsRecord(t, tools), listContext(t, 100), false); failed == nil || failed.Code != "too_large" {
		t.Errorf("one that never fits: %+v", failed)
	}
}

func TestAToolHasItsMostParameters(t *testing.T) {
	draft, failed := BuildTools(toolsRecord(t, `[{"name":"a","parameters":`+parametersOf(MaxParameters+1, "d")+`}]`), listContext(t, DefaultMaxEventBytes), false)
	if failed != nil {
		t.Fatal(failed.Code)
	}
	tool := field(draft.Event, "tools").([]any)[0].(*jsonv.Object)
	if got := len(field(tool, "parameters").([]any)); got != MaxParameters || canonical(field(draft.Event, "truncated")) != `["tools.parameters"]` {
		t.Errorf("%d parameters, truncated %s", got, canonical(field(draft.Event, "truncated")))
	}
	accepted(t, draft.Event)
}

// The same from every process that lists the same tools that day, and from no other.
func TestAListsID(t *testing.T) {
	id := func(change func(record *jsonv.Object)) string {
		record := toolsRecord(t, `[{"name":"a"}]`)
		change(record)
		draft, failed := BuildTools(record, listContext(t, DefaultMaxEventBytes), false)
		if failed != nil {
			t.Fatal(failed.Code)
		}
		value, _ := field(draft.Event, "eventId").(string)
		return value
	}
	same := id(func(*jsonv.Object) {})
	if again := id(func(record *jsonv.Object) { record.Set("capturedAt", "2026-10-28T23:59:59.999Z") }); again != same {
		t.Errorf("later the same day: %s, not %s", again, same)
	}
	for name, change := range map[string]func(record *jsonv.Object){
		"another day":     func(record *jsonv.Object) { record.Set("capturedAt", "2026-10-29T00:00:00.000Z") },
		"another server":  func(record *jsonv.Object) { record.Set("server", parse(t, `{"name":"billing","version":"1"}`)) },
		"another version": func(record *jsonv.Object) { record.Set("server", parse(t, `{"name":"orders","version":"2"}`)) },
		"other tools":     func(record *jsonv.Object) { record.Set("digests", []any{"b"}) },
		"more tools":      func(record *jsonv.Object) { record.Set("digests", []any{"a", "b"}) },
	} {
		if other := id(change); other == same {
			t.Errorf("%s has the same ID", name)
		}
	}
	if ConnectionID("a", nil, "2026-10-28") == ConnectionID("a", new(string), "2026-10-28") {
		t.Error("a server without a name has an unnamed one's ID")
	}
}

// What BeforeSend gives back: its identity is restored, and nothing else is kept as it is.
func TestWhatAHookMakesOfAList(t *testing.T) {
	ctx := listContext(t, DefaultMaxEventBytes)
	hooked := `{"eventId":"x","kind":"turn","orgId":"other","userId":"jane","metadata":{"a":1},"schemaVersion":9,"capturedAt":"1999","source":"app","sdk":{},` +
		`"server":{"name":"renamed"},"client":{"name":"app"},"protocolVersion":"1","tools":[{"name":"b","description":"ask jane@acme.com","default":"canary"}]}`

	draft, failed := BuildConnection(parse(t, `{"capturedAt":"`+caseCapturedAt+`","orgId":"jane@acme.com","server":{"name":"orders"}}`), ctx, true)
	if failed != nil {
		t.Fatal(failed.Code)
	}
	id := field(draft.Event, "eventId")
	connection, failed := AfterHook(parse(t, hooked), draft, ctx)
	if failed != nil {
		t.Fatal(failed.Code)
	}
	want := parse(t, `{"eventId":"","schemaVersion":2,"kind":"connection","capturedAt":"`+caseCapturedAt+`","source":"live","sdk":{"name":"lsquare","version":"0.2.0","language":"go"},"orgId":"jane@acme.com","server":{"name":"renamed"},"client":{"name":"app"},"protocolVersion":"1"}`)
	want.Set("eventId", id)
	if got := canonical(connection.Event); got != canonical(want) {
		t.Errorf("the connection is\n%s\nwant\n%s", got, canonical(want))
	}

	draft, failed = BuildTools(toolsRecord(t, `[{"name":"a"}]`), ctx, true)
	if failed != nil {
		t.Fatal(failed.Code)
	}
	id = field(draft.Event, "eventId")
	tools, failed := AfterHook(parse(t, hooked), draft, ctx)
	if failed != nil {
		t.Fatal(failed.Code)
	}
	want = parse(t, `{"eventId":"","schemaVersion":2,"kind":"tools","capturedAt":"`+caseCapturedAt+`","source":"live","sdk":{"name":"lsquare","version":"0.2.0","language":"go"},"server":{"name":"renamed"},"tools":[{"name":"b","description":"ask [EMAIL_1]"}],"redactions":{"email":1}}`)
	want.Set("eventId", id)
	if got := canonical(tools.Event); got != canonical(want) {
		t.Errorf("the list is\n%s\nwant\n%s", got, canonical(want))
	}
	accepted(t, connection.Event, tools.Event)
}

// The names a call's event has are those an event may carry, redacted, and nothing said where
// they aren't known.
func TestACallsInputNames(t *testing.T) {
	names := make([]string, 130)
	for i := range names {
		names[i] = fmt.Sprintf(`"n%03d"`, i)
	}
	for _, test := range []struct{ given, want string }{
		{``, ``},
		{`"inputNames":[]`, `"inputNames":[]`},
		{`"inputNames":["query","jane@acme.com"],"undeclaredInputs":2`, `"inputNames":["query","[EMAIL_1]"],"undeclaredInputs":2`},
		{`"inputNames":["a",7,"","b\u0000","` + strings.Repeat("n", 129) + `",null,{"canary":1}],"undeclaredInputs":0`, `"inputNames":["a"]`},
		{`"inputNames":"canary","undeclaredInputs":"3"`, ``},
		{`"undeclaredInputs":-1`, ``},
		{`"undeclaredInputs":1.5`, ``},
		{`"emptyResult":true`, `"emptyResult":true`},
		{`"emptyResult":false`, `"emptyResult":false`},
		{`"emptyResult":"canary"`, ``},
		{`"inputNames":[` + strings.Join(names, ",") + `]`, `"inputNames":[` + strings.Join(names[:MaxParameters], ",") + `]`},
	} {
		given := `{"callId":"c1","capturedAt":"` + caseCapturedAt + `","toolName":"search","status":"completed","durationMs":1,"ids":{},"diagnostics":false`
		if test.given != "" {
			given += "," + test.given
		}
		draft, failed := BuildCall(parse(t, given+"}"), listContext(t, DefaultMaxEventBytes), false)
		if failed != nil {
			t.Fatalf("%s: %s", test.given, failed.Code)
		}
		got := jsonv.NewObject()
		for _, key := range []string{"inputNames", "undeclaredInputs", "emptyResult"} {
			if value, has := draft.Event.Get(key); has {
				got.Set(key, value)
			}
		}
		if text := string(jsonv.Marshal(got)); text != "{"+test.want+"}" {
			t.Errorf("%s: %s", test.given, text)
		}
		accepted(t, draft.Event)
	}
}

// A placeholder in the server's own name is one no redacted value may share.
func TestAServersPlaceholderIsItsOwn(t *testing.T) {
	ctx := listContext(t, DefaultMaxEventBytes)
	record := func(server string) *jsonv.Object {
		record := toolsRecord(t, `[{"name":"a","description":"Write to ops@acme.com."}]`)
		record.Set("server", parse(t, `{"name":"`+server+`"}`))
		return record
	}
	check := func(name string, draft *Draft, failed *Failure) {
		t.Helper()
		if failed != nil {
			t.Fatalf("%s: %s", name, failed.Code)
		}
		tool := field(draft.Event, "tools").([]any)[0].(*jsonv.Object)
		if got := field(tool, "description"); got != "Write to [EMAIL_2]." {
			t.Errorf("%s: %v", name, got)
		}
	}
	draft, failed := BuildTools(record("[EMAIL_1]"), ctx, false)
	check("without a hook", draft, failed)
	draft, failed = BuildTools(record("[EMAIL_1]"), ctx, true)
	if failed != nil {
		t.Fatal(failed.Code)
	}
	draft, failed = AfterHook(jsonv.Clone(draft.Event).(*jsonv.Object), draft, ctx)
	check("with a hook", draft, failed)
	// One the hook gives the server.
	draft, failed = BuildTools(record("orders"), ctx, true)
	if failed != nil {
		t.Fatal(failed.Code)
	}
	given := jsonv.Clone(draft.Event).(*jsonv.Object)
	given.Set("server", parse(t, `{"name":"[EMAIL_1]"}`))
	draft, failed = AfterHook(given, draft, ctx)
	check("renamed by a hook", draft, failed)
}
