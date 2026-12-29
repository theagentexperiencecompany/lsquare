//! What a server's tool list says of its tools, for LSquare: each one's name, texts, parameters
//! and hints, and what of it this process has sent today. The values a schema holds (defaults,
//! examples, what an enum accepts) are never read into it, only how many an enum has: some
//! servers build them for each customer. A port of `packages/lsquare/src/mcp/catalog.ts`.

use std::collections::{HashMap, HashSet};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};

use serde_json::{Map, Value};

use crate::json::{js_entries, stringify, utf16_len};
use crate::normalize::sha256;
use crate::tools::{hints, is_parameter_name, is_type_name, MAX_PARAMETERS};

/// The tools one event carries, by the size of their texts, in characters: a long list takes
/// several events.
pub(crate) const MAX_EVENT_CHARS: usize = 64_000;
/// The most tools sent a day from each process, each change of one counted: a server that writes
/// its tools anew for every user would send them without end.
pub(crate) const MAX_TOOLS_A_DAY: usize = 2_000;
/// The most tools whose parameters are kept, for their calls.
pub(crate) const MAX_KEPT: usize = 10_000;
/// The most organizations remembered as recorded today: past it they are recorded again, with the
/// same IDs.
const MAX_CONNECTIONS: usize = 10_000;
/// The most branches of a schema read for its types.
pub(crate) const MAX_BRANCHES: usize = 20;
/// The most entries read of a schema's `required`.
const MAX_REQUIRED: usize = 10_000;

/// A tool as a server lists it, borrowed from the page it is in.
pub(crate) struct Listed<'a> {
    pub name: &'a str,
    pub title: Option<&'a str>,
    /// Its annotations' title, used where it has none of its own.
    pub annotated_title: Option<&'a str>,
    pub description: Option<&'a str>,
    pub schema: &'a Map<String, Value>,
    /// MCP's, in the order of [`crate::tools::HINTS`].
    pub hints: [Option<bool>; 4],
}

/// A listed tool as an event says it, before it is shaped and redacted; `None` for one without a
/// name. `describes`: whether its texts, and its parameters', may be recorded.
pub(crate) fn definition(tool: &Listed, describes: impl FnOnce(&str) -> bool) -> Option<Value> {
    if tool.name.is_empty() {
        return None;
    }
    let described = describes(tool.name);
    let mut out = Map::new();
    out.insert("name".into(), tool.name.into());
    let text = |text: Option<&str>| {
        text.filter(|text| described && !text.is_empty())
            .map(Value::from)
    };
    if let Some(title) = text(tool.title).or_else(|| text(tool.annotated_title)) {
        out.insert("title".into(), title);
    }
    if let Some(description) = text(tool.description) {
        out.insert("description".into(), description);
    }
    if let Some(parameters) = parameters(tool.schema, described) {
        out.insert("parameters".into(), parameters);
    }
    let annotations = hints(tool.hints);
    if !annotations.is_empty() {
        out.insert("annotations".into(), Value::Object(annotations));
    }
    Some(Value::Object(out))
}

/// The parameters an input schema declares at its root.
pub(crate) enum Declared<'a> {
    Named(&'a Map<String, Value>),
    /// An object that declares none.
    Nothing,
}

/// `None` where a schema doesn't say, by being more than an object with properties (a union, a
/// reference).
pub(crate) fn declared(schema: &Map<String, Value>) -> Option<Declared<'_>> {
    match schema.get("properties") {
        Some(Value::Object(properties)) => Some(Declared::Named(properties)),
        Some(Value::Array(_)) => Some(Declared::Nothing),
        _ => {
            let plain = schema.get("type").and_then(Value::as_str) == Some("object")
                && ["anyOf", "oneOf", "allOf", "$ref"]
                    .iter()
                    .all(|key| !schema.contains_key(*key));
            plain.then_some(Declared::Nothing)
        }
    }
}

impl Declared<'_> {
    pub(crate) fn has(&self, name: &str) -> bool {
        match self {
            Declared::Named(properties) => properties.contains_key(name),
            Declared::Nothing => false,
        }
    }
}

/// One more parameter than events carry is kept, so what builds the event can tell that some were
/// left out.
fn parameters(root: &Map<String, Value>, described: bool) -> Option<Value> {
    let Declared::Named(properties) = declared(root)? else {
        return Some(Value::Array(Vec::new()));
    };
    let required: HashSet<&str> = root
        .get("required")
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
        .take(MAX_REQUIRED)
        .filter_map(Value::as_str)
        .collect();
    let text = |schema: Option<&Value>, key: &str| {
        own(schema, key)
            .and_then(Value::as_str)
            .filter(|text| !text.is_empty())
            .map(Value::from)
    };
    let parameters = js_entries(properties, MAX_PARAMETERS + 1)
        .filter(|(name, _)| is_parameter_name(name))
        .take(MAX_PARAMETERS + 1)
        .map(|(name, given)| {
            let target = resolved(root, Some(given));
            let mut out = Map::new();
            out.insert("name".into(), name.clone().into());
            if let Some(types) = types(root, target) {
                out.insert("type".into(), types.into());
            }
            let items = own(branch(root, target, "items"), "items");
            if let Some(types) = types(root, resolved(root, items)) {
                out.insert("items".into(), types.into());
            }
            if required.contains(name.as_str()) {
                out.insert("required".into(), true.into());
            }
            if described {
                let description =
                    text(Some(given), "description").or_else(|| text(target, "description"));
                if let Some(description) = description {
                    out.insert("description".into(), description);
                }
            }
            if let Some(format) = text(branch(root, target, "format"), "format") {
                out.insert("format".into(), format);
            }
            if let Some(values) = enum_count(root, target) {
                out.insert("enumCount".into(), values.into());
            }
            Value::Object(out)
        })
        .collect();
    Some(parameters)
}

fn own<'a>(schema: Option<&'a Value>, key: &str) -> Option<&'a Value> {
    schema?.as_object()?.get(key)
}

/// What a schema is, or what its `$ref` to one of the root's own definitions is: followed once.
fn resolved<'a>(root: &'a Map<String, Value>, schema: Option<&'a Value>) -> Option<&'a Value> {
    let reference = own(schema, "$ref").and_then(Value::as_str);
    let target = reference.and_then(|reference| {
        let (group, name) = reference.strip_prefix("#/")?.split_once('/')?;
        let known = matches!(group, "$defs" | "definitions");
        (known && !name.is_empty() && !name.contains('/')).then_some((group, name))
    });
    match target {
        Some((group, name)) => own(root.get(group), name),
        None => schema,
    }
}

/// A schema's alternatives: those of its `anyOf` or `oneOf`, or itself.
fn branches<'a>(root: &'a Map<String, Value>, schema: Option<&'a Value>) -> Vec<Option<&'a Value>> {
    let several = own(schema, "anyOf")
        .filter(|several| !several.is_null())
        .or_else(|| own(schema, "oneOf"));
    match several {
        Some(Value::Array(several)) => several
            .iter()
            .take(MAX_BRANCHES)
            .map(|item| resolved(root, Some(item)))
            .collect(),
        _ => vec![schema],
    }
}

/// The first alternative with a field, as for a parameter that may also be null.
fn branch<'a>(
    root: &'a Map<String, Value>,
    schema: Option<&'a Value>,
    key: &str,
) -> Option<&'a Value> {
    branches(root, schema)
        .into_iter()
        .find(|item| own(*item, key).is_some())
        .flatten()
}

/// The types a schema takes, each once, in the order they come, as an event joins them.
fn types(root: &Map<String, Value>, schema: Option<&Value>) -> Option<String> {
    let mut names: Vec<&str> = Vec::new();
    for item in branches(root, schema) {
        let given = match own(item, "type") {
            Some(Value::Array(several)) => several.as_slice(),
            Some(one) => std::slice::from_ref(one),
            None => &[],
        };
        for name in given.iter().take(MAX_BRANCHES).filter_map(Value::as_str) {
            if is_type_name(name) && !names.contains(&name) {
                names.push(name);
            }
        }
    }
    (!names.is_empty()).then(|| names.join("|"))
}

/// How many values a schema lists, in an `enum` or as alternatives of one each.
fn enum_count(root: &Map<String, Value>, schema: Option<&Value>) -> Option<usize> {
    let count = branches(root, schema)
        .into_iter()
        .map(|item| match own(item, "enum") {
            Some(Value::Array(values)) => values.len(),
            _ => usize::from(own(item, "const").is_some()),
        })
        .sum();
    (count > 0).then_some(count)
}

/// The parameters a call passed, of those its tool declares, and how many others: an agent made
/// their names up, perhaps from what it was asked, so that is all that is said of them.
#[derive(Debug, Clone, Default, PartialEq)]
pub(crate) struct Passed {
    /// `None` when the tool's parameters aren't known.
    pub names: Option<Vec<String>>,
    pub undeclared: u64,
}

impl Passed {
    pub(crate) fn of(
        arguments: Option<&Map<String, Value>>,
        declared: impl Fn(&str) -> bool,
    ) -> Passed {
        let empty = Map::new();
        let arguments = arguments.unwrap_or(&empty);
        let undeclared = arguments.keys().filter(|name| !declared(name)).count();
        let names = js_entries(arguments, usize::MAX)
            .map(|(name, _)| name)
            .filter(|name| declared(name) && is_parameter_name(name))
            .take(MAX_PARAMETERS)
            .cloned()
            .collect();
        Passed {
            names: Some(names),
            undeclared: undeclared as u64,
        }
    }
}

/// Some of a list's tools, for one event.
#[derive(Debug)]
pub(crate) struct Group {
    pub tools: Vec<Value>,
    /// Each tool's digest, in the same order, for the event's ID.
    pub digests: Vec<String>,
}

/// What a client has recorded of its servers' lists today, and the parameters they last declared.
/// Kept by the client, not by a server: many are made anew for every request.
///
/// What is about to be sent is claimed first, so of two lists answered at once only one sends it,
/// and given back if its event isn't queued.
#[derive(Default)]
pub(crate) struct Discovery {
    held: Mutex<Held>,
}

/// A tool, by the name of its server and its own.
type Key = (Option<String>, String);

#[derive(Default)]
struct Held {
    /// The day (UTC, `YYYY-MM-DD`) `connections` and `tools` are of.
    day: String,
    /// The organizations recorded, each with the name of the server it listed.
    connections: HashSet<(String, Option<String>)>,
    /// The digests of the tools sent, each with the name of the server that lists it.
    tools: HashSet<Key>,
    /// Each tool's parameters, as a list last gave them.
    parameters: HashMap<Key, Arc<HashSet<String>>>,
}

impl Discovery {
    fn lock(&self) -> MutexGuard<'_, Held> {
        self.held.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Keeps the parameters each tool declares, for its calls: a tool whose schema doesn't say
    /// has none kept.
    pub(crate) fn keep(&self, server: Option<&str>, tools: &[Value]) {
        let mut held = self.lock();
        for tool in tools {
            let Some(name) = tool.get("name").and_then(Value::as_str) else {
                continue;
            };
            let key = (server.map(str::to_owned), name.to_owned());
            // One with more than an event carries was read only in part: which others it declares
            // isn't known.
            let parameters = tool
                .get("parameters")
                .and_then(Value::as_array)
                .filter(|parameters| parameters.len() <= MAX_PARAMETERS);
            let Some(parameters) = parameters else {
                held.parameters.remove(&key);
                continue;
            };
            if held.parameters.len() < MAX_KEPT || held.parameters.contains_key(&key) {
                let names = parameters
                    .iter()
                    .filter_map(|parameter| parameter.get("name")?.as_str())
                    .map(str::to_owned)
                    .collect();
                held.parameters.insert(key, Arc::new(names));
            }
        }
    }

    /// The parameters a tool declares, as a list last gave them in this process.
    pub(crate) fn kept(&self, server: Option<&str>, tool: &str) -> Option<Arc<HashSet<String>>> {
        let key = (server.map(str::to_owned), tool.to_owned());
        self.lock().parameters.get(&key).cloned()
    }

    /// The tools of a list not sent yet on `day`, as they are now, in as many groups as they need
    /// events: each claimed, until `release` gives it back.
    pub(crate) fn unsent(&self, day: &str, server: Option<&str>, tools: Vec<Value>) -> Vec<Group> {
        // Written out before anything is locked.
        let written: Vec<(Value, String, usize)> = tools
            .into_iter()
            .map(|tool| {
                let json = stringify(&tool);
                let digest = sha256(&json);
                (tool, digest, utf16_len(&json))
            })
            .collect();
        let mut held = self.lock();
        held.on(day);
        let mut groups: Vec<Group> = Vec::new();
        let mut chars = 0;
        for (tool, digest, length) in written {
            let key = (server.map(str::to_owned), digest);
            if held.tools.contains(&key) {
                continue;
            }
            if held.tools.len() >= MAX_TOOLS_A_DAY {
                break;
            }
            let digest = key.1.clone();
            held.tools.insert(key);
            match groups.last_mut() {
                Some(group) if chars + length <= MAX_EVENT_CHARS => {
                    group.tools.push(tool);
                    group.digests.push(digest);
                    chars += length;
                }
                _ => {
                    groups.push(Group {
                        tools: vec![tool],
                        digests: vec![digest],
                    });
                    chars = length;
                }
            }
        }
        groups
    }

    /// Gives back what `unsent` claimed on `day`: its event wasn't queued, so a later list sends it.
    pub(crate) fn release(&self, day: &str, server: Option<&str>, digests: Vec<String>) {
        let mut held = self.lock();
        if held.day == day {
            for digest in digests {
                held.tools.remove(&(server.map(str::to_owned), digest));
            }
        }
    }

    /// Whether an organization that listed a server's tools on `day` is still to be recorded:
    /// claimed then, until `disconnect` gives it back. One whose `identify` answered past midnight
    /// is of the day before, which may be recorded no longer: it is to be recorded all the same.
    pub(crate) fn connect(&self, day: &str, org_id: &str, server: Option<&str>) -> bool {
        let mut held = self.lock();
        if held.day != day {
            return true;
        }
        let key = (org_id.to_owned(), server.map(str::to_owned));
        if held.connections.contains(&key) {
            return false;
        }
        if held.connections.len() >= MAX_CONNECTIONS {
            held.connections.clear();
        }
        held.connections.insert(key)
    }

    /// Gives back what `connect` claimed on `day`: its event wasn't queued.
    pub(crate) fn disconnect(&self, day: &str, org_id: &str, server: Option<&str>) {
        let mut held = self.lock();
        if held.day == day {
            held.connections
                .remove(&(org_id.to_owned(), server.map(str::to_owned)));
        }
    }
}

impl Held {
    /// Starts the day's record again where `day` isn't the one it is of.
    fn on(&mut self, day: &str) {
        if self.day != day {
            day.clone_into(&mut self.day);
            self.connections.clear();
            self.tools.clear();
        }
    }
}
