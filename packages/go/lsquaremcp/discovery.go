package lsquaremcp

// What a server's tools/list says, for LSquare: that the organization whose app asked has
// connected, and the tools themselves, with the names of the parameters they declare, which are
// also what a call's own are told by. The values a schema holds (defaults, examples, what an enum
// accepts) are never read into it, only how many an enum has: some servers build them for each
// customer. All of it is read from the page as the server gave it, before the extras, and sent in
// the background: the reply goes back as it would have.

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/bridge"
	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/core"
	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/jsonv"
)

const (
	// The most branches of a schema read for its types.
	maxBranches = 20
	// The most entries of a schema's "required" read.
	maxRequired = 10_000
)

// recordList records what a page of the server's tools says, as its own handler gave it, listed at
// at: the tools not sent yet today and, on the first page, that the organization Identify gives has
// connected. What the page holds is read here, before the reply: the rest is a goroutine of its
// own, which ends by Identify's deadline. tracked is nil when there is nothing to record.
func (w *instrumented) recordList(ctx context.Context, request *mcp.ListToolsRequest, page *mcp.ListToolsResult, at time.Time) (tracked bridge.Tracked) {
	// After Shutdown nothing is recorded, and Identify isn't asked.
	if w.client.Ended() {
		return nil
	}
	server := w.serverInfo()
	name := nameOf(server)
	var tools []*jsonv.Object
	for _, tool := range page.Tools {
		if tool == nil || tool.Name == "" || !w.choose(w.options.Discovery, "Discovery", tool.Name) {
			continue
		}
		definition := definitionOf(tool, w.choose(w.options.Descriptions, "Descriptions", tool.Name))
		w.client.Discovery().Keep(name, tool.Name, declaredNames(definition))
		tools = append(tools, definition)
	}
	first := request == nil || request.Params == nil || request.Params.Cursor == ""
	connects := first && w.options.Identify != nil && w.choose(w.options.Discovery, "Discovery", "")
	if len(tools) == 0 && !connects {
		return nil
	}
	done, tracked, ok := w.client.TrackList()
	if !ok {
		return nil
	}
	started := false
	defer func() {
		if !started {
			done()
		}
	}()
	head := func() *jsonv.Object {
		record := jsonv.NewObject()
		record.Set("capturedAt", at.UTC().Format("2006-01-02T15:04:05.000Z"))
		if server != nil {
			record.Set("server", server)
		}
		return record
	}
	day := at.UTC().Format(time.DateOnly)
	var connecting *running
	if connects {
		connecting = w.askForList(ctx, request, at)
	}
	started = true
	go func() {
		defer done()
		w.quietlyList(func() {
			w.client.Discovery().Tools(day, name, tools, func(group, digests []any) bool {
				record := head()
				record.Set("tools", group)
				record.Set("digests", digests)
				return w.client.Announce(tracked, "tools", record)
			})
		})
		// Let go of while Identify runs.
		tools = nil
		if connecting != nil {
			defer connecting.stop()
			w.quietlyList(func() { w.recordConnection(connecting, tracked, day, name, head()) })
		}
	}()
	return tracked
}

// quietlyList is quietly for a step of recording a tool list.
func (w *instrumented) quietlyList(step func()) {
	w.quietlyAs("Recording a tool list failed unexpectedly; its event was dropped.", step)
}

// askForList asks Identify which organization a list is for, with what the request says of who is
// calling, and no tool. A list takes at most half of the hook limit, so calls always have theirs:
// nil when it is taken. What it learns of the ID fields stays out of what the client knows of a
// call's, which has arguments to find them in.
func (w *instrumented) askForList(ctx context.Context, request *mcp.ListToolsRequest, at time.Time) *running {
	release, ok := w.client.AcquireHook(true)
	if !ok {
		return nil
	}
	started := false
	defer func() {
		if !started {
			release()
		}
	}()
	// As a call's event does, it waits for Identify as long as the reply does, a second at most.
	wait := identifyWait
	if timeout := w.client.FlushTimeout(); w.options.FlushBeforeReply && timeout > 0 && timeout < wait {
		wait = timeout
	}
	asking := &running{gate: &gate{ended: at, deadline: at.Add(wait)}, deadline: at.Add(wait), identified: make(chan identified, 1)}
	var (
		meta    mcp.Meta
		session *mcp.ServerSession
		extra   *mcp.RequestExtra
	)
	if request != nil {
		session, extra = request.Session, request.Extra
		if request.Params != nil {
			meta = request.Params.GetMeta()
		}
		// Read now: a reconnect while Identify runs doesn't change them.
		asking.protocol = w.versionOf(request.ProtocolVersion(), session)
	}
	asking.client = clientFrom(meta, session)
	started = true
	w.ask(ctx, asking, release, Call{Request: "tools/list", Arguments: []byte("{}")}, session, extra)
	return asking
}

// recordConnection waits for Identify, a second after the list at most, and queues that the
// organization it gives has connected, unless this process has today. Without an organization
// there is nothing to record, and nothing failed: it is said once, in the log.
func (w *instrumented) recordConnection(connecting *running, tracked bridge.Tracked, day, server string, record *jsonv.Object) {
	who := connecting.who()
	why := who.why
	if why == "" {
		if orgID, _ := who.ids.Get("orgId"); orgID != nil {
			record.Set("orgId", orgID)
			if connecting.client != nil {
				record.Set("client", connecting.client)
			}
			if connecting.protocol != "" {
				record.Set("protocolVersion", jsonv.ValidString(connecting.protocol))
			}
			w.client.Discovery().Connection(day, orgID.(string), server, func() bool {
				return w.client.Announce(tracked, "connection", record)
			})
			return
		}
		why = "gave no OrgID"
	}
	if !w.client.Ended() {
		w.client.WarnOnce("connection-unidentified", "[lsquare] Identify "+why+" for a tools/list, which has no tool name or arguments: an organization that connects isn't recorded until its first call.")
	}
}

// serverInfo is what the server calls itself: nil until it is known.
func (w *instrumented) serverInfo() *jsonv.Object {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.server
}

func nameOf(server *jsonv.Object) string {
	value, _ := server.Get("name")
	name, _ := value.(string)
	return name
}

// A call's parameters.

// passed is what a call passed: the names of its parameters among those its tool declares, and how
// many others.
type passed struct {
	names      []any
	undeclared int
}

// passedNames is what the call passed, of the parameters its tool declares as this process last saw
// it listed: to a client, else to the wrapper itself, else as registered (Options.Tools). Nil when
// they aren't known.
func (w *instrumented) passedNames(toolName string, arguments []byte) *passed {
	server, memory := nameOf(w.serverInfo()), w.client.Discovery()
	names, listed := memory.Parameters(server, toolName)
	if !listed {
		w.mu.Lock()
		entry := w.catalog.plans[toolName]
		names = w.declared[toolName]
		w.mu.Unlock()
		if entry != nil {
			names = declaredNames(definitionOf(entry.tool, false))
			memory.Keep(server, toolName, names)
		}
	}
	if names == nil {
		return nil
	}
	return passedOf(names, arguments)
}

// passedOf tells the names of the arguments' members that are among those declared, in their order,
// and how many aren't: an agent made those up, perhaps from what it was asked, so nothing else is
// said of them. Nil for arguments that aren't an object. No value is read.
func passedOf(declared []string, arguments []byte) *passed {
	out := &passed{names: []any{}}
	at := skipSpace(arguments, 0)
	if at == len(arguments) {
		return out
	}
	if arguments[at] != '{' || !valid(arguments) {
		return nil
	}
	members := jsonv.NewObject()
	eachMember(arguments, at, func(m member) bool {
		name, _ := m.name()
		members.Set(jsonv.ValidString(name), nil)
		return true
	})
	// In the order the other SDKs have them.
	members.IndicesFirst()
	known := make(map[string]bool, len(declared))
	for _, name := range declared {
		known[name] = true
	}
	for _, name := range members.Keys() {
		switch {
		case !known[name]:
			out.undeclared++
		case len(out.names) < core.MaxParameters:
			out.names = append(out.names, name)
		}
	}
	return out
}

// Tools, as listed.

// definitionOf is what a listed tool says of itself: its name, its texts (described: only where its
// descriptions are recorded), its parameters and MCP's hints. The MCP SDK has a readOnlyHint or an
// idempotentHint that is false and one the server didn't give as the same thing, which they are in
// MCP: neither is said.
func definitionOf(tool *mcp.Tool, described bool) *jsonv.Object {
	out := jsonv.NewObject()
	out.Set("name", jsonv.ValidString(tool.Name))
	annotations := tool.Annotations
	if annotations == nil {
		annotations = &mcp.ToolAnnotations{}
	}
	if described {
		title := tool.Title
		if title == "" {
			title = annotations.Title
		}
		if title != "" {
			out.Set("title", jsonv.ValidString(title))
		}
		if tool.Description != "" {
			out.Set("description", jsonv.ValidString(tool.Description))
		}
	}
	if schema, ok := schemaOf(tool).(*jsonv.Object); ok {
		if parameters, known := (schemaReader{schema}).parameters(described); known {
			out.Set("parameters", parameters)
		}
	}
	hints := jsonv.NewObject()
	if annotations.ReadOnlyHint {
		hints.Set("readOnlyHint", true)
	}
	if given := annotations.DestructiveHint; given != nil {
		hints.Set("destructiveHint", *given)
	}
	if annotations.IdempotentHint {
		hints.Set("idempotentHint", true)
	}
	if given := annotations.OpenWorldHint; given != nil {
		hints.Set("openWorldHint", *given)
	}
	if hints.Len() > 0 {
		out.Set("annotations", hints)
	}
	return out
}

// schemaOf is a tool's input schema as the SDK writes it to clients, read back: nil when it can't
// be.
func schemaOf(tool *mcp.Tool) jsonv.Value {
	written, ok := schemaJSON(tool.InputSchema)
	if !ok {
		return nil
	}
	value, err := jsonv.Decode(written)
	if err != nil {
		return nil
	}
	return value
}

// declaredNames are the names of a definition's parameters: nil when they aren't known, or are more
// than an event carries, which were read only in part, so which others it declares isn't known.
func declaredNames(definition *jsonv.Object) []string {
	value, _ := definition.Get("parameters")
	parameters, known := value.([]any)
	if !known || len(parameters) > core.MaxParameters {
		return nil
	}
	names := make([]string, len(parameters))
	for i, parameter := range parameters {
		names[i] = textIn(parameter, "name")
	}
	return names
}

// in is a member of a part of a schema, which can be anything.
func in(value jsonv.Value, key string) (jsonv.Value, bool) {
	object, _ := value.(*jsonv.Object)
	return object.Get(key)
}

func textIn(value jsonv.Value, key string) string {
	item, _ := in(value, key)
	text, _ := item.(string)
	return text
}

// schemaReader reads what a tool's input schema says of its parameters, from its root.
type schemaReader struct{ root *jsonv.Object }

var definitionRef = regexp.MustCompile(`^#/(\$defs|definitions)/([^/]+)$`)

// parameters are the parameters the schema declares, at its root. known is false where it doesn't
// say, by being more than an object with properties (a union, a reference). One more than events
// carry is kept, so what builds the event can tell that some were left out.
func (r schemaReader) parameters(described bool) (list []any, known bool) {
	list = []any{}
	declared, _ := r.root.Get("properties")
	properties, ok := declared.(*jsonv.Object)
	if _, isList := declared.([]any); isList {
		return list, true
	}
	if !ok {
		plain := textIn(r.root, "type") == "object"
		for _, key := range []string{"anyOf", "oneOf", "allOf", "$ref"} {
			plain = plain && !r.root.Has(key)
		}
		return list, plain
	}
	required := map[string]bool{}
	value, _ := r.root.Get("required")
	names, _ := value.([]any)
	for _, item := range names[:min(len(names), maxRequired)] {
		if name, ok := item.(string); ok {
			required[name] = true
		}
	}
	for i := 0; i < properties.Len() && len(list) <= core.MaxParameters; i++ {
		name, given := properties.At(i)
		if !core.IsParameterName(name) {
			continue
		}
		target := r.resolved(given)
		parameter := jsonv.NewObject()
		parameter.Set("name", name)
		set := func(key, text string) {
			if text != "" {
				parameter.Set(key, text)
			}
		}
		set("type", r.typeOf(target))
		if of, ok := r.first(target, "items"); ok {
			set("items", r.typeOf(r.resolved(of)))
		}
		if required[name] {
			parameter.Set("required", true)
		}
		if described {
			if text := textIn(given, "description"); text != "" {
				set("description", text)
			} else {
				set("description", textIn(target, "description"))
			}
		}
		if format, _ := r.first(target, "format"); format != nil {
			text, _ := format.(string)
			set("format", text)
		}
		if count := r.enumCount(target); count > 0 {
			parameter.Set("enumCount", jsonv.Int(int64(count)))
		}
		list = append(list, parameter)
	}
	return list, true
}

// resolved is what a schema is, or what its $ref to one of the root's own definitions is: followed
// once.
func (r schemaReader) resolved(schema jsonv.Value) jsonv.Value {
	match := definitionRef.FindStringSubmatch(textIn(schema, "$ref"))
	if match == nil {
		return schema
	}
	definitions, _ := r.root.Get(match[1])
	found, _ := in(definitions, match[2])
	return found
}

// branches are a schema's alternatives: those of its anyOf or oneOf, or itself.
func (r schemaReader) branches(schema jsonv.Value) []jsonv.Value {
	several, _ := in(schema, "anyOf")
	if several == nil {
		several, _ = in(schema, "oneOf")
	}
	list, ok := several.([]any)
	if !ok {
		return []jsonv.Value{schema}
	}
	out := make([]jsonv.Value, 0, min(len(list), maxBranches))
	for _, item := range list[:min(len(list), maxBranches)] {
		out = append(out, r.resolved(item))
	}
	return out
}

// first is a field of the first alternative that has it, as for a parameter that may also be null.
func (r schemaReader) first(schema jsonv.Value, key string) (jsonv.Value, bool) {
	for _, branch := range r.branches(schema) {
		if value, has := in(branch, key); has {
			return value, true
		}
	}
	return nil, false
}

// typeOf is a schema's type, or its several, joined by "|": "" when it doesn't say.
func (r schemaReader) typeOf(schema jsonv.Value) string {
	var names []string
	for _, branch := range r.branches(schema) {
		value, _ := in(branch, "type")
		several, isList := value.([]any)
		if !isList {
			several = []any{value}
		}
		for _, item := range several[:min(len(several), maxBranches)] {
			if name, _ := item.(string); core.TypeNames[name] && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	return strings.Join(names, "|")
}

// enumCount is how many values a schema lists, in an enum or as alternatives of one each: never
// the values.
func (r schemaReader) enumCount(schema jsonv.Value) int {
	count := 0
	for _, branch := range r.branches(schema) {
		value, _ := in(branch, "enum")
		if values, ok := value.([]any); ok {
			count += len(values)
		} else if _, has := in(branch, "const"); has {
			count++
		}
	}
	return count
}
