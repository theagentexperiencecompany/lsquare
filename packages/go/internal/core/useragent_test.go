package core

import (
	"strings"
	"testing"

	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/jsonv"
)

// What becomes of a request's User-Agent. The same in each SDK's tests.
func TestARequestsUserAgent(t *testing.T) {
	object := func(pairs ...any) *jsonv.Object {
		out := jsonv.NewObject()
		for i := 0; i < len(pairs); i += 2 {
			out.Set(pairs[i].(string), pairs[i+1])
		}
		return out
	}
	prose := func(chars int) string { return strings.Repeat("lorem ipsum ", chars/12+1)[:chars] }
	long := object("value", object("content", []any{object("type", "text", "text", prose(1_200_000))}))
	cut := `"` + prose(200) + `…[+100 chars]"`
	ctx := &Context{SDK: jsonv.NewObject(), Patterns: ResolvePatterns(nil), MaxEventBytes: DefaultMaxEventBytes}

	for name, c := range map[string]struct {
		record *jsonv.Object
		hook   bool
		want   map[string]string
	}{
		"kept as given, and never as the calling app": {
			record: object("userAgent", "acme-agent/2.1.0 (cli)"),
			want:   map[string]string{"userAgent": `"acme-agent/2.1.0 (cli)"`, "client": ""},
		},
		"beside the calling app": {
			record: object("client", object("name", "acme-agent", "version", "2.1.0"), "userAgent", "node"),
			want:   map[string]string{"userAgent": `"node"`, "client": `{"name":"acme-agent","version":"2.1.0"}`},
		},
		"redacted, with the placeholders of what comes before it": {
			record: object("serverInstructions", "Questions go to help@acme.io.", "userAgent", "acme-bot/1.0 (help@acme.io; ops@acme.io)"),
			want:   map[string]string{"serverInstructions": `"Questions go to [EMAIL_1]."`, "userAgent": `"acme-bot/1.0 ([EMAIL_1]; [EMAIL_2])"`, "redactions": `{"email":3}`},
		},
		"cut at 200 characters": {
			record: object("userAgent", prose(300)),
			want:   map[string]string{"userAgent": cut, "truncated": `["userAgent"]`},
		},
		"cut before the hook sees it, and left as it is when returned so": {
			record: object("userAgent", prose(300)),
			hook:   true,
			want:   map[string]string{"userAgent": cut, "truncated": `["userAgent"]`},
		},
		"left out when it isn't a string": {
			record: object("userAgent", jsonv.Int(42)),
			want:   map[string]string{"userAgent": "", "dropped": `{"userAgent":"wrong_type"}`},
		},
		"read after everything else": {
			record: object("result", long, "userAgent", "acme-agent/2.1.0"),
			want:   map[string]string{"userAgent": `"…[cut]"`, "truncated": `["result","userAgent"]`},
		},
		"not in limited diagnostics": {
			record: object("diagnostics", true, "userAgent", "acme-agent/2.1.0"),
			want:   map[string]string{"userAgent": "", "identity": `"failed"`},
		},
	} {
		t.Run(name, func(t *testing.T) {
			record := object("callId", "call_1", "capturedAt", "2026-01-01T00:00:00.000Z", "toolName", "search_orders", "status", "completed", "durationMs", jsonv.Int(1), "ids", jsonv.NewObject())
			for i := 0; i < c.record.Len(); i++ {
				record.Set(c.record.At(i))
			}
			draft, failed := BuildCall(record, ctx, c.hook)
			if failed == nil && c.hook {
				given := jsonv.Clone(draft.Event).(*jsonv.Object)
				if seen := string(jsonv.Marshal(field(given, "userAgent"))); seen != cut {
					t.Errorf("the hook sees %s", seen)
				}
				draft, failed = AfterHook(given, draft, ctx)
			}
			if failed != nil {
				t.Fatalf("dropped as %+v", failed)
			}
			for key, want := range c.want {
				got := ""
				if value, has := draft.Event.Get(key); has {
					got = string(jsonv.Marshal(value))
				}
				if got != want {
					t.Errorf("%s is %s, want %s", key, got, want)
				}
			}
		})
	}
}
