//! Takes what a call was sent out of the text of its failure, for a tool whose arguments aren't
//! recorded. The rule is the contract's (`packages/contract/REDACTION.md`, "A failed call's
//! text"), the same in every SDK: `packages/contract/error-text.json` has the cases they all pass.

use std::collections::HashSet;
use std::fmt::Write;
use std::panic::{catch_unwind, AssertUnwindSafe};

use serde_json::{Map, Value};

use crate::json::{advance, js_number};

const BLANK: &str = "[INPUT]";
/// Characters of the text read.
const MAX_MESSAGE: usize = 8_000;
/// A stretch of a value this long is taken out wherever it is: text is often quoted in part.
const RUN: usize = 12;
/// A value shorter than this is taken out only where it stands as a word of its own.
const ANYWHERE: usize = 4;
const SPACE: [char; 4] = [' ', '\t', '\r', '\n'];
/// Values looked at in one call's arguments, lists and objects included.
const MAX_VALUES: usize = 5_000;
/// Characters in all of them together.
const MAX_CHARS: usize = 100_000;
/// Characters in all the numbers as `serde_json` holds them, which is as the client wrote them, at
/// any length, in a build with its `arbitrary_precision`. Without it they never come to as many.
const MAX_LITERALS: usize = 200_000;

/// The text and numbers a call was sent, copied before the handler takes them. `None` when they
/// are too many to look for: the text of the call's failure is then left out, since what it
/// quotes can't be told.
pub(crate) fn sent_values(arguments: Option<&Map<String, Value>>) -> Option<Vec<String>> {
    catch_unwind(AssertUnwindSafe(|| collect(arguments)))
        .ok()
        .flatten()
}

/// `message` with `[INPUT]` for what it quotes of the values sent. `None` should that fail.
pub(crate) fn without_sent(message: &str, sent: &[String]) -> Option<String> {
    catch_unwind(AssertUnwindSafe(|| blank(message, sent))).ok()
}

fn collect(arguments: Option<&Map<String, Value>>) -> Option<Vec<String>> {
    let mut sent = Vec::new();
    let Some(arguments) = arguments else {
        return Some(sent);
    };
    // Counted as they are found, the arguments first, so what waits here is bounded too.
    let mut values = 1 + arguments.len();
    if values > MAX_VALUES {
        return None;
    }
    let mut left: Vec<&Value> = arguments.values().collect();
    let mut chars = 0;
    let mut literals = 0;
    while let Some(value) = left.pop() {
        match value {
            Value::String(text) => {
                // No further than it takes to know there are too many.
                chars += advance(text, 0, MAX_CHARS - chars + 1).1;
                if chars > MAX_CHARS {
                    return None;
                }
                sent.push(text.clone());
            }
            Value::Number(number) => {
                let own = number.to_string();
                let event = js_number(number);
                literals += own.len();
                chars += event.len();
                if chars > MAX_CHARS || literals > MAX_LITERALS {
                    return None;
                }
                // As the event writes it, and as `serde_json` and Rust do where that differs:
                // `1e+21`, `1e21`, or all its digits.
                let mut forms = vec![own];
                if let Some(double) = number.as_f64().filter(|double| double.is_finite()) {
                    for form in [event, double.to_string(), format!("{double:?}")] {
                        if !forms.contains(&form) {
                            forms.push(form);
                        }
                    }
                }
                sent.extend(forms);
            }
            Value::Array(items) => {
                values += items.len();
                if values > MAX_VALUES {
                    return None;
                }
                left.extend(items);
            }
            Value::Object(entries) => {
                values += entries.len();
                if values > MAX_VALUES {
                    return None;
                }
                left.extend(entries.values());
            }
            Value::Null | Value::Bool(_) => {}
        }
    }
    Some(sent)
}

fn blank(message: &str, sent: &[String]) -> String {
    let mut text: Vec<char> = message.chars().take(MAX_MESSAGE + 1).collect();
    let cut = text.len() > MAX_MESSAGE;
    text.truncate(MAX_MESSAGE);
    // Where the text was cut, the start of a value too short to tell can be left: it goes too.
    let end = if cut {
        MAX_MESSAGE - (RUN - 1)
    } else {
        text.len()
    };
    let read = fold(text.iter().copied());
    let Quoted { runs, short } = Quoted::of(&read, sent);
    let mut covered = vec![false; read.len()];
    for at in 0..read.len() {
        let rest = &read[at..];
        if rest.get(..RUN).is_some_and(|run| runs.contains(run)) {
            covered[at..at + RUN].fill(true);
        }
        for (length, values) in short.iter().enumerate() {
            if !values.is_empty()
                && rest.get(..length).is_some_and(|part| values.contains(part))
                && (length >= ANYWHERE || stands_alone(&read, at, length))
            {
                covered[at..at + length].fill(true);
            }
        }
    }

    let mut out = String::with_capacity(message.len().min(MAX_MESSAGE));
    for at in 0..end {
        if !covered[at] {
            out.push(text[at]);
        } else if at == 0 || !covered[at - 1] {
            out.push_str(BLANK);
        }
    }
    out
}

/// What of a text the values sent have too.
struct Quoted<'a> {
    /// The stretches of `RUN` characters.
    runs: HashSet<&'a [char]>,
    /// The values shorter than one, by their length.
    short: [HashSet<Vec<char>>; RUN],
}

impl<'a> Quoted<'a> {
    fn of(read: &'a [char], sent: &[String]) -> Quoted<'a> {
        let stretches: HashSet<&[char]> = read.windows(RUN).collect();
        let mut runs: HashSet<&[char]> = HashSet::new();
        let mut short: [HashSet<Vec<char>>; RUN] = Default::default();
        for value in sent.iter().collect::<HashSet<_>>() {
            for form in forms(value) {
                if form.len() < RUN {
                    short[form.len()].insert(form);
                    continue;
                }
                for run in form.windows(RUN) {
                    if runs.len() == stretches.len() {
                        break;
                    }
                    if let Some(stretch) = stretches.get(run) {
                        runs.insert(*stretch);
                    }
                }
            }
        }
        Quoted { runs, short }
    }
}

/// How a text can quote a value: as it is, as JSON writes it inside a string, and in a URL. Each of
/// the last two as JavaScript writes it, and as Python's or Go's libraries do, whose errors a tool
/// passes on.
fn forms(value: &str) -> Vec<Vec<char>> {
    let text = value.trim_matches(SPACE);
    // `=` or `*` says nothing of anyone, and is all over an error's text.
    let sign = |byte: u8| byte.is_ascii() && !byte.is_ascii_alphanumeric();
    if text.is_empty() || (text.len() < ANYWHERE && text.bytes().all(sign)) {
        return Vec::new();
    }
    let json = Value::from(text).to_string();
    let json = json
        .strip_prefix('"')
        .and_then(|json| json.strip_suffix('"'))
        .unwrap_or(&json);
    let mut written = vec![
        text.to_owned(),
        json.to_owned(),
        escaped(json, |ch| ch >= '\u{7f}'),
        escaped(json, |ch| {
            matches!(ch, '&' | '<' | '>' | '\u{2028}' | '\u{2029}')
        }),
    ];
    for url in [encoded(text, b"-_.~!*'()"), encoded(text, b"-_.~")] {
        written.push(url.replace("%20", "+"));
        written.push(url);
    }
    let mut forms: Vec<Vec<char>> = Vec::with_capacity(written.len());
    for form in written {
        let form = fold(form.chars());
        if !forms.contains(&form) {
            forms.push(form);
        }
    }
    forms
}

/// JSON with these characters escaped too, each UTF-16 unit as `\uXXXX`.
fn escaped(json: &str, which: impl Fn(char) -> bool) -> String {
    let mut out = String::with_capacity(json.len());
    for ch in json.chars() {
        if which(ch) {
            for unit in ch.encode_utf16(&mut [0; 2]) {
                // Writing to a String can't fail.
                let _ = write!(out, "\\u{unit:04x}");
            }
        } else {
            out.push(ch);
        }
    }
    out
}

/// Percent-encoded, all but ASCII letters, digits and these signs.
fn encoded(text: &str, signs: &[u8]) -> String {
    let digit = |half: u8| char::from(b"0123456789ABCDEF"[usize::from(half)]);
    let mut out = String::with_capacity(text.len());
    for byte in text.bytes() {
        if byte.is_ascii_alphanumeric() || signs.contains(&byte) {
            out.push(char::from(byte));
        } else {
            out.extend(['%', digit(byte >> 4), digit(byte & 15)]);
        }
    }
    out
}

/// Whether what is at `at` isn't part of a longer word: `42` in `id 42`, not in `1428`.
fn stands_alone(read: &[char], at: usize, length: usize) -> bool {
    let word = |index: usize| {
        read.get(index)
            .is_some_and(|ch| ch.is_ascii_alphanumeric() || *ch == '_')
    };
    // Whether a word goes on from the character before to this one.
    let joined = |index: usize| index > 0 && word(index - 1) && word(index);
    !joined(at) && !joined(at + length)
}

/// ASCII letters in lower case, and nothing else changed: every language does that alike.
fn fold(text: impl Iterator<Item = char>) -> Vec<char> {
    text.map(|ch| ch.to_ascii_lowercase()).collect()
}

#[cfg(test)]
mod tests {
    use std::time::Instant;

    use serde_json::json;

    use super::*;
    use crate::cases_test::contract_dir;
    use crate::testing::{expand, parse, to_value, Held, Js};

    fn blanked(arguments: &Value, message: &str) -> Option<String> {
        without_sent(message, &sent_values(arguments.as_object())?)
    }

    #[test]
    fn the_shared_cases_give_the_expected_text() {
        let file = contract_dir().join("error-text.json");
        let Js::Array(cases) = parse(&std::fs::read_to_string(&file).expect("the shared cases"))
        else {
            panic!("{} isn't a list", file.display())
        };
        assert!(cases.len() >= 43, "only {} cases", cases.len());
        let mut wrong = Vec::new();
        for case in &cases {
            // A lone surrogate is U+FFFD here, in the arguments and in the text alike.
            let field = |name: &str| {
                let value = case.get(name).unwrap_or_else(|| panic!("a case's {name}"));
                to_value(&expand(value), &mut Held::default())
            };
            let message = field("message");
            let text = blanked(&field("arguments"), message.as_str().expect("a message"));
            if json!(text) != field("text") {
                wrong.push((field("name"), text));
            }
        }
        assert!(wrong.is_empty(), "{wrong:#?}");
    }

    #[test]
    fn a_number_goes_as_the_event_writes_it_and_as_rust_does() {
        for (number, message, text) in [
            (
                "1e21",
                "1e+21, 1e21 or 1000000000000000000000",
                "[INPUT], [INPUT] or [INPUT]",
            ),
            ("1e-7", "1e-7 or 0.0000001", "[INPUT] or [INPUT]"),
            ("0.00001", "0.00001 or 1e-5", "[INPUT] or [INPUT]"),
            (
                "7.0",
                "7 or 7.0, not 7.05 or 17",
                "[INPUT] or [INPUT], not [INPUT].05 or 17",
            ),
            // Past 2^53 the event has the nearest double, and the handler the integer.
            (
                "9007199254740993",
                "9007199254740993, 9007199254740992",
                "[INPUT], [INPUT]",
            ),
            ("-0.0", "0 or -0", "[INPUT] or [INPUT]"),
        ] {
            let arguments: Value = serde_json::from_str(&format!("{{\"n\":{number}}}")).unwrap();
            assert_eq!(
                blanked(&arguments, message).as_deref(),
                Some(text),
                "{number}"
            );
        }
    }

    #[test]
    fn a_number_counts_by_its_form_as_the_event_writes_it() {
        // `1.0` is one character there: with the text, 100,000 in all.
        for (length, text) in [(99_999, Some("Too long")), (100_000, None)] {
            let arguments = json!({ "note": "a".repeat(length), "n": 1.0 });
            assert_eq!(blanked(&arguments, "Too long").as_deref(), text);
        }
    }

    #[test]
    fn arguments_nested_without_end_are_read_without_recursion() {
        // The arguments and the text are two values. One level more is one too many.
        for (levels, text) in [(4_998, Some("No [INPUT]")), (4_999, None), (200_000, None)] {
            let mut nested = json!("Acme Ltd");
            for _ in 0..levels {
                nested = Value::Array(vec![nested]);
            }
            let arguments = Value::Object(Map::from_iter([("q".to_owned(), nested)]));
            assert_eq!(blanked(&arguments, "No Acme Ltd").as_deref(), text);
            crate::json::dispose(arguments);
        }
    }

    #[test]
    fn it_takes_a_bounded_time_whatever_the_text_and_the_arguments() {
        let mixed: String = (0..99_000u32)
            .map(|index| char::from(b'a' + (index * 7919 % 26) as u8))
            .collect();
        let slowest = [
            (json!({ "q": "a".repeat(99_000) }), "a".repeat(8_000)),
            (
                json!({ "q": format!("a{}b", " ".repeat(99_000)) }),
                " ".repeat(8_000),
            ),
            (
                json!({ "q": "\u{1f600}".repeat(99_000) }),
                format!("{} text", "\u{1f600}".repeat(7_000)),
            ),
            (
                json!({ "q": (0..4_900).map(|index| format!("v{index}")).collect::<Vec<_>>() }),
                "v1 ".repeat(3_000),
            ),
            (
                json!({ "q": (0..4_900).map(|index| 1e300 + f64::from(index) * 1e290).collect::<Vec<_>>() }),
                "the order could not be found ".repeat(280),
            ),
            (
                json!({ "q": mixed }),
                "the order could not be found ".repeat(280),
            ),
            // Every form of it is another.
            (
                json!({ "q": format!("'& {}", "\u{1f600}".repeat(99_000)) }),
                "the order could not be found ".repeat(280),
            ),
            // A text far longer than what is read of it.
            (json!({ "q": "Acme" }), "Acme ".repeat(10_000_000)),
        ];
        for (index, (arguments, message)) in slowest.iter().enumerate() {
            let started = Instant::now();
            assert!(blanked(arguments, message).is_some());
            let took = started.elapsed();
            println!("case {index}: {took:?}");
            assert!(took.as_secs() < 10, "case {index} took {took:?}");
        }
    }
}
