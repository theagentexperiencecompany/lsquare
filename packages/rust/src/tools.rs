//! A list of tools, as a server gives it to agents: shaped and redacted like any text the app
//! wrote. A port of `packages/lsquare/src/tools.ts` and `parameters.ts`.

use serde_json::{Map, Value};

use crate::normalize::{count, id_value, shape_field, shape_text, Id, Notes};
use crate::redact::Redactor;
use crate::shape::{ShapeState, Shaped, LIMIT_DESCRIPTION, LIMIT_PARAMETER};

/// The most parameters kept of a tool, and names kept of a call.
pub(crate) const MAX_PARAMETERS: usize = 100;
/// A name's longest, in characters: a longer one isn't one an agent is meant to write.
pub(crate) const MAX_NAME: usize = 128;
/// A type's or a format's longest.
const MAX_WORD: usize = 64;
/// MCP's hints on what a tool does.
pub(crate) const HINTS: [&str; 4] = [
    "readOnlyHint",
    "destructiveHint",
    "idempotentHint",
    "openWorldHint",
];
/// JSON Schema's types.
const TYPES: [&str; 7] = [
    "string", "number", "integer", "boolean", "array", "object", "null",
];

/// A parameter's name the ingestion takes: not empty, without a NUL, and short, so all of an
/// event's fit it.
pub(crate) fn is_parameter_name(name: &str) -> bool {
    !name.is_empty()
        && name.len() <= 4 * MAX_NAME
        && !name.contains('\0')
        && name.chars().count() <= MAX_NAME
}

pub(crate) fn is_type_name(name: &str) -> bool {
    TYPES.contains(&name)
}

/// JSON Schema's type names, as an event joins them; `None` for anything else.
fn parameter_type(value: Option<&Value>) -> Option<&str> {
    value
        .and_then(Value::as_str)
        .filter(|text| text.len() <= MAX_WORD && text.split('|').all(is_type_name))
}

/// Such as `date-time`: a word, never a text a schema's author wrote.
fn format_name(value: Option<&Value>) -> Option<&str> {
    value.and_then(Value::as_str).filter(|text| {
        (1..=MAX_WORD).contains(&text.len())
            && text
                .bytes()
                .all(|byte| byte.is_ascii_alphanumeric() || matches!(byte, b'_' | b'-'))
    })
}

/// A listed tool, checked and shortened, not redacted yet.
#[derive(Debug, Clone)]
pub(crate) struct ShapedTool {
    name: String,
    title: Option<Shaped>,
    description: Option<Shaped>,
    parameters: Option<Vec<ShapedParameter>>,
    annotations: Option<Map<String, Value>>,
}

#[derive(Debug, Clone)]
struct ShapedParameter {
    name: String,
    /// Its other fields but its description, which aren't text: `type`, `items`, `required`,
    /// `format` and `enumCount`.
    outline: Map<String, Value>,
    description: Option<Shaped>,
}

/// The tools' own fields, as the wrapper read them or `before_send` gave them back, and nothing
/// else: a value a schema holds (a default, an example, what an enum accepts) has no field to be in.
pub(crate) fn shape_tools(
    value: Option<&Value>,
    state: &mut ShapeState,
    notes: &mut Notes,
) -> Vec<ShapedTool> {
    let Some(Value::Array(items)) = value else {
        notes.drop("tools", "wrong_type");
        return Vec::new();
    };
    let mut tools = Vec::with_capacity(items.len());
    for item in items {
        let Some(given) = item.as_object() else {
            notes.drop("tools", "wrong_type");
            continue;
        };
        let Id::Valid(name) = id_value(given.get("name")) else {
            notes.drop("tools", "missing_name");
            continue;
        };
        let title = optional(
            "tools.title",
            given.get("title"),
            LIMIT_PARAMETER,
            state,
            notes,
        );
        let description = optional(
            "tools.description",
            given.get("description"),
            LIMIT_DESCRIPTION,
            state,
            notes,
        );
        let parameters = match given.get("parameters") {
            Some(Value::Array(parameters)) => Some(shape_parameters(parameters, state, notes)),
            _ => None,
        };
        let annotations = given
            .get("annotations")
            .and_then(Value::as_object)
            .map(|given| hints(HINTS.map(|hint| given.get(hint).and_then(Value::as_bool))))
            .filter(|hints| !hints.is_empty());
        tools.push(ShapedTool {
            name,
            title,
            description,
            parameters,
            annotations,
        });
    }
    tools
}

/// The hints a tool gives, each in its place in [`HINTS`].
pub(crate) fn hints(given: [Option<bool>; 4]) -> Map<String, Value> {
    HINTS
        .into_iter()
        .zip(given)
        .filter_map(|(hint, given)| Some((hint.to_owned(), Value::Bool(given?))))
        .collect()
}

fn optional(
    path: &str,
    value: Option<&Value>,
    limit: usize,
    state: &mut ShapeState,
    notes: &mut Notes,
) -> Option<Shaped> {
    shape_field(state, notes, path, |state, notes| {
        shape_text(value, limit, state, notes, path)
    })
}

fn shape_parameters(
    given: &[Value],
    state: &mut ShapeState,
    notes: &mut Notes,
) -> Vec<ShapedParameter> {
    if given.len() > MAX_PARAMETERS {
        notes.truncate("tools.parameters");
    }
    let mut parameters = Vec::with_capacity(given.len().min(MAX_PARAMETERS));
    for item in given.iter().take(MAX_PARAMETERS) {
        let Some(given) = item.as_object() else {
            notes.drop("tools.parameters", "wrong_type");
            continue;
        };
        let Some(name) = given
            .get("name")
            .and_then(Value::as_str)
            .filter(|name| is_parameter_name(name))
        else {
            notes.drop("tools.parameters", "missing_name");
            continue;
        };
        let mut outline = Map::new();
        for key in ["type", "items"] {
            if let Some(names) = parameter_type(given.get(key)) {
                outline.insert(key.into(), names.into());
            }
        }
        if given.get("required") == Some(&Value::Bool(true)) {
            outline.insert("required".into(), true.into());
        }
        let description = optional(
            "tools.parameters.description",
            given.get("description"),
            LIMIT_PARAMETER,
            state,
            notes,
        );
        if let Some(format) = format_name(given.get("format")) {
            outline.insert("format".into(), format.into());
        }
        if let Some(values) = given.get("enumCount").and_then(count) {
            outline.insert("enumCount".into(), values.into());
        }
        parameters.push(ShapedParameter {
            name: name.to_owned(),
            outline,
            description,
        });
    }
    parameters
}

/// Records placeholders already in the tools' names and texts.
pub(crate) fn reserve_tools(tools: &[ShapedTool], redactor: &mut Redactor) {
    for tool in tools {
        redactor.reserve_text(&tool.name);
        for text in [&tool.title, &tool.description].into_iter().flatten() {
            redactor.reserve(text);
        }
        for parameter in tool.parameters.iter().flatten() {
            redactor.reserve_text(&parameter.name);
            if let Some(description) = &parameter.description {
                redactor.reserve(description);
            }
        }
    }
}

/// Shaped tools to an event's, their texts redacted, and the parameters' names with them: some
/// servers build those for each customer. A tool's own name isn't, as on its calls. `all`: no
/// hook is still to come, before which only cut texts are redacted.
pub(crate) fn finish_tools(tools: &[ShapedTool], redactor: &mut Redactor, all: bool) -> Value {
    tools
        .iter()
        .map(|tool| {
            let mut out = Map::new();
            out.insert("name".into(), tool.name.clone().into());
            for (key, text) in [("title", &tool.title), ("description", &tool.description)] {
                if let Some(text) = text {
                    out.insert(key.into(), redactor.finalize_text(text, all).into());
                }
            }
            if let Some(parameters) = &tool.parameters {
                let parameters = parameters
                    .iter()
                    .map(|parameter| {
                        let mut out = Map::new();
                        out.insert(
                            "name".into(),
                            finish_name(&parameter.name, redactor, all).into(),
                        );
                        out.extend(parameter.outline.clone());
                        if let Some(text) = &parameter.description {
                            out.insert(
                                "description".into(),
                                redactor.finalize_text(text, all).into(),
                            );
                        }
                        Value::Object(out)
                    })
                    .collect();
                out.insert("parameters".into(), parameters);
            }
            if let Some(annotations) = &tool.annotations {
                out.insert("annotations".into(), Value::Object(annotations.clone()));
            }
            Value::Object(out)
        })
        .collect()
}

/// A parameter's name, redacted once no hook is still to come.
pub(crate) fn finish_name(name: &str, redactor: &mut Redactor, all: bool) -> String {
    if all {
        redactor.text(name, false)
    } else {
        name.to_owned()
    }
}
