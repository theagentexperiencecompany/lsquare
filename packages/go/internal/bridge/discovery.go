package bridge

import (
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"unicode/utf8"

	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/jsonv"
)

const (
	// maxEventChars is how much of a list one event carries, in characters of its tools' JSON: a
	// long list takes several events.
	maxEventChars = 64_000
	// maxToolsADay is the most tools sent a day from each process, each change of one counted: a
	// server that writes its tools anew for every user would send them without end.
	maxToolsADay = 2_000
	// maxConnections is the most organizations remembered as recorded today. Past it, it starts
	// over: their events have the same IDs, so none counts twice.
	maxConnections = 10_000
	// maxKept is the most tools whose parameters are kept, for their calls.
	maxKept = 10_000
)

// Discovery is what a client's servers have listed, and to whom: kept with the client, since a
// server built for one request lasts no longer. Each process has its own, so several say the same
// thing in events with the same ID, which count once. Its zero value is empty and ready.
type Discovery struct {
	// Held while what is new is queued, so that two lists at once don't both send it.
	mu sync.Mutex
	// The day (UTC, YYYY-MM-DD) that connections and tools are of: both start again with another.
	day         string
	connections map[connection]struct{}
	tools       map[[sha256.Size]byte]struct{}

	// On its own: a call never waits for a list's events to be built.
	parametersMu sync.Mutex
	parameters   map[toolKey][]string
}

type connection struct{ orgID, server string }

type toolKey struct{ server, tool string }

// onDay starts the day's record again where day isn't the one it is of. Called with mu held.
func (d *Discovery) onDay(day string) {
	if d.day == day {
		return
	}
	d.day = day
	d.connections, d.tools = map[connection]struct{}{}, map[[sha256.Size]byte]struct{}{}
}

// Tools queues the tools of a list not sent yet on day, as they are now, in as many groups as they
// need events. queue is given each group with its tools' digests, and says whether it was queued:
// only then are they not given again. server is what the server calls itself ("" when that isn't
// known): the same tool of another server is another tool.
func (d *Discovery) Tools(day, server string, tools []*jsonv.Object, queue func(group, digests []any) bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.onDay(day)
	var group, digests []any
	var sums [][sha256.Size]byte
	chars := 0
	flush := func() {
		if len(group) > 0 && queue(group, digests) {
			for _, sum := range sums {
				d.tools[sum] = struct{}{}
			}
		}
		group, digests, sums, chars = nil, nil, nil, 0
	}
	seen := map[[sha256.Size]byte]bool{}
	for _, tool := range tools {
		text := jsonv.Marshal(tool)
		sum := sha256.Sum256(append(jsonv.AppendString(nil, server), text...))
		if _, sent := d.tools[sum]; sent || seen[sum] {
			continue
		}
		if len(d.tools)+len(sums) >= maxToolsADay {
			break
		}
		size := utf8.RuneCount(text)
		if chars > 0 && chars+size > maxEventChars {
			flush()
		}
		seen[sum] = true
		group, digests, sums = append(group, tool), append(digests, hex.EncodeToString(sum[:])), append(sums, sum)
		chars += size
	}
	flush()
}

// Connection queues that an organization connected to a server, unless that was queued on day
// already. One whose Identify answered past midnight is of the day before, which may be recorded
// no longer: it is queued all the same, and not noted.
func (d *Discovery) Connection(day, orgID, server string, queue func() bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	key := connection{orgID, server}
	if _, sent := d.connections[key]; sent && d.day == day {
		return
	}
	if !queue() || d.day != day {
		return
	}
	if len(d.connections) >= maxConnections {
		clear(d.connections)
	}
	d.connections[key] = struct{}{}
}

// Keep keeps the names of the parameters a tool declares, for its calls: nil for a tool whose
// schema doesn't say, or has more than an event carries, which was read only in part.
func (d *Discovery) Keep(server, tool string, names []string) {
	d.parametersMu.Lock()
	defer d.parametersMu.Unlock()
	key := toolKey{server, tool}
	if d.parameters == nil {
		d.parameters = map[toolKey][]string{}
	}
	if _, has := d.parameters[key]; has || len(d.parameters) < maxKept {
		d.parameters[key] = names
	}
}

// Parameters is what Keep kept of a tool: listed is false for one it never saw. The names are the
// memory's own: don't change them.
func (d *Discovery) Parameters(server, tool string) (names []string, listed bool) {
	d.parametersMu.Lock()
	defer d.parametersMu.Unlock()
	names, listed = d.parameters[toolKey{server, tool}]
	return names, listed
}
