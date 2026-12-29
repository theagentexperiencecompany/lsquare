package core

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/jsonv"
)

// What a server's tool list says: that an organization connected, and the tools themselves, as a
// server gives them to agents, shaped and redacted like any text the app wrote.

const (
	// MaxParameters is the most parameters kept of a tool, and names kept of a call.
	MaxParameters = 100
	// A parameter's name's longest, in characters: a longer one isn't one an agent is meant to write.
	maxParameterName = 128
)

// MCP's hints on what a tool does.
var hintNames = []string{"readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint"}

// TypeNames are JSON Schema's types.
var TypeNames = setOf("string", "number", "integer", "boolean", "array", "object", "null")

var formatRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// isName reports whether the ingestion takes a name: not empty, and without a NUL or a lone
// surrogate, which reached Go as U+FFFD.
func isName(name string) bool {
	return name != "" && strings.IndexByte(name, 0) < 0 && utf8.ValidString(name) && !strings.ContainsRune(name, utf8.RuneError)
}

// IsParameterName reports whether a parameter's name is one an event carries: a short one, so all
// of an event's fit it.
func IsParameterName(name string) bool {
	return isName(name) && !longerThan(name, maxParameterName)
}

// ConnectionID is a connection's event ID: c/ and the SHA-256 of [orgId, server name, day] as
// compact JSON, a server without a name as null. The same from every process an organization
// connects to that day (UTC, YYYY-MM-DD), so they count once.
func ConnectionID(orgID string, server *string, day string) string {
	text := jsonv.AppendString([]byte{'['}, orgID)
	text = append(text, ',')
	if server == nil {
		text = append(text, "null"...)
	} else {
		text = jsonv.AppendString(text, *server)
	}
	text = append(text, ',')
	text = jsonv.AppendString(text, day)
	text = append(text, ']')
	sum := sha256.Sum256(text)
	return "c/" + hex.EncodeToString(sum[:])
}

// toolsID is a list of tools' event ID: t/ and the SHA-256 of the server's name and version, the
// day and each tool's digest, a line of JSON each. The same from every process that lists the same
// tools that day.
func toolsID(server *jsonv.Object, day string, digests []any) string {
	hash := sha256.New()
	name, _ := field(server, "name").(string)
	version, _ := field(server, "version").(string)
	for _, part := range append([]any{name, version, day}, digests...) {
		hash.Write(append(jsonv.Marshal(part), '\n'))
	}
	return "t/" + hex.EncodeToString(hash.Sum(nil))
}

// BuildConnection builds a connection from its record: an object with capturedAt, orgId (checked
// already), server, client and protocolVersion.
func BuildConnection(record *jsonv.Object, ctx *Context, hook bool) (*Draft, *Failure) {
	n := newNotes()
	event := listingHead("connection", record, ctx)
	orgID, _ := field(record, "orgId").(string)
	event.Set("orgId", orgID)
	namedFields(record, event, n)
	var server *string
	if named, ok := asObject(field(event, "server")); ok {
		name, _ := field(named, "name").(string)
		server = &name
	}
	event.Set("eventId", ConnectionID(orgID, server, dayOf(record)))
	return listing(event, NewRedactor(ctx.Patterns, ctx.RedactKeys), n, ctx, hook)
}

// BuildTools builds a list of tools from its record: an object with capturedAt, server, tools (as
// the wrapper read them, neither shaped nor redacted) and digests, one for each, for the event's ID.
func BuildTools(record *jsonv.Object, ctx *Context, hook bool) (*Draft, *Failure) {
	n := newNotes()
	redactor := NewRedactor(ctx.Patterns, ctx.RedactKeys)
	event := listingHead("tools", record, ctx)
	namedFields(pick(record, []string{"server"}), event, n)
	server, _ := asObject(field(event, "server"))
	digests, _ := field(record, "digests").([]any)
	event.Set("eventId", toolsID(server, dayOf(record), digests))
	tools := shapeTools(field(record, "tools"), newState(redactor.secretKeyMatcher()), n)
	// Before any text is redacted: a placeholder in the server's own name is skipped too.
	redactor.reserve(field(event, "server"))
	redactor.reserve(tools)
	event.Set("tools", finishTools(tools, redactor, !hook))
	return listing(event, redactor, n, ctx, hook)
}

// dayOf is the day a record was captured on.
func dayOf(record *jsonv.Object) string {
	at, _ := field(record, "capturedAt").(string)
	return at[:len("2006-01-02")]
}

// listingHead is what a connection and a list of tools start from.
func listingHead(kind string, record *jsonv.Object, ctx *Context) *jsonv.Object {
	head := jsonv.NewObject()
	head.Set("eventId", "")
	head.Set("schemaVersion", jsonv.Int(2))
	head.Set("kind", kind)
	head.Set("capturedAt", field(record, "capturedAt"))
	head.Set("source", "live")
	head.Set("sdk", ctx.SDK)
	return head
}

// listing is the draft of a connection or a list of tools, whose identity is all that BeforeSend
// may not change.
func listing(event *jsonv.Object, redactor *Redactor, n *notes, ctx *Context, hook bool) (*Draft, *Failure) {
	identity := jsonv.Clone(event).(*jsonv.Object)
	for _, key := range []string{"server", "client", "protocolVersion", "tools"} {
		identity.Delete(key)
	}
	// The organization's too, which is never redacted: a placeholder anywhere in the event is skipped.
	redactor.reserve(identity)
	kind, _ := field(event, "kind").(string)
	return pending(&Draft{Kind: kind, Event: event, redactor: redactor, identity: identity, notes: n, IgnoredFields: jsonv.NewObject()}, hook, ctx)
}

// reshapeListing takes BeforeSend's output for a connection or a list of tools: its identity
// restored, the rest checked and shaped again.
func reshapeListing(out *jsonv.Object, draft *Draft, st *state, n *notes) *jsonv.Object {
	event := jsonv.Clone(draft.identity).(*jsonv.Object)
	if draft.Kind == "connection" {
		namedFields(out, event, n)
		return event
	}
	namedFields(pick(out, []string{"server"}), event, n)
	tools := shapeTools(field(out, "tools"), st, n)
	draft.redactor.reserve(field(event, "server"))
	draft.redactor.reserve(tools)
	event.Set("tools", finishTools(tools, draft.redactor, true))
	return event
}

// shapeTools keeps the tools' own fields, as the wrapper read them or BeforeSend gave them back,
// and nothing else: a value a schema holds (a default, an example, what an enum accepts) has no
// field to be in.
func shapeTools(value jsonv.Value, st *state, n *notes) []any {
	tools := []any{}
	list, ok := value.([]any)
	if !ok {
		n.drop("tools", "wrong_type")
		return tools
	}
	for _, item := range list {
		given, ok := asObject(item)
		if !ok {
			n.drop("tools", "wrong_type")
			continue
		}
		name, kind := idValue(field(given, "name"))
		if kind != idValid || !isName(name) {
			n.drop("tools", "missing_name")
			continue
		}
		tool := jsonv.NewObject()
		tool.Set("name", name)
		shapeOptional(tool, given, "title", LimitParameter, "tools.title", st, n)
		shapeOptional(tool, given, "description", LimitDescription, "tools.description", st, n)
		if parameters, ok := field(given, "parameters").([]any); ok {
			tool.Set("parameters", shapeParameters(parameters, st, n))
		}
		if hints, ok := asObject(field(given, "annotations")); ok {
			annotations := jsonv.NewObject()
			for _, hint := range hintNames {
				if value, ok := field(hints, hint).(bool); ok {
					annotations.Set(hint, value)
				}
			}
			if annotations.Len() > 0 {
				tool.Set("annotations", annotations)
			}
		}
		tools = append(tools, tool)
	}
	return tools
}

// shapeOptional shapes a text of a tool's or a parameter's, when it has one.
func shapeOptional(into, given *jsonv.Object, key string, limit int, path string, st *state, n *notes) {
	shapeField(st, n, path, func() {
		if text, ok := shapeText(field(given, key), limit, st, n, path); ok {
			into.Set(key, text)
		}
	})
}

func shapeParameters(list []any, st *state, n *notes) []any {
	if len(list) > MaxParameters {
		n.truncate("tools.parameters")
		list = list[:MaxParameters]
	}
	parameters := make([]any, 0, len(list))
	for _, item := range list {
		given, ok := asObject(item)
		if !ok {
			n.drop("tools.parameters", "wrong_type")
			continue
		}
		name, _ := field(given, "name").(string)
		if !IsParameterName(name) {
			n.drop("tools.parameters", "missing_name")
			continue
		}
		parameter := jsonv.NewObject()
		parameter.Set("name", name)
		for _, key := range []string{"type", "items"} {
			if names, ok := field(given, key).(string); ok && isType(names) {
				parameter.Set(key, names)
			}
		}
		if field(given, "required") == true {
			parameter.Set("required", true)
		}
		if format, ok := field(given, "format").(string); ok && formatRE.MatchString(format) {
			parameter.Set("format", format)
		}
		if count, ok := wholeNumber(field(given, "enumCount")); ok {
			parameter.Set("enumCount", count)
		}
		shapeOptional(parameter, given, "description", LimitParameter, "tools.parameters.description", st, n)
		parameters = append(parameters, parameter)
	}
	return parameters
}

// isType reports whether a text is JSON Schema's type names, as an event joins them.
func isType(names string) bool {
	if len(names) > 64 {
		return false
	}
	for name := range strings.SplitSeq(names, "|") {
		if !TypeNames[name] {
			return false
		}
	}
	return true
}

// wholeNumber is a count: an integer from 0 on that every SDK reads the same.
func wholeNumber(value jsonv.Value) (jsonv.Num, bool) {
	number, ok := value.(jsonv.Num)
	if !ok {
		return "", false
	}
	f := number.Float64()
	return number, f >= 0 && f <= maxSafeInteger && f == float64(int64(f))
}

// finishTools turns shaped tools into an event's, their texts redacted, and the parameters' names
// with them: some servers build those for each customer. A tool's own name isn't, as on its calls.
func finishTools(tools []any, r *Redactor, all bool) []any {
	texts := func(shaped *jsonv.Object, keys ...string) *jsonv.Object {
		out := jsonv.NewObject()
		for i := 0; i < shaped.Len(); i++ {
			key, value := shaped.At(i)
			for _, text := range keys {
				if key == text {
					value = r.finalize(value, textField(all))
				}
			}
			out.Set(key, value)
		}
		return out
	}
	finished := make([]any, len(tools))
	for i, item := range tools {
		tool := texts(item.(*jsonv.Object), "title", "description")
		if list, ok := field(tool, "parameters").([]any); ok {
			parameters := make([]any, len(list))
			for j, item := range list {
				shaped := jsonv.Clone(item).(*jsonv.Object)
				if name, _ := field(shaped, "name").(string); all {
					shaped.Set("name", r.text(name, false))
				}
				parameters[j] = texts(shaped, "description")
			}
			tool.Set("parameters", parameters)
		}
		finished[i] = tool
	}
	return finished
}

// fitTools leaves out the parameters' descriptions, then the parameters, until a list of tools
// fits. False if it never does.
func fitTools(event *jsonv.Object, maxBytes int, n *notes) bool {
	tools, _ := field(event, "tools").([]any)
	for _, step := range []struct {
		path     string
		leaveOut func(tool *jsonv.Object)
	}{
		{"tools.parameters.description", func(tool *jsonv.Object) {
			parameters, _ := field(tool, "parameters").([]any)
			for _, parameter := range parameters {
				parameter.(*jsonv.Object).Delete("description")
			}
		}},
		{"tools.parameters", func(tool *jsonv.Object) { tool.Delete("parameters") }},
	} {
		if jsonv.Size(event) <= maxBytes {
			return true
		}
		for _, tool := range tools {
			step.leaveOut(tool.(*jsonv.Object))
		}
		n.truncate(step.path)
		event.Set("truncated", n.truncatedList())
	}
	return jsonv.Size(event) <= maxBytes
}

// shapeInputNames reads the names of a call's parameters and how many more it passed, as the
// wrapper or BeforeSend gave them.
func shapeInputNames(source, shaped *jsonv.Object) {
	if list, ok := field(source, "inputNames").([]any); ok {
		names := make([]any, 0, min(len(list), MaxParameters))
		for _, item := range list {
			if name, _ := item.(string); IsParameterName(name) && len(names) < MaxParameters {
				names = append(names, name)
			}
		}
		shaped.Set("inputNames", names)
	}
	if count, ok := wholeNumber(field(source, "undeclaredInputs")); ok && count.Float64() > 0 {
		shaped.Set("undeclaredInputs", count)
	}
	if empty, ok := field(source, "emptyResult").(bool); ok {
		shaped.Set("emptyResult", empty)
	}
}
