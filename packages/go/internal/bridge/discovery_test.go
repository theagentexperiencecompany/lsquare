package bridge

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/jsonv"
)

func toolOf(name, description string) *jsonv.Object {
	tool := jsonv.NewObject()
	tool.Set("name", name)
	tool.Set("description", description)
	return tool
}

// groupsOf lists tools, and gives the names in each group that was queued.
func groupsOf(d *Discovery, day, server string, tools ...*jsonv.Object) []string {
	groups := []string{}
	d.Tools(day, server, tools, func(group, digests []any) bool {
		names := make([]string, len(group))
		for i, tool := range group {
			value, _ := tool.(*jsonv.Object).Get("name")
			names[i] = value.(string)
		}
		if len(digests) != len(group) {
			panic("a tool without a digest")
		}
		groups = append(groups, strings.Join(names, ","))
		return true
	})
	return groups
}

func TestAToolIsGivenOnceADay(t *testing.T) {
	var d Discovery
	a, b := toolOf("a", "one"), toolOf("b", "two")
	for i, test := range []struct {
		day, server string
		tools       []*jsonv.Object
		want        string
	}{
		{"2026-10-28", "orders", []*jsonv.Object{a, b, a}, "[a,b]"},
		{"2026-10-28", "orders", []*jsonv.Object{b, a}, "[]"},
		{"2026-10-28", "orders", []*jsonv.Object{a, toolOf("b", "changed")}, "[b]"},
		// What it was before is known too.
		{"2026-10-28", "orders", []*jsonv.Object{b}, "[]"},
		// Another server's is another tool, as is one of a server whose name isn't known.
		{"2026-10-28", "billing", []*jsonv.Object{a}, "[a]"},
		{"2026-10-28", "", []*jsonv.Object{a}, "[a]"},
		{"2026-10-29", "orders", []*jsonv.Object{a, b}, "[a,b]"},
		{"2026-10-29", "orders", []*jsonv.Object{a, b}, "[]"},
	} {
		if got := fmt.Sprint(groupsOf(&d, test.day, test.server, test.tools...)); got != test.want {
			t.Errorf("list %d: %s, want %s", i, got, test.want)
		}
	}
}

func TestWhatIsRefusedIsGivenAgain(t *testing.T) {
	var d Discovery
	a := toolOf("a", "one")
	tried := 0
	for range 2 {
		d.Tools("2026-10-28", "orders", []*jsonv.Object{a}, func([]any, []any) bool { tried++; return false })
		d.Connection("2026-10-28", "acme", "orders", func() bool { tried++; return false })
	}
	if tried != 4 {
		t.Errorf("%d tries", tried)
	}
	if got := groupsOf(&d, "2026-10-28", "orders", a); len(got) != 1 {
		t.Errorf("a refused tool is taken as sent: %v", got)
	}
}

func TestALongListTakesSeveralEvents(t *testing.T) {
	var d Discovery
	// In characters, not bytes: three of these fit, a fourth doesn't.
	long := strings.Repeat("é", 20_000)
	tools := []*jsonv.Object{toolOf("a", long), toolOf("b", long), toolOf("c", long), toolOf("d", long), toolOf("e", strings.Repeat("x", 70_000)), toolOf("f", "short")}
	if got := fmt.Sprint(groupsOf(&d, "2026-10-28", "orders", tools...)); got != "[a,b,c d e f]" {
		t.Errorf("the groups are %s", got)
	}
}

func TestADayHasItsMostTools(t *testing.T) {
	var d Discovery
	count := func(day string) int {
		sent := 0
		// A server that writes its tool anew each time, and lists others with it.
		for i := range 250 {
			var tools []*jsonv.Object
			for j := range 10 {
				tools = append(tools, toolOf(fmt.Sprintf("tool_%d", j), fmt.Sprintf("version %d", i)))
			}
			d.Tools(day, "orders", tools, func(group, _ []any) bool { sent += len(group); return true })
		}
		return sent
	}
	if got := count("2026-10-28"); got != maxToolsADay {
		t.Errorf("%d tools in a day, want %d", got, maxToolsADay)
	}
	if got := count("2026-10-29"); got != maxToolsADay {
		t.Errorf("%d tools the day after, want %d", got, maxToolsADay)
	}
}

func TestAnOrganizationIsRecordedOnceADayOnEachServer(t *testing.T) {
	var d Discovery
	var sent []string
	connect := func(day, orgID, server string) {
		d.Connection(day, orgID, server, func() bool { sent = append(sent, orgID+"@"+server+" "+day); return true })
	}
	groupsOf(&d, "2026-10-28", "orders")
	connect("2026-10-28", "acme", "orders")
	connect("2026-10-28", "acme", "orders")
	connect("2026-10-28", "acme", "billing")
	connect("2026-10-28", "globex", "orders")
	groupsOf(&d, "2026-10-29", "orders")
	connect("2026-10-29", "acme", "orders")
	// Identify answered past midnight, for a list of the day before: sent, and today's is kept.
	connect("2026-10-28", "late", "orders")
	connect("2026-10-29", "acme", "orders")
	want := "[acme@orders 2026-10-28 acme@billing 2026-10-28 globex@orders 2026-10-28 acme@orders 2026-10-29 late@orders 2026-10-28]"
	if got := fmt.Sprint(sent); got != want {
		t.Errorf("sent %s\nwant %s", got, want)
	}
	// No more are remembered than the most.
	for i := range maxConnections + 10 {
		connect("2026-10-29", fmt.Sprintf("org_%d", i), "orders")
	}
	if len(d.connections) > maxConnections {
		t.Errorf("%d connections are remembered", len(d.connections))
	}
}

func TestTheParametersOfATool(t *testing.T) {
	var d Discovery
	if _, listed := d.Parameters("orders", "a"); listed {
		t.Error("a tool never listed is")
	}
	d.Keep("orders", "a", []string{"query"})
	d.Keep("billing", "a", nil)
	if names, listed := d.Parameters("orders", "a"); !listed || fmt.Sprint(names) != "[query]" {
		t.Errorf("%v, %v", names, listed)
	}
	if names, listed := d.Parameters("billing", "a"); !listed || names != nil {
		t.Errorf("another server's: %v, %v", names, listed)
	}
	for i := range maxKept + 10 {
		d.Keep("orders", fmt.Sprintf("tool_%d", i), []string{})
	}
	// Full: one it has is kept as last listed, no other is added.
	d.Keep("orders", "a", []string{"text"})
	if names, _ := d.Parameters("orders", "a"); len(d.parameters) != maxKept || fmt.Sprint(names) != "[text]" {
		t.Errorf("%d tools kept, the first with %v", len(d.parameters), names)
	}
}

func TestDiscoveryAtOnce(t *testing.T) {
	var d Discovery
	var mu sync.Mutex
	tools, connections := 0, 0
	var wait sync.WaitGroup
	for range 20 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			d.Tools("2026-10-28", "orders", []*jsonv.Object{toolOf("a", "one")}, func(group, _ []any) bool {
				mu.Lock()
				defer mu.Unlock()
				tools += len(group)
				return true
			})
			d.Connection("2026-10-28", "acme", "orders", func() bool {
				mu.Lock()
				defer mu.Unlock()
				connections++
				return true
			})
			d.Keep("orders", "a", []string{"query"})
			d.Parameters("orders", "a")
		}()
	}
	wait.Wait()
	if tools != 1 || connections != 1 {
		t.Errorf("%d tools and %d connections, of one each", tools, connections)
	}
}
