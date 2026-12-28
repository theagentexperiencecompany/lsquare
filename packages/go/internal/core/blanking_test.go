package core

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/jsonv"
)

// takenOut is what a failure's text becomes for a call sent these arguments, and whether there is
// one.
func takenOut(arguments, message string) (string, bool) {
	return KeepSent([]byte(arguments)).TakenOut(message)
}

// The shared cases in packages/contract/error-text.json, which every SDK passes. Lone surrogates
// are read as in the other shared cases: as U+FFFD, on both sides.
func TestTheSharedErrorTexts(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(contractDir(t), "error-text.json"))
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := jsonv.Decode(markSurrogates(t, data))
	if err != nil {
		t.Fatal(err)
	}
	list, _ := decoded.([]any)
	if len(list) == 0 {
		t.Fatal("no cases")
	}
	for _, item := range list {
		test := item.(*jsonv.Object)
		read := func(key string) jsonv.Value {
			value, has := test.Get(key)
			if !has {
				t.Fatalf("a case has no %s: %s", key, jsonv.Marshal(test))
			}
			return joinSurrogates(expand(value))
		}
		t.Run(read("name").(string), func(t *testing.T) {
			got, ok := takenOut(string(jsonv.Marshal(read("arguments"))), read("message").(string))
			want, has := read("text").(string)
			if got != want || ok != has {
				t.Errorf("the text is %.200q, %v, want %.200q, %v", got, ok, want, has)
			}
		})
	}
}

// Arguments as only a Go server gets them: their bytes.
func TestWhatIsTakenOutIsReadFromTheArgumentsJSON(t *testing.T) {
	deep := strings.Repeat(`{"a":[`, 1_000) + `"Acme"` + strings.Repeat(`]}`, 1_000)
	for _, test := range []struct{ name, arguments, message, want string }{
		{"no arguments", ``, "No Acme", "No Acme"},
		{"a number as the event writes it, as it was sent and as Go prints it", `{"account":12345678.0}`, "12345678, 12345678.0 or 1.2345678e+07", "[INPUT], [INPUT] or [INPUT]"},
		{"a number no double holds exactly", `{"id":12345678901234567891}`, "12345678901234567891 or 12345678901234567000", "[INPUT] or [INPUT]"},
		{"a number too large for a double", `{"id":1e999}`, "1E999 is out of range", "[INPUT] is out of range"},
		{"a key given twice", `{"q":"Acme","q":"Rossi"}`, "Acme or Rossi", "[INPUT] or [INPUT]"},
		{"a value nested deeper than an event is read", deep, "No Acme", "No [INPUT]"},
		{"escapes in the arguments", `{"q":"\u0041cme \ud83d\ude00 \ud83d"}`, "No Acme 😀 \ufffd here", "No [INPUT] here"},
		{"bytes that aren't UTF-8", "{\"q\":\"Ac\xffme\"}", jsonv.ValidString("No Ac\xffme"), "No [INPUT]"},
		{"numbers longer as they were sent than the event has them", `[` + strings.Repeat("1.0000000000000000000000000,", 4_900) + `7]`, "No 7", "No [INPUT]"},
		{"signs with an underscore", `{"q":"_"}`, "a _ b", "a _ b"},
	} {
		if got, ok := takenOut(test.arguments, test.message); !ok || got != test.want {
			t.Errorf("%s: the text is %q, %v, want %q", test.name, got, ok, test.want)
		}
	}
	for _, arguments := range []string{`{"q":"Acme"`, `{"q":"Acme"} {}`, `{"q":"Acme",}`, `{"q" "Acme"}`, `["Acme"}`, `Acme`, `["Acme"` + strings.Repeat(",1e20", 4_900) + `]`, strings.Repeat("[", 5_001) + strings.Repeat("]", 5_001)} {
		if got, ok := takenOut(arguments, "No Acme"); ok {
			t.Errorf("%.40s: the text is %q, want none", arguments, got)
		}
	}
	// As Go's own libraries write a value in the errors a tool passes on.
	const value = "R&D's <\u5f20>"
	written, _ := json.Marshal(value)
	for _, form := range []string{string(written[1 : len(written)-1]), url.QueryEscape(value)} {
		if got, ok := takenOut(string(jsonv.Marshal([]any{value})), "No '"+form+"'"); !ok || got != "No '[INPUT]'" {
			t.Errorf("of %s is left %q", form, got)
		}
	}
	if got, ok := (*Sent)(nil).TakenOut("No Acme"); ok || got != "" {
		t.Errorf("with nothing known of the arguments, the text is %q", got)
	}
}

// What is kept is a copy of the arguments, or, when they are larger than an event can be, only
// what is looked for in them: never the bytes the tool was given.
func TestWhatIsKeptOfTheArgumentsIsItsOwn(t *testing.T) {
	space := strings.Repeat(" ", DefaultMaxEventBytes)
	for _, test := range []struct {
		arguments string
		size      int
	}{{`{"customer":"Acme Ltd"}`, 23}, {`{"customer":"Acme Ltd"` + space + `}`, 8}} {
		given := []byte(test.arguments)
		sent := KeepSent(given)
		for i := range given {
			given[i] = '#'
		}
		if got, ok := sent.TakenOut("No Acme Ltd"); !ok || got != "No [INPUT]" || sent.Size() != test.size {
			t.Errorf("the text is %q, %v, with %d bytes held, want %d", got, ok, sent.Size(), test.size)
		}
	}
	if sent := KeepSent([]byte(`{"q":"` + strings.Repeat("x", DefaultMaxEventBytes) + `"}`)); sent != nil {
		t.Errorf("%d bytes held of arguments with more to look for than is", sent.Size())
	}
}

func TestTakingOutIsBounded(t *testing.T) {
	letters := make([]byte, 99_000)
	for i := range letters {
		letters[i] = byte('a' + i*7919%26)
	}
	for _, test := range []struct{ arguments, message string }{
		{`["` + strings.Repeat("a", 99_000) + `"]`, strings.Repeat("a", 8_000)},
		{`["a` + strings.Repeat(" ", 99_000) + `b"]`, strings.Repeat(" ", 8_000)},
		{`["` + strings.Repeat("😀", 99_000) + `"]`, strings.Repeat("😀", 7_000) + " text"},
		{`["` + string(letters) + `"]`, strings.Repeat("the order could not be found ", 280)},
		{strings.Repeat("[", 10_000_000), "x"},
		{`{"` + strings.Repeat("a", 10_000_000) + `":1}`, "x"},
	} {
		started := time.Now()
		takenOut(test.arguments, test.message)
		if took := time.Since(started); took > 2*time.Second {
			t.Errorf("%.20s took %v", test.arguments, took)
		}
	}
}
