package core

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/theagentexperiencecompany/lsquare/packages/go/internal/jsonv"
)

// Takes what a call was sent out of the text of its failure, for a tool whose arguments aren't
// recorded. The rule is the contract's (packages/contract/REDACTION.md, "A failed call's text"),
// the same in every SDK: packages/contract/error-text.json has the cases they all pass.

const (
	blankMark = "[INPUT]"
	// The characters of the text that are read.
	maxFailureText = 8_000
	// A stretch of a value this long is taken out wherever it is: text is often quoted in part.
	blankRun = 12
	// A value shorter than this is taken out only where it stands as a word of its own.
	blankAnywhere = 4
	// The values looked at in one call's arguments, lists and objects included, and the
	// characters in all of them together, a number's as the event writes it.
	maxSentValues = 5_000
	maxSentChars  = 100_000
)

// Sent is what a call was sent, as it was before its tool ran: a copy of the arguments, or, when
// they are larger than an event can be, only the text and numbers in them.
type Sent struct {
	arguments []byte
	values    []string
}

// KeepSent keeps what a call was sent, of which the tool may change the bytes it was given. Nil
// when it is already known that it can't be told (see sentValues).
func KeepSent(arguments []byte) *Sent {
	if len(arguments) <= DefaultMaxEventBytes {
		return &Sent{arguments: bytes.Clone(arguments)}
	}
	values, ok := sentValues(arguments)
	if !ok {
		return nil
	}
	return &Sent{values: values}
}

// Size is how many bytes it holds.
func (s *Sent) Size() int {
	if s == nil {
		return 0
	}
	size := len(s.arguments)
	for _, value := range s.values {
		size += len(value)
	}
	return size
}

// TakenOut is a failure's text, which is valid UTF-8, with [INPUT] for what it quotes of what the
// call was sent. False when what it quotes can't be told: the text is then left out.
func (s *Sent) TakenOut(text string) (out string, ok bool) {
	defer func() {
		if recover() != nil {
			out, ok = "", false
		}
	}()
	if s == nil {
		return "", false
	}
	values := s.values
	if values == nil {
		if values, ok = sentValues(s.arguments); !ok {
			return "", false
		}
	}
	return withoutSent(text, values), true
}

// sentValues is the text and numbers in a call's arguments. False when they can't all be read, or
// are too many to look for.
func sentValues(arguments []byte) ([]string, bool) {
	if len(bytes.TrimSpace(arguments)) == 0 {
		return nil, true
	}
	reader := sentReader{decoder: json.NewDecoder(bytes.NewReader(arguments))}
	reader.decoder.UseNumber()
	if !reader.value() {
		return nil, false
	}
	// Nothing may follow the value.
	if _, err := reader.decoder.Token(); err != io.EOF {
		return nil, false
	}
	return reader.sent, true
}

type sentReader struct {
	decoder *json.Decoder
	sent    []string
	values  int
	chars   int
}

// value reads one value and those in it. Each level counts as one, so it never nests deeper than
// maxSentValues.
func (r *sentReader) value() bool {
	token, err := r.decoder.Token()
	if err != nil {
		return false
	}
	if r.values++; r.values > maxSentValues {
		return false
	}
	switch t := token.(type) {
	case json.Delim:
		for r.decoder.More() {
			if t == '{' {
				// The field's name, which isn't looked for.
				if _, err := r.decoder.Token(); err != nil {
					return false
				}
			}
			if !r.value() {
				return false
			}
		}
		_, err := r.decoder.Token()
		return err == nil
	case string:
		return r.keep(utf8.RuneCountInString(t), t)
	case json.Number:
		written, forms := numberForms(string(t))
		return r.keep(len(written), forms...)
	}
	return true
}

// keep notes one value of so many characters, by each way it is written.
func (r *sentReader) keep(chars int, forms ...string) bool {
	r.chars += chars
	r.sent = append(r.sent, forms...)
	return r.chars <= maxSentChars
}

// numberForms is a number as the event writes it, and all that is looked for: that, the number as
// the arguments have it, and as Go prints a float64, 1.2345678e+07 for 12345678. The event has
// none too large for a double.
func numberForms(literal string) (written string, forms []string) {
	forms = []string{literal}
	f, err := strconv.ParseFloat(literal, 64)
	if err != nil {
		return "", forms
	}
	number, _ := jsonv.Float(f)
	written = string(number)
	for _, form := range []string{written, strconv.FormatFloat(f, 'g', -1, 64)} {
		if !slices.Contains(forms, form) {
			forms = append(forms, form)
		}
	}
	return written, forms
}

// withoutSent is a text with [INPUT] for what it quotes of the values.
func withoutSent(message string, values []string) string {
	index, _ := advance(message, 0, maxFailureText)
	text := message[:index]
	read := lowerASCIIString(text)
	// Where each character starts, in both, and where the last one ends.
	starts := make([]int, 0, len(read)+1)
	for start := range read {
		starts = append(starts, start)
	}
	length := len(starts)
	starts = append(starts, len(read))
	end := length
	if index < len(message) {
		// Where the text was cut, the start of a value too short to tell can be left: it goes too.
		end -= blankRun - 1
	}

	look := newLookup(read, starts)
	for _, value := range values {
		look.add(value)
	}
	covered := make([]bool, length)
	cover := func(at, count int) {
		for i := at; i < at+count; i++ {
			covered[i] = true
		}
	}
	for at := range length {
		if at+blankRun <= length && look.runs[read[starts[at]:starts[at+blankRun]]] {
			cover(at, blankRun)
		}
		for count := 1; count < blankRun && at+count <= length; count++ {
			if look.short[count][read[starts[at]:starts[at+count]]] && (count >= blankAnywhere || standsAlone(read, starts[at], starts[at+count])) {
				cover(at, count)
			}
		}
	}

	var out strings.Builder
	for at := range end {
		switch {
		case !covered[at]:
			out.WriteString(text[starts[at]:starts[at+1]])
		case at == 0 || !covered[at-1]:
			out.WriteString(blankMark)
		}
	}
	return out.String()
}

// lookup is what is looked for in a text.
type lookup struct {
	// Each stretch of blankRun characters in the text, and whether a value has it too.
	runs map[string]bool
	// The values shorter than that, by their length in characters.
	short [blankRun]map[string]bool
}

func newLookup(read string, starts []int) *lookup {
	look := &lookup{runs: map[string]bool{}}
	for at := 0; at+blankRun < len(starts); at++ {
		look.runs[read[starts[at]:starts[at+blankRun]]] = false
	}
	return look
}

// add looks for a value in each way a text can quote it: as it is, as JSON writes it inside a
// string, and in a URL. Each of the last two as JavaScript writes it, and as Python's or Go's
// libraries do, whose errors a tool passes on.
func (l *lookup) add(value string) {
	text := strings.Trim(value, " \t\r\n")
	if len(text) < blankAnywhere && !strings.ContainsFunc(text, says) {
		// Nothing, or a sign such as = or *, which says nothing of anyone and is all over an
		// error's text.
		return
	}
	quoted := jsonv.Quote(text)
	quoted = quoted[1 : len(quoted)-1]
	forms := []string{
		text,
		quoted,
		escaped(quoted, func(r rune) bool { return r >= 0x7f }),
		escaped(quoted, func(r rune) bool { return strings.ContainsRune("&<>\u2028\u2029", r) }),
	}
	for _, url := range []string{percentEncoded(text, "-_.~!*'()"), percentEncoded(text, "-_.~")} {
		forms = append(forms, url, strings.ReplaceAll(url, "%20", "+"))
	}
	for i, form := range forms {
		if !slices.Contains(forms[:i], form) {
			l.form(form)
		}
	}
}

func (l *lookup) form(form string) {
	form = lowerASCIIString(form)
	to, count := advance(form, 0, blankRun)
	if count < blankRun {
		if l.short[count] == nil {
			l.short[count] = map[string]bool{}
		}
		l.short[count][form] = true
		return
	}
	for from := 0; ; {
		run := form[from:to]
		if _, has := l.runs[run]; has {
			l.runs[run] = true
		}
		if to == len(form) {
			return
		}
		from, _ = advance(form, from, 1)
		to, _ = advance(form, to, 1)
	}
}

// says reports whether a character says something by itself: an ASCII letter, a digit, or
// anything outside ASCII.
func says(r rune) bool { return r >= utf8.RuneSelf || isAlnum(byte(r)) }

// standsAlone reports whether text[from:to] isn't part of a longer word: 42 in "id 42", not in
// "1428".
func standsAlone(text string, from, to int) bool {
	joined := func(at int) bool {
		return at > 0 && at < len(text) && isWordByte(text[at-1]) && isWordByte(text[at])
	}
	return !joined(from) && !joined(to)
}

const lowerHex = "0123456789abcdef"

// escaped is the inside of a JSON string with the characters which picks written as \uXXXX, one
// for each UTF-16 unit.
func escaped(text string, which func(rune) bool) string {
	if !strings.ContainsFunc(text, which) {
		return text
	}
	out := make([]byte, 0, 2*len(text))
	var units [2]uint16
	for _, r := range text {
		if !which(r) {
			out = utf8.AppendRune(out, r)
			continue
		}
		for _, unit := range utf16.AppendRune(units[:0], r) {
			out = append(out, '\\', 'u', lowerHex[unit>>12], lowerHex[unit>>8&15], lowerHex[unit>>4&15], lowerHex[unit&15])
		}
	}
	return string(out)
}

// percentEncoded is a text in a URL: ASCII letters, digits and the signs in plain as they are.
func percentEncoded(text, plain string) string {
	out := make([]byte, 0, len(text))
	for i := 0; i < len(text); i++ {
		if c := text[i]; isAlnum(c) || strings.IndexByte(plain, c) >= 0 {
			out = append(out, c)
		} else {
			out = append(out, '%', lowerHex[c>>4], lowerHex[c&15])
		}
	}
	return string(out)
}
