//! What a server's tool list gives to record: `packages/contract/tool-lists.json`, which
//! TypeScript's `mcp-discovery.test.ts` passes too, the same tools read by both SDKs, and what a
//! client remembers of its servers' lists. `tests/discovery.rs` has it over a real connection.

use serde_json::{json, Map, Value};

use crate::cases_test::{
    compare, contract_dir, file_url, ingestion, node, sdk, skip_without_node, CAPTURED_AT,
};
use crate::catalog::{declared, definition, Discovery, Group, Listed, Passed};
use crate::event::{
    after_hook, build_call, build_listing, Announced, CallData, CallHead, Context, Listing,
};
use crate::json::stringify;
use crate::redact::ORDER;
use crate::testing::{expand, parse, to_value, Held, Js};
use crate::tools::HINTS;

/// The cases that differ, and why.
const DIFFERENT: [(&str, &str); 1] = [(
    "a name the ingestion refuses isn't sent, nor one of more than 128 characters",
    "A Rust string can't hold a lone surrogate: here it is U+FFFD, which the ingestion takes, so the names that have one are sent with that.",
)];

fn context() -> Context {
    Context {
        sdk: sdk(),
        patterns: ORDER.to_vec(),
        redact_keys: Vec::new(),
        max_event_bytes: 256 * 1024,
    }
}

fn shared(kind: &str) -> Vec<Js> {
    let path = contract_dir().join("tool-lists.json");
    let text = std::fs::read_to_string(&path)
        .unwrap_or_else(|error| panic!("{}: {error}", path.display()));
    match parse(&text).get(kind) {
        Some(Js::Array(cases)) if !cases.is_empty() => cases.clone(),
        _ => panic!("no {kind} in {}", path.display()),
    }
}

fn field(case: &Js, name: &str) -> Option<Value> {
    let value = case.get(name)?;
    Some(to_value(&expand(value), &mut Held::default()))
}

fn name_of(case: &Js) -> String {
    case.get("name").and_then(Js::as_text).expect("a name")
}

/// A listed tool, from MCP's JSON of it.
fn read(tool: &Value, described: bool) -> Option<Value> {
    let empty = Map::new();
    let annotations = tool.get("annotations");
    let hint = |name: &str| annotations?.get(name)?.as_bool();
    let listed = Listed {
        name: tool.get("name")?.as_str()?,
        title: tool.get("title").and_then(Value::as_str),
        annotated_title: annotations
            .and_then(|annotations| annotations.get("title"))
            .and_then(Value::as_str),
        description: tool.get("description").and_then(Value::as_str),
        schema: tool
            .get("inputSchema")
            .and_then(Value::as_object)
            .unwrap_or(&empty),
        hints: HINTS.map(hint),
    };
    definition(&listed, |_| described)
}

fn tools_listing(tools: Vec<Value>) -> Listing {
    Listing {
        captured_at: CAPTURED_AT.into(),
        server: Some(json!({ "name": "orders", "version": "1.0.0" })),
        what: Announced::Tools {
            tools: tools.into(),
            digests: vec!["a".into()],
        },
    }
}

fn connection_listing(org_id: &str, connection: &Value) -> Listing {
    let given = |key: &str| connection.get(key).cloned();
    Listing {
        captured_at: CAPTURED_AT.into(),
        server: given("server"),
        what: Announced::Connection {
            org_id: org_id.into(),
            client: given("client"),
            protocol_version: given("protocolVersion"),
        },
    }
}

fn built(listing: &Listing, context: &Context) -> Map<String, Value> {
    build_listing(listing, context, false)
        .expect("an event")
        .event
}

/// What `before_send` returns becomes, given what it was given.
fn hooked(listing: &Listing, hook: impl FnOnce(&mut Map<String, Value>)) -> Map<String, Value> {
    let draft = build_listing(listing, &context(), true).expect("an event");
    let mut given = draft.event.clone();
    hook(&mut given);
    after_hook(&given, draft, &context())
        .expect("an event")
        .event
}

#[test]
fn the_shared_connections_give_their_events() {
    let mut events = Vec::new();
    for case in shared("connections") {
        let connection = field(&case, "connection").expect("a connection");
        let org_id = connection["orgId"].as_str().expect("an organization");
        let event = built(&connection_listing(org_id, &connection), &context());
        let found = compare(&event, case.get("event").expect("its event"));
        assert_eq!(found, None, "{}", name_of(&case));
        events.push(stringify(&event));
    }
    if !skip_without_node("the contract's validator (validate.ts)") {
        let verdicts = ingestion(&events);
        assert!(verdicts.iter().all(|said| said == "valid"), "{verdicts:?}");
    }
}

#[test]
fn the_shared_tools_give_their_events() {
    let mut events = Vec::new();
    let mut differing = Vec::new();
    for case in shared("tools") {
        let listed = field(&case, "listed").expect("a list");
        let described = field(&case, "descriptions") != Some(Value::Bool(false));
        let tools = listed.as_array().expect("tools").iter();
        let tools = tools.filter_map(|tool| read(tool, described)).collect();
        let event = built(&tools_listing(tools), &context());
        events.push(stringify(&event));
        let mut event = event;
        let id = event.shift_remove("eventId").expect("an ID");
        let id = id.as_str().expect("a string");
        assert!(id.len() == 66 && id.starts_with("t/"), "{id}");
        if let Some(found) = compare(&event, case.get("event").expect("its event")) {
            differing.push((name_of(&case), found));
        }
    }
    let names: Vec<&str> = differing.iter().map(|(name, _)| name.as_str()).collect();
    assert_eq!(names, DIFFERENT.map(|(name, _)| name), "{differing:?}");
    if !skip_without_node("the contract's validator (validate.ts)") {
        let verdicts = ingestion(&events);
        assert!(verdicts.iter().all(|said| said == "valid"), "{verdicts:?}");
    }
}

/// The rest of the case that differs: every name but those with a lone surrogate.
#[test]
fn a_name_the_ingestion_refuses_isnt_sent() {
    let long = "n".repeat(129);
    let most = "é".repeat(128);
    let mut properties = Map::new();
    for name in ["", "nul\0", "ok", &long, &most] {
        properties.insert(name.into(), json!({}));
    }
    let tools = [
        json!({ "name": "" }),
        json!({ "name": "nul\0" }),
        json!({ "name": "x".repeat(513) }),
        json!({ "name": "good", "inputSchema": { "properties": properties } }),
    ];
    let tools: Vec<Value> = tools.iter().filter_map(|tool| read(tool, true)).collect();
    // One without a name is no tool; the ingestion's own rules are the event's.
    assert_eq!(tools.len(), 3);
    let event = built(&tools_listing(tools), &context());
    assert_eq!(
        event["tools"],
        json!([{ "name": "good", "parameters": [{ "name": "ok" }, { "name": most }] }])
    );
    assert_eq!(event["dropped"], json!({ "tools": "missing_name" }));
}

#[test]
fn the_shared_calls_give_their_names() {
    for case in shared("calls") {
        let schema = field(&case, "inputSchema").expect("a schema");
        let schema = schema.as_object().expect("an object");
        let args = field(&case, "args");
        let args = args.as_ref().and_then(Value::as_object);
        let names = field(&case, "inputNames").expect("names");
        let undeclared = field(&case, "undeclaredInputs").expect("a count");
        let check = |passed: Passed| {
            assert_eq!(json!(passed.names), names, "{}", name_of(&case));
            assert_eq!(json!(passed.undeclared), undeclared, "{}", name_of(&case));
        };
        // From the tool's own schema, and from what a list of it left.
        let declared = declared(schema).expect("a schema that says");
        check(Passed::of(args, |name| declared.has(name)));
        let discovery = Discovery::default();
        let tool = read(&json!({ "name": "tool", "inputSchema": schema }), false);
        discovery.keep(Some("orders"), &[tool.expect("a tool")]);
        let kept = discovery.kept(Some("orders"), "tool").expect("its names");
        check(Passed::of(args, |name| kept.contains(name)));
        assert!(discovery.kept(None, "tool").is_none());
    }
}

#[cfg(feature = "rmcp")]
#[test]
fn the_shared_results_are_empty_or_not() {
    for case in shared("results") {
        let result = field(&case, "result").expect("a result");
        let result = serde_json::from_value(result).expect("MCP's result");
        assert_eq!(
            json!(crate::empty::empty_result(&result)),
            field(&case, "emptyResult").expect("whether it is"),
            "{}",
            name_of(&case)
        );
    }
}

#[test]
fn whether_a_result_was_empty_is_in_its_event() {
    let given = CallHead {
        empty_result: Some(true),
        ..head(Passed::default())
    };
    let build = |head: &CallHead, hook| {
        build_call(&CallData::default(), head, &context(), hook).expect("an event")
    };
    assert_eq!(build(&given, false).event["emptyResult"], true);
    let limited = CallHead {
        diagnostics: true,
        ..given.clone()
    };
    assert!(!build(&limited, false).event.contains_key("emptyResult"));
    // `before_send` may change it, and leave it out.
    for (value, left) in [
        (json!(false), Some(json!(false))),
        (json!("yes"), None),
        (Value::Null, None),
    ] {
        let draft = build(&given, true);
        let mut out = draft.event.clone();
        assert_eq!(out["emptyResult"], true);
        out.insert("emptyResult".into(), value);
        let event = after_hook(&out, draft, &context()).expect("an event").event;
        assert_eq!(event.get("emptyResult"), left.as_ref());
    }
}

/// Numbers that look random and are the same on every run.
struct Dice(u64);

impl Dice {
    fn roll(&mut self, sides: usize) -> usize {
        self.0 = self
            .0
            .wrapping_mul(6_364_136_223_846_793_005)
            .wrapping_add(1_442_695_040_888_963_407);
        (self.0 >> 33) as usize % sides
    }

    fn pick<T: Clone>(&mut self, from: &[T]) -> T {
        from[self.roll(from.len())].clone()
    }

    /// A schema, of the shapes schema generators write and some nobody should.
    fn schema(&mut self, depth: usize) -> Value {
        let mut out = Map::new();
        if self.roll(3) > 0 {
            let types = [
                json!("string"),
                json!("integer"),
                json!("array"),
                json!("object"),
                json!(["integer", "null", "integer"]),
                json!(["string", 7, "text"]),
                json!("Text"),
                json!(null),
            ];
            out.insert("type".into(), self.pick(&types));
        }
        let texts = [json!("What to find."), json!(""), json!(5), json!("Éé 😀")];
        for (key, odds) in [("description", 2), ("title", 6), ("default", 5)] {
            if self.roll(odds) == 0 {
                out.insert(key.into(), self.pick(&texts));
            }
        }
        if self.roll(4) == 0 {
            let formats = [
                json!("date-time"),
                json!("a b"),
                json!(""),
                json!("x".repeat(65)),
            ];
            out.insert("format".into(), self.pick(&formats));
        }
        if self.roll(4) == 0 {
            let values = [json!(["a", "b"]), json!([]), json!("a"), json!([null])];
            out.insert("enum".into(), self.pick(&values));
        }
        if self.roll(6) == 0 {
            out.insert("const".into(), self.pick(&[json!(null), json!("one")]));
        }
        if self.roll(4) == 0 {
            let references = [
                "#/$defs/one",
                "#/$defs/two",
                "#/definitions/three",
                "#/$defs/missing",
                "#/$defs/one/two",
                "#/$defs/",
                "#/properties/0",
                "https://acme.test/schema",
            ];
            out.insert("$ref".into(), self.pick(&references).into());
        }
        if depth > 0 {
            if self.roll(3) == 0 {
                out.insert("items".into(), self.schema(depth - 1));
            }
            for key in ["anyOf", "oneOf"] {
                if self.roll(4) == 0 {
                    let several = (0..self.roll(25)).map(|_| self.schema(depth - 1));
                    let several: Vec<Value> = several.collect();
                    let several = self.pick(&[json!(several), json!(several), json!(null)]);
                    out.insert(key.into(), several);
                }
            }
        }
        if self.roll(20) == 0 {
            return self.pick(&[json!(true), json!(null), json!("string"), json!([])]);
        }
        Value::Object(out)
    }

    fn tool(&mut self, index: usize) -> Value {
        let names = [
            "query",
            "limit",
            "10",
            "2",
            "01",
            "__proto__",
            "constructor",
            "ann@example.com",
            "",
            "été",
            "a b",
        ];
        let mut properties = Map::new();
        for _ in 0..self.roll(8) {
            let name = self.pick(&names);
            let schema = self.schema(2);
            properties.insert(name.into(), schema);
        }
        if self.roll(30) == 0 {
            for index in 0..99 + self.roll(5) {
                properties.insert(format!("p{index}"), json!({ "type": "string" }));
            }
        }
        let mut schema = Map::new();
        schema.insert(
            "type".into(),
            self.pick(&[json!("object"), json!("object"), json!(null)]),
        );
        if self.roll(8) > 0 {
            schema.insert("properties".into(), Value::Object(properties));
        } else if self.roll(3) == 0 {
            schema.insert(
                "properties".into(),
                self.pick(&[json!([1]), json!(null), json!(3)]),
            );
        }
        let required: Vec<Value> = (0..self.roll(4))
            .map(|_| self.pick(&names).into())
            .chain([json!(7)])
            .collect();
        if self.roll(2) == 0 {
            schema.insert(
                "required".into(),
                self.pick(&[json!(required), json!("query")]),
            );
        }
        for key in ["anyOf", "$ref"] {
            if self.roll(10) == 0 {
                schema.insert(key.into(), json!(null));
            }
        }
        let (one, two, three) = (self.schema(1), self.schema(1), self.schema(1));
        schema.insert("$defs".into(), json!({ "one": one, "two": two }));
        schema.insert("definitions".into(), json!({ "three": three }));
        let mut tool = json!({ "name": format!("tool_{index}"), "inputSchema": schema });
        for key in ["title", "description"] {
            if self.roll(2) == 0 {
                tool[key] = self
                    .pick(&["", "Finds orders.", "Ask jane@acme.test."])
                    .into();
            }
        }
        if self.roll(2) == 0 {
            let mut annotations = Map::new();
            for hint in HINTS {
                if self.roll(2) == 0 {
                    annotations.insert(hint.into(), (self.roll(2) == 0).into());
                }
            }
            if self.roll(2) == 0 {
                annotations.insert("title".into(), "Search".into());
            }
            tool["annotations"] = Value::Object(annotations);
        }
        tool
    }
}

/// As the wrapper there reads a list: its events' JSON text, given each list on a line of its own.
const TYPESCRIPT: &str = r"
import { readFileSync } from 'node:fs'
const [src, sdk, capturedAt] = process.argv.slice(1)
const { definitionOf } = await import(`${src}/mcp/catalog.ts`)
const { buildTools } = await import(`${src}/event.ts`)
const { resolvePatterns } = await import(`${src}/redact.ts`)
const context = { sdk: JSON.parse(sdk), patterns: resolvePatterns(undefined), redactKeys: [], maxEventBytes: 256 * 1024 }
const lines = readFileSync(0, 'utf8').split('\n').filter(Boolean)
process.stdout.write(JSON.stringify(lines.map((line) => {
  const { described, listed } = JSON.parse(line)
  const tools = listed.map((tool) => definitionOf(tool, () => described)).filter((tool) => tool !== undefined)
  const built = buildTools({ capturedAt, server: { name: 'orders', version: '1.0.0' }, tools, digests: ['a'] }, context, false)
  return built.ok ? JSON.stringify(built.draft.event) : built.code
})))
";

#[test]
fn a_tool_is_read_as_typescript_reads_it() {
    let source = std::env::var_os("LSQUARE_TYPESCRIPT_SRC").map_or_else(
        || contract_dir().join("../lsquare/src"),
        std::path::PathBuf::from,
    );
    if !source.join("mcp/catalog.ts").exists() {
        eprintln!(
            "skipped: the TypeScript SDK's source isn't at {}",
            source.display()
        );
        return;
    }
    if skip_without_node("identity with TypeScript's tool lists") {
        return;
    }
    let mut dice = Dice(20_261_028);
    let lists: Vec<(bool, Vec<Value>)> = (0..400)
        .map(|list| {
            let tools = 1 + dice.roll(3);
            let tools = (0..tools).map(|index| dice.tool(index)).collect();
            (list % 5 != 0, tools)
        })
        .collect();
    let input: String = lists
        .iter()
        .map(|(described, listed)| {
            json!({ "described": described, "listed": listed }).to_string() + "\n"
        })
        .collect();
    let args = [file_url(&source), stringify(&sdk()), CAPTURED_AT.to_owned()];
    let written: Vec<String> =
        serde_json::from_str(&node(TYPESCRIPT, &args, &input)).expect("TypeScript's events");
    assert_eq!(written.len(), lists.len());
    for ((described, listed), theirs) in lists.iter().zip(written) {
        let tools = listed.iter().filter_map(|tool| read(tool, *described));
        let ours = built(&tools_listing(tools.collect()), &context());
        assert_eq!(stringify(&ours), theirs, "of {}", json!(listed));
    }
    println!(
        "{} lists are written byte for byte as TypeScript writes them",
        lists.len()
    );
}

fn tool(name: &str, description: &str) -> Value {
    json!({ "name": name, "description": description })
}

fn listed_names(groups: &[Group]) -> Vec<Vec<&str>> {
    groups
        .iter()
        .map(|group| {
            assert_eq!(group.tools.len(), group.digests.len());
            let names = group.tools.iter().filter_map(|tool| tool["name"].as_str());
            names.collect()
        })
        .collect()
}

#[test]
fn a_tool_is_sent_once_a_day_and_again_alone_when_it_changes() {
    let discovery = Discovery::default();
    let (day, server) = ("2026-10-28", Some("orders"));
    let list = |second: &str| vec![tool("search", "Finds orders."), tool("cancel", second)];
    let sent = discovery.unsent(day, server, list("Cancels one."));
    assert_eq!(listed_names(&sent), [["search", "cancel"]]);
    assert!(discovery
        .unsent(day, server, list("Cancels one."))
        .is_empty());
    let changed = discovery.unsent(day, server, list("Cancels an order."));
    assert_eq!(listed_names(&changed), [["cancel"]]);
    // The same tool of another server is that one's to be known by.
    let other = discovery.unsent(day, Some("billing"), list("Cancels an order."));
    assert_eq!(listed_names(&other), [["search", "cancel"]]);
    // The next day all of it again.
    let next = discovery.unsent("2026-10-29", server, list("Cancels an order."));
    assert_eq!(listed_names(&next), [["search", "cancel"]]);
    assert_eq!(
        next[0].digests[0], sent[0].digests[0],
        "a tool's digest is its own"
    );
}

#[test]
fn what_wasnt_queued_is_given_again() {
    let discovery = Discovery::default();
    let (day, server) = ("2026-10-28", Some("orders"));
    let list = || vec![tool("search", "Finds orders.")];
    let [group] = &mut discovery.unsent(day, server, list())[..] else {
        panic!("one event")
    };
    discovery.release(day, server, std::mem::take(&mut group.digests));
    assert_eq!(discovery.unsent(day, server, list()).len(), 1);
    assert!(discovery.connect(day, "acme", server));
    assert!(!discovery.connect(day, "acme", server));
    assert!(discovery.connect(day, "acme", None) && discovery.connect(day, "other", server));
    discovery.disconnect(day, "acme", server);
    assert!(discovery.connect(day, "acme", server));
    // One of the day before, whose `identify` answered past midnight, is recorded all the same,
    // and takes nothing from the new day's.
    assert!(discovery.connect("2026-10-27", "acme", server));
    assert!(discovery
        .unsent("2026-10-29", server, Vec::new())
        .is_empty());
    assert!(discovery.connect(day, "acme", server));
    assert!(discovery.connect("2026-10-29", "acme", server));
    assert!(!discovery.connect("2026-10-29", "acme", server));
}

#[test]
fn of_lists_answered_at_once_one_sends_a_tool() {
    let discovery = Discovery::default();
    let start = std::sync::Barrier::new(8);
    let sent: usize = std::thread::scope(|scope| {
        let lists: Vec<_> = (0..8)
            .map(|_| {
                scope.spawn(|| {
                    start.wait();
                    let tools = (0..50).map(|index| tool(&format!("t{index}"), "The same."));
                    let groups = discovery.unsent("2026-10-28", None, tools.collect());
                    let connected = discovery.connect("2026-10-28", "acme", None);
                    groups.iter().map(|group| group.tools.len()).sum::<usize>()
                        + usize::from(connected)
                })
            })
            .collect();
        lists.into_iter().map(|list| list.join().unwrap()).sum()
    });
    assert_eq!(sent, 51);
}

#[test]
fn a_long_list_takes_several_events_and_a_day_has_a_most() {
    let discovery = Discovery::default();
    let text = "x".repeat(1_000);
    let list = |from: usize, to: usize| -> Vec<Value> {
        (from..to)
            .map(|index| tool(&format!("t{index:04}"), &text))
            .collect()
    };
    let groups = discovery.unsent("2026-10-28", None, list(0, 100));
    let length = stringify(&list(0, 1)[0]).len();
    let each = 64_000 / length;
    let sizes: Vec<usize> = groups.iter().map(|group| group.tools.len()).collect();
    assert_eq!(sizes, [each, 100 - each]);
    // One larger than an event's share goes alone.
    let large = vec![
        tool("a", "small"),
        tool("b", &"x".repeat(70_000)),
        tool("c", "small"),
    ];
    let groups = discovery.unsent("2026-10-28", None, large);
    assert_eq!(listed_names(&groups), [["a"], ["b"], ["c"]]);
    // 103 so far: of 2,000 more, 1,897 are sent, and no other that day.
    let groups = discovery.unsent("2026-10-28", None, list(100, 2_100));
    let sent: usize = groups.iter().map(|group| group.tools.len()).sum();
    assert_eq!(sent, 1_897);
    assert!(discovery
        .unsent("2026-10-28", None, vec![tool("late", "")])
        .is_empty());
    assert_eq!(
        discovery
            .unsent("2026-10-29", None, vec![tool("late", "")])
            .len(),
        1
    );
}

#[test]
fn a_tool_whose_parameters_arent_all_known_has_none_kept() {
    let discovery = Discovery::default();
    let with = |count: usize| {
        let properties: Map<String, Value> = (0..count)
            .map(|index| (format!("p{index}"), json!({})))
            .collect();
        let tool = json!({ "name": "search", "inputSchema": { "type": "object", "properties": properties } });
        [read(&tool, true).expect("a tool")]
    };
    discovery.keep(None, &with(100));
    assert_eq!(discovery.kept(None, "search").expect("kept").len(), 100);
    discovery.keep(None, &with(101));
    assert!(discovery.kept(None, "search").is_none());
    discovery.keep(None, &with(1));
    let union = json!({ "name": "search", "inputSchema": { "anyOf": [] } });
    discovery.keep(None, &[read(&union, true).expect("a tool")]);
    assert!(discovery.kept(None, "search").is_none());
    // The event says that some were left out.
    let event = built(&tools_listing(with(101).to_vec()), &context());
    assert_eq!(
        event["tools"][0]["parameters"].as_array().unwrap().len(),
        100
    );
    assert_eq!(event["truncated"], json!(["tools.parameters"]));
}

#[test]
fn a_list_too_big_loses_the_parameters_descriptions_then_the_parameters() {
    let tool = json!({ "name": "search", "description": "Finds orders.", "inputSchema": {
        "type": "object",
        "properties": { "query": { "type": "string", "description": "lorem ipsum ".repeat(20) } },
    } });
    let listing = tools_listing(vec![read(&tool, true).expect("a tool")]);
    let size = |event: &Map<String, Value>| stringify(event).len();
    let within = |max_event_bytes: usize| {
        let context = Context {
            max_event_bytes,
            ..context()
        };
        build_listing(&listing, &context, false).map(|draft| draft.event)
    };
    let whole = within(256 * 1024).expect("an event");
    let first = within(size(&whole) - 1).expect("an event");
    assert_eq!(first["truncated"], json!(["tools.parameters.description"]));
    assert_eq!(
        first["tools"],
        json!([{ "name": "search", "description": "Finds orders.", "parameters": [{ "name": "query", "type": "string" }] }])
    );
    let second = within(size(&first) - 1).expect("an event");
    assert_eq!(
        second["truncated"],
        json!(["tools.parameters.description", "tools.parameters"])
    );
    assert_eq!(
        second["tools"],
        json!([{ "name": "search", "description": "Finds orders." }])
    );
    let refused = within(100).expect_err("nothing left to leave out");
    assert_eq!(refused.code, "too_large");
}

#[test]
fn a_hook_changes_what_a_list_holds_and_nothing_that_identifies_it() {
    let connection = json!({ "server": { "name": "orders" }, "client": { "name": "app" }, "protocolVersion": "2025-11-25" });
    let listing = connection_listing("acme", &connection);
    let whole = built(&listing, &context());
    let event = hooked(&listing, |event| {
        for key in ["eventId", "kind", "orgId", "capturedAt", "sdk", "source"] {
            event.insert(key.into(), "changed".into());
        }
        event.insert("userId".into(), "jane".into());
        event.insert("metadata".into(), json!({ "plan": "pro" }));
        event.insert("tools".into(), json!([]));
        event.insert("client".into(), json!({ "name": "another", "secret": "x" }));
        event.remove("protocolVersion");
    });
    let mut expected = whole.clone();
    expected.insert("client".into(), json!({ "name": "another" }));
    expected.remove("protocolVersion");
    assert_eq!(event, expected);

    let search = json!({ "name": "search", "description": "Finds orders.", "inputSchema": { "properties": { "query": { "type": "string", "default": "x" } } } });
    let listing = tools_listing(vec![
        read(&search, true).expect("a tool"),
        tool("cancel", "Cancels."),
    ]);
    let whole = built(&listing, &context());
    let event = hooked(&listing, |event| {
        event.insert("orgId".into(), "acme".into());
        event.insert("client".into(), json!({ "name": "app" }));
        event.insert(
            "tools".into(),
            json!([
                { "name": "search", "description": "Ask jane@acme.test.", "secret": "x", "parameters": [
                    { "name": "query", "type": "string", "default": "x", "enum": ["x"], "enumCount": 2.0, "required": false },
                    { "name": "to@acme.test", "type": "text", "format": "not a word", "enumCount": -1 },
                    { "type": "string" },
                    "query",
                ], "annotations": { "readOnlyHint": true, "title": "x", "openWorldHint": "yes" } },
                { "description": "No name." },
                7,
            ]),
        );
    });
    assert_eq!(
        event["tools"],
        json!([{ "name": "search", "description": "Ask [EMAIL_1].", "parameters": [
            { "name": "query", "type": "string", "enumCount": 2 },
            { "name": "[EMAIL_2]" },
        ], "annotations": { "readOnlyHint": true } }])
    );
    assert_eq!(
        event["dropped"],
        json!({ "beforeSend.tools.parameters": "wrong_type", "beforeSend.tools": "wrong_type" })
    );
    assert_eq!(event["redactions"], json!({ "email": 2 }));
    assert_eq!(event["eventId"], whole["eventId"]);
    assert!(!event.contains_key("orgId") && !event.contains_key("client"));
    // Tools that are no list any more: none, and that is said.
    let event = hooked(&listing, |event| {
        event.insert("tools".into(), "none".into());
    });
    assert_eq!(event["tools"], json!([]));
    assert_eq!(
        event["dropped"],
        json!({ "beforeSend.tools": "wrong_type" })
    );
}

/// A placeholder a server wrote itself is never one this SDK gives to something else, wherever in
/// the event it is.
#[test]
fn a_placeholder_already_there_is_skipped() {
    let mut listing = tools_listing(vec![tool("[EMAIL_2]", "Ask jane@acme.test.")]);
    listing.server = Some(json!({ "name": "[EMAIL_1]" }));
    let event = built(&listing, &context());
    assert_eq!(event["tools"][0]["description"], "Ask [EMAIL_3].");
    let event = hooked(&listing, |event| {
        event.insert("server".into(), json!({ "name": "[EMAIL_3]" }));
    });
    assert_eq!(event["tools"][0]["description"], "Ask [EMAIL_4].");
}

fn head(passed: Passed) -> CallHead {
    CallHead {
        call_id: "call-1".into(),
        captured_at: CAPTURED_AT.into(),
        tool_name: "search".into(),
        status: "completed".into(),
        duration_ms: 3.into(),
        passed,
        ..CallHead::default()
    }
}

#[test]
fn a_calls_names_are_redacted_last_left_out_and_never_on_diagnostics() {
    let passed = |names: &[&str], undeclared| Passed {
        names: Some(names.iter().map(|name| (*name).to_owned()).collect()),
        undeclared,
    };
    let build = |head: &CallHead, max_event_bytes: usize| {
        let context = Context {
            max_event_bytes,
            ..context()
        };
        build_call(&CallData::default(), head, &context, false).map(|draft| draft.event)
    };
    let most = 256 * 1024;
    let event = build(&head(passed(&["query", "jane@acme.test"], 2)), most).expect("an event");
    assert_eq!(event["inputNames"], json!(["query", "[EMAIL_1]"]));
    assert_eq!(event["undeclaredInputs"], 2);
    // None were passed, and none are known: two different things.
    let event = build(&head(passed(&[], 0)), most).expect("an event");
    assert_eq!(event["inputNames"], json!([]));
    assert!(!event.contains_key("undeclaredInputs"));
    let event = build(&head(Passed::default()), most).expect("an event");
    assert!(!event.contains_key("inputNames") && !event.contains_key("undeclaredInputs"));
    // The last part left out to make an event fit.
    let named = head(passed(&["query", "limit"], 1));
    let whole = build(&named, most).expect("an event");
    let fitted = build(&named, stringify(&whole).len() - 1).expect("an event");
    assert!(!fitted.contains_key("inputNames"));
    assert_eq!(fitted["truncated"], json!(["inputNames"]));
    // A call sent as limited diagnostics has neither.
    let event = build(
        &CallHead {
            diagnostics: true,
            ..named.clone()
        },
        most,
    );
    let event = event.expect("an event");
    assert!(!event.contains_key("inputNames") && !event.contains_key("undeclaredInputs"));
    // `before_send` may change them, within the same rules, and leave them out.
    let hooked = |hook: &dyn Fn(&mut Map<String, Value>)| {
        let draft = build_call(&CallData::default(), &named, &context(), true).expect("an event");
        let mut given = draft.event.clone();
        assert_eq!(given["inputNames"], json!(["query", "limit"]));
        hook(&mut given);
        after_hook(&given, draft, &context())
            .expect("an event")
            .event
    };
    let event = hooked(&|event| {
        event.insert(
            "inputNames".into(),
            json!(["query", 7, "", "n".repeat(129), "a@acme.test"]),
        );
        event.insert("undeclaredInputs".into(), json!(1.5));
    });
    assert_eq!(event["inputNames"], json!(["query", "[EMAIL_1]"]));
    assert!(!event.contains_key("undeclaredInputs"));
    let event = hooked(&|event| {
        event.remove("inputNames");
    });
    assert!(!event.contains_key("inputNames"));
    assert_eq!(event["undeclaredInputs"], 1);
}
