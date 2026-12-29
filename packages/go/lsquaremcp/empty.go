package lsquaremcp

import (
	"encoding/json"
	"reflect"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/jsonv"
)

// Whether a call's result holds anything: said as yes or no, on the app's own server, so a call
// that found nothing can be told from one that did without its result being sent.

const (
	// A longer text holds something: the most that is parsed on a call.
	maxEmptyText = 10_000
	// How many values are looked at, and how deep. Past either there is something.
	maxEmptyValues = 1_000
	maxEmptyDepth  = 32
)

// emptiness is what was seen of a result on the way.
type emptiness struct {
	// A list with no items.
	list bool
	// A zero or a false outside a list: beside an empty list, its count; on its own, the answer.
	zero bool
	left int
}

// emptyResult reports whether the tool found nothing: every value in its result is null, blank, or
// a list or object of such values, or a zero or false beside a list with no items
// ({"orders":[],"total":0}). {"balance":0} is an answer, and so is any other text ("No orders
// found" too). The structured content decides where it has an empty list; otherwise the text must
// be empty too. Nil where the structured content can't be read without running the app's code.
func emptyResult(result *mcp.CallToolResult) *bool {
	seen := &emptiness{left: maxEmptyValues}
	raw, known := structuredJSON(result.StructuredContent)
	if !known {
		return nil
	}
	said := func(empty bool) *bool { return &empty }
	if len(raw) > 0 {
		if len(raw) > maxEmptyText {
			return said(false)
		}
		structured, err := jsonv.Decode(raw)
		if err != nil || !seen.nothingIn(structured, false, 0) || (seen.zero && !seen.list) {
			return said(false)
		}
	}
	settled := seen.list
	for _, block := range result.Content {
		text, ok := block.(*mcp.TextContent)
		if !ok || text == nil || (!settled && !seen.nothingIn(text.Text, false, 0)) {
			return said(false)
		}
	}
	return said(seen.list || !seen.zero)
}

// structuredJSON is a result's structured content as JSON, none where it has none. known is false
// for a value only the app's code can write. One too large to be empty isn't written in full.
func structuredJSON(value any) (raw []byte, known bool) {
	switch structured := value.(type) {
	case nil:
		return nil, true
	case json.RawMessage:
		return structured, true
	case *json.RawMessage:
		if structured == nil {
			return nil, true
		}
		return *structured, true
	}
	walk := measure{fields: map[reflect.Type]*written{}}
	if !walk.passive(reflect.ValueOf(value), 0) {
		return nil, false
	}
	if walk.size > maxEmptyText {
		return []byte(`"…"`), true
	}
	raw, err := json.Marshal(value)
	return raw, err == nil
}

// nothingIn reports whether a value holds nothing.
func (e *emptiness) nothingIn(value jsonv.Value, inList bool, depth int) bool {
	if e.left--; e.left < 0 || depth > maxEmptyDepth {
		return false
	}
	switch v := value.(type) {
	case nil:
		return true
	case string:
		return e.nothingInText(v, inList, depth)
	case bool:
		return !v && e.zeroIn(inList)
	case jsonv.Num:
		return v.Float64() == 0 && e.zeroIn(inList)
	case []any:
		if len(v) == 0 {
			e.list = true
		}
		for _, item := range v {
			if !e.nothingIn(item, true, depth+1) {
				return false
			}
		}
		return true
	case *jsonv.Object:
		for i := 0; i < v.Len(); i++ {
			if _, item := v.At(i); !e.nothingIn(item, inList, depth+1) {
				return false
			}
		}
		return true
	}
	return false
}

// zeroIn notes a zero or a false. A list of zeros has items.
func (e *emptiness) zeroIn(inList bool) bool {
	e.zero = true
	return !inList
}

// nothingInText reports whether a text is blank, or the JSON of something that holds nothing.
func (e *emptiness) nothingInText(text string, inList bool, depth int) bool {
	if len(text) > maxEmptyText {
		return false
	}
	// JSON's own whitespace, the same in every language's SDK.
	text = strings.Trim(text, " \t\r\n")
	if text == "" || text == "null" || text == `""` {
		return true
	}
	if text[0] != '[' && text[0] != '{' {
		return false
	}
	parsed, err := jsonv.Decode([]byte(text))
	return err == nil && e.nothingIn(parsed, inList, depth+1)
}
