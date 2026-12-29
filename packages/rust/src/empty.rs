//! Whether a call's result holds anything: said as yes or no, on the app's own server, so a call
//! that found nothing can be told from one that did without its result being sent.

use rmcp::model::{CallToolResult, ContentBlock};
use serde_json::Value;

/// A longer text holds something: the most that is parsed on a call.
const MAX_TEXT: usize = 10_000;
/// How many values are looked at, and how deep. Past either there is something.
const MAX_VALUES: usize = 1_000;
const MAX_DEPTH: usize = 32;

/// What was seen of a result on the way.
struct Seen {
    /// A list with no items.
    list: bool,
    /// A zero or a false outside a list: beside an empty list, its count; on its own, the answer.
    zero: bool,
    left: usize,
}

/// True when the tool found nothing: every value in its result is null, blank, or a list or object
/// of such values, or a zero or false beside a list with no items (`{"orders":[],"total":0}`).
/// `{"balance":0}` is an answer, and so is any other text ("No orders found" too). The structured
/// content decides where it has an empty list; otherwise the text must be empty too.
pub(crate) fn empty_result(result: &CallToolResult) -> bool {
    let mut seen = Seen {
        list: false,
        zero: false,
        left: MAX_VALUES,
    };
    if let Some(structured) = &result.structured_content {
        if !seen.nothing_in(structured, false, 0) || (seen.zero && !seen.list) {
            return false;
        }
    }
    let settled = seen.list;
    for block in &result.content {
        match block {
            ContentBlock::Text(text) if settled || seen.nothing_in_text(&text.text, false, 0) => {}
            _ => return false,
        }
    }
    seen.list || !seen.zero
}

impl Seen {
    /// Whether a value holds nothing.
    fn nothing_in(&mut self, value: &Value, in_list: bool, depth: usize) -> bool {
        if self.left == 0 || depth > MAX_DEPTH {
            return false;
        }
        self.left -= 1;
        match value {
            Value::Null => true,
            Value::String(text) => self.nothing_in_text(text, in_list, depth),
            Value::Bool(yes) => !yes && self.zero_in(in_list),
            Value::Number(number) => number.as_f64() == Some(0.0) && self.zero_in(in_list),
            Value::Array(items) => {
                self.list |= items.is_empty();
                items
                    .iter()
                    .all(|item| self.nothing_in(item, true, depth + 1))
            }
            Value::Object(fields) => fields
                .values()
                .all(|item| self.nothing_in(item, in_list, depth + 1)),
        }
    }

    /// Notes a zero or a false. A list of zeros has items.
    fn zero_in(&mut self, in_list: bool) -> bool {
        self.zero = true;
        !in_list
    }

    /// Whether a text is blank, or the JSON of something that holds nothing. JSON with half a
    /// surrogate pair in it, which serde_json refuses, holds something here alone.
    fn nothing_in_text(&mut self, text: &str, in_list: bool, depth: usize) -> bool {
        if text.len() > MAX_TEXT {
            return false;
        }
        // JSON's own whitespace, the same in every language's SDK.
        let text = text.trim_matches([' ', '\t', '\r', '\n']);
        if matches!(text, "" | "null" | "\"\"") {
            return true;
        }
        text.starts_with(['[', '{'])
            && serde_json::from_str(text)
                .is_ok_and(|parsed: Value| self.nothing_in(&parsed, in_list, depth + 1))
    }
}
