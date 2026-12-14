// Checks every behaviour-vector file under Protocol/ (Spec E, E1). No dependencies: `node Protocol/validate-vectors.mjs`.
//
// A vector file is any Protocol/<family>/**/*.json whose `kind` ends in ".vectors" and that has a `cases` array.
// Older fixtures that don't have that shape (for example mail-rules-v1/fixtures/rules-v1.json, kind
// "mail-rules-v1.vectors" but no `cases`) are grandfathered and skipped: GRANDFATHERED lists them, and any other
// ".vectors" file without `cases` fails (a typo'd `cases` key must not skip a whole file). A .json file that isn't
// valid JSON fails too.
//
// For each vector file it checks:
//   - the envelope: exactly kind ("<family>.vectors"), schemaVersion (1), description, source ("go" | "swift" |
//     "spec") and cases (non-empty);
//   - each case: exactly id (kebab-case, unique across the family's files), doc, input, expect and optional
//     pending: a non-empty string naming what both sides wait on (e.g. "A-5"), or {"go": "…", "swift": "…"} with
//     at least one side, each a non-empty string (only that side skips the case);
//   - no integer outside the int64 range anywhere in a case, and no exponent-form whole number of 2^53 or more (the Go
//     and Swift readers refuse one rather than round it);
//   - Protocol/<family>/vectors.schema.json exists for every new-style family, and checks every case's input against
//     `$defs.input` and expect against `$defs.expect`. `$defs["<file stem>.input"]` / `$defs["<file stem>.expect"]`
//     override them for one fixture file (stem of fixtures/payload-v1.json is "payload-v1"). A stem with no override
//     of its own uses its base's, the part before its first "-" (core-api-v1's calls-search.json uses "calls"); a
//     file with neither an override nor the family's default fails.
//   - scenarios, in a family whose schema defines both `$defs.scenarioInput` and `$defs.scenarioExpect` (node-client-v1):
//     a case whose input matches scenarioInput must have an expect that matches scenarioExpect (so a scenario can't
//     pass as a table case by leaving out `trace`), with exactly one `trace` entry per input step.
//
// The JSON Schema subset implemented here (anything else in a schema is an error, so nothing is silently unchecked):
//   type (string or array; "integer" is a whole number), enum, const, properties, required,
//   additionalProperties (boolean or schema), items (one schema), minItems, maxItems, minLength, maxLength
//   (Unicode code points), pattern (JavaScript RegExp, "u" flag), minimum, maximum, anyOf, oneOf, and $ref to
//   "#/$defs/<name>" in the same file. Annotations ($schema, $id, $comment, title, description, examples, default,
//   $defs) are ignored.
import { readdirSync, readFileSync, statSync, existsSync } from "node:fs";
import { basename, dirname, join, relative, sep } from "node:path";
import { fileURLToPath } from "node:url";

const root = dirname(fileURLToPath(import.meta.url));
// The pre-E1 fixtures whose kind ends in ".vectors" but that keep their own shape (no `cases`), relative to Protocol/.
const GRANDFATHERED = new Set(["mail-rules-v1/fixtures/rules-v1.json"]);
const INT64_MIN = -(2n ** 63n);
const INT64_MAX = 2n ** 63n - 1n;
const ENVELOPE_KEYS = ["kind", "schemaVersion", "description", "source", "cases"];
const CASE_KEYS = new Set(["id", "doc", "input", "expect", "pending"]);
const SOURCES = new Set(["go", "swift", "spec"]);
const KEBAB = /^[a-z0-9]+(?:-[a-z0-9]+)*$/;
const ANNOTATIONS = new Set(["$schema", "$id", "$comment", "title", "description", "examples", "default", "$defs"]);
const KEYWORDS = new Set([
  "type", "enum", "const", "properties", "required", "additionalProperties", "items", "minItems", "maxItems",
  "minLength", "maxLength", "pattern", "minimum", "maximum", "anyOf", "oneOf", "$ref",
]);

const jsonType = value => {
  if (value === null) return "null";
  if (Array.isArray(value)) return "array";
  return typeof value; // "object", "string", "number", "boolean"
};
const hasType = (value, type) => {
  const actual = jsonType(value);
  if (type === "integer") return actual === "number" && Number.isInteger(value);
  return actual === type;
};
const deepEqual = (a, b) => {
  if (a === b) return true;
  if (jsonType(a) !== jsonType(b)) return false;
  if (Array.isArray(a)) return a.length === b.length && a.every((item, index) => deepEqual(item, b[index]));
  if (jsonType(a) === "object") {
    const keys = Object.keys(a);
    return keys.length === Object.keys(b).length && keys.every(key => Object.hasOwn(b, key) && deepEqual(a[key], b[key]));
  }
  return false;
};

// Returns a list of "path: problem" strings; empty means valid.
export function validate(schema, value, document = schema, path = "$") {
  if (schema === true) return [];
  if (schema === false) return [`${path}: no value is allowed here`];
  if (jsonType(schema) !== "object") return [`${path}: schema is not an object`];
  const errors = [];
  for (const key of Object.keys(schema)) {
    if (!KEYWORDS.has(key) && !ANNOTATIONS.has(key)) errors.push(`${path}: schema keyword "${key}" is not supported by validate-vectors.mjs`);
  }
  if (errors.length) return errors;
  if ("$ref" in schema) {
    const match = /^#\/\$defs\/([^/]+)$/.exec(schema.$ref);
    const target = match && document.$defs?.[match[1]];
    if (target === undefined) return [`${path}: unresolvable $ref ${schema.$ref}`];
    errors.push(...validate(target, value, document, path));
  }
  if ("type" in schema) {
    const types = Array.isArray(schema.type) ? schema.type : [schema.type];
    if (!types.some(type => hasType(value, type))) return [...errors, `${path}: is ${jsonType(value)}, want ${types.join(" or ")}`];
  }
  if ("const" in schema && !deepEqual(schema.const, value)) errors.push(`${path}: must be ${JSON.stringify(schema.const)}`);
  if ("enum" in schema && !schema.enum.some(item => deepEqual(item, value))) errors.push(`${path}: ${JSON.stringify(value)} is not one of ${JSON.stringify(schema.enum)}`);
  if (typeof value === "string") {
    const length = [...value].length;
    if ("minLength" in schema && length < schema.minLength) errors.push(`${path}: shorter than ${schema.minLength}`);
    if ("maxLength" in schema && length > schema.maxLength) errors.push(`${path}: longer than ${schema.maxLength}`);
    if ("pattern" in schema && !new RegExp(schema.pattern, "u").test(value)) errors.push(`${path}: does not match ${schema.pattern}`);
  }
  if (typeof value === "number") {
    if ("minimum" in schema && value < schema.minimum) errors.push(`${path}: below ${schema.minimum}`);
    if ("maximum" in schema && value > schema.maximum) errors.push(`${path}: above ${schema.maximum}`);
  }
  if (Array.isArray(value)) {
    if ("minItems" in schema && value.length < schema.minItems) errors.push(`${path}: fewer than ${schema.minItems} items`);
    if ("maxItems" in schema && value.length > schema.maxItems) errors.push(`${path}: more than ${schema.maxItems} items`);
    if ("items" in schema) value.forEach((item, index) => errors.push(...validate(schema.items, item, document, `${path}[${index}]`)));
  }
  if (jsonType(value) === "object") {
    for (const key of schema.required ?? []) if (!Object.hasOwn(value, key)) errors.push(`${path}: missing required "${key}"`);
    const properties = schema.properties ?? {};
    for (const [key, item] of Object.entries(value)) {
      if (Object.hasOwn(properties, key)) errors.push(...validate(properties[key], item, document, `${path}.${key}`));
      else if ("additionalProperties" in schema) errors.push(...validate(schema.additionalProperties, item, document, `${path}.${key}`).map(error => schema.additionalProperties === false ? `${path}: unexpected "${key}"` : error));
    }
  }
  if ("anyOf" in schema && !schema.anyOf.some(option => validate(option, value, document, path).length === 0)) errors.push(`${path}: matches none of anyOf`);
  if ("oneOf" in schema) {
    const matches = schema.oneOf.filter(option => validate(option, value, document, path).length === 0).length;
    if (matches !== 1) errors.push(`${path}: matches ${matches} of oneOf, want exactly 1`);
  }
  return errors;
}

// The validator checks itself first, so a broken subset can't pass every fixture by accident.
function selfCheck() {
  const document = { $defs: { n: { type: "integer", minimum: 0 } } };
  const schema = {
    type: "object", additionalProperties: false, required: ["a"],
    properties: { a: { $ref: "#/$defs/n" }, b: { enum: ["x", "y"] }, c: { type: "array", items: { type: "string", pattern: "^[a-z]+$" }, maxItems: 2 }, d: { const: true }, e: { oneOf: [{ type: "string" }, { type: "null" }] } },
  };
  const probes = [
    [{ a: 1 }, true], [{ a: 1, b: "x", c: ["ok"], d: true, e: null }, true],
    [{}, false], [{ a: 1.5 }, false], [{ a: -1 }, false], [{ a: true }, false], [{ a: 1, z: 1 }, false],
    [{ a: 1, b: "q" }, false], [{ a: 1, c: ["A"] }, false], [{ a: 1, c: ["a", "b", "c"] }, false],
    [{ a: 1, d: false }, false], [{ a: 1, e: 3 }, false], ["nope", false],
  ];
  for (const [value, valid] of probes) {
    const errors = validate(schema, value, { ...document, ...schema, $defs: document.$defs });
    if ((errors.length === 0) !== valid) throw new Error(`validate-vectors.mjs self-check: ${JSON.stringify(value)} valid=${errors.length === 0}, want ${valid}`);
  }
  if (validate({ format: "date" }, "x").length === 0) throw new Error("validate-vectors.mjs self-check: an unsupported keyword was accepted");
  for (const [value, valid] of [["A-5", true], [{ go: "A-5" }, true], [{ go: "A-5", swift: "A-6" }, true], ["", false], [" ", false],
    [null, false], [{}, false], [{ go: "" }, false], [{ kotlin: "A-5" }, false], [5, false]]) {
    if ((pendingProblem(value) === "") !== valid) throw new Error(`validate-vectors.mjs self-check: pending ${JSON.stringify(value)} valid=${!valid}, want ${valid}`);
  }
  const scenarioSchema = {
    $defs: {
      scenarioInput: { type: "object", required: ["kind", "setup", "steps"], properties: { steps: { type: "array" } } },
      scenarioExpect: { type: "object", required: ["trace"], properties: { trace: { type: "array" } } },
    },
  };
  const scenario = { kind: "scenario", setup: {}, steps: [{ op: "a" }, { op: "b" }] };
  for (const [item, valid] of [
    [{ input: scenario, expect: { trace: [{}, {}] } }, true], [{ input: scenario, expect: { trace: [{}] } }, false],
    [{ input: scenario, expect: { result: 1 } }, false], [{ input: { kind: "table" }, expect: { result: 1 } }, true],
  ]) {
    if ((scenarioProblems(scenarioSchema, item).length === 0) !== valid) throw new Error(`validate-vectors.mjs self-check: scenario ${JSON.stringify(item)} valid=${!valid}, want ${valid}`);
  }
  const numbers = parseKeepingNumbers('{"a":{"b":[9223372036854775807,-9223372036854775808,1.5]},"c":[{"d":9223372036854775808}],"e":-9223372036854775809}');
  const big = [...bigIntegers({ numbers }, "numbers")];
  if (big.join(" ") !== "9223372036854775808 -9223372036854775809") throw new Error(`validate-vectors.mjs self-check: int64 range found ${big}`);
}

function jsonFiles(directory) {
  const found = [];
  for (const entry of readdirSync(directory).sort()) {
    if (entry === "node_modules" || entry.startsWith(".")) continue;
    const path = join(directory, entry);
    if (statSync(path).isDirectory()) found.push(...jsonFiles(path));
    else if (entry.endsWith(".json") && entry !== "vectors.schema.json") found.push(path);
  }
  return found;
}

function checkFile(path, family, document, schema, familyIDs) {
  const problems = [];
  const keys = Object.keys(document);
  const missing = ENVELOPE_KEYS.filter(key => !keys.includes(key));
  const extra = keys.filter(key => !ENVELOPE_KEYS.includes(key));
  if (missing.length) problems.push(`envelope is missing ${missing.join(", ")}`);
  if (extra.length) problems.push(`envelope has unexpected ${extra.join(", ")}`);
  if (document.kind !== `${family}.vectors`) problems.push(`kind is "${document.kind}", want "${family}.vectors"`);
  if (document.schemaVersion !== 1) problems.push(`schemaVersion is ${JSON.stringify(document.schemaVersion)}, want 1`);
  if (typeof document.description !== "string" || document.description.trim() === "") problems.push("description is empty");
  if (!SOURCES.has(document.source)) problems.push(`source is ${JSON.stringify(document.source)}, want go, swift or spec`);
  if (document.cases.length === 0) problems.push("cases is empty");
  const stem = basename(path, ".json");
  const base = stem.split("-")[0];
  const inputSchema = schema?.$defs?.[`${stem}.input`] ?? schema?.$defs?.[`${base}.input`] ?? schema?.$defs?.input;
  const expectSchema = schema?.$defs?.[`${stem}.expect`] ?? schema?.$defs?.[`${base}.expect`] ?? schema?.$defs?.expect;
  if (schema === undefined) problems.push(`${family}/vectors.schema.json is missing: every new-style family needs one`);
  else {
    if (inputSchema === undefined) problems.push(`vectors.schema.json has neither $defs["${stem}.input"] nor $defs.input`);
    if (expectSchema === undefined) problems.push(`vectors.schema.json has neither $defs["${stem}.expect"] nor $defs.expect`);
  }
  let pending = 0;
  document.cases.forEach((item, index) => {
    const label = `cases[${index}]${typeof item?.id === "string" ? ` (${item.id})` : ""}`;
    if (jsonType(item) !== "object") { problems.push(`${label}: not an object`); return; }
    for (const key of ["id", "doc", "input", "expect"]) if (!Object.hasOwn(item, key)) problems.push(`${label}: missing ${key}`);
    for (const key of Object.keys(item)) if (!CASE_KEYS.has(key)) problems.push(`${label}: unexpected ${key}`);
    if (typeof item.id !== "string" || !KEBAB.test(item.id)) problems.push(`${label}: id must be kebab-case`);
    else if (familyIDs.has(item.id)) problems.push(`${label}: id is already used in ${familyIDs.get(item.id)}`);
    else familyIDs.set(item.id, relative(root, path));
    if (typeof item.doc !== "string" || item.doc.trim() === "") problems.push(`${label}: doc is empty`);
    if ("pending" in item) {
      const problem = pendingProblem(item.pending);
      if (problem) problems.push(`${label}: ${problem}`);
      else pending += 1;
    }
    for (const part of ["input", "expect"]) {
      for (const literal of bigIntegers(item, part)) problems.push(`${label}: ${part} has integer ${literal}, outside the int64 range`);
    }
    if (inputSchema !== undefined && "input" in item) problems.push(...validate(inputSchema, item.input, schema, "input").map(error => `${label}: ${error}`));
    if (expectSchema !== undefined && "expect" in item) problems.push(...validate(expectSchema, item.expect, schema, "expect").map(error => `${label}: ${error}`));
    problems.push(...scenarioProblems(schema, item).map(error => `${label}: ${error}`));
  });
  return { problems, pending };
}

// A scenario's expect must be a scenario expect with one trace entry per step (when the schema defines both shapes).
function scenarioProblems(schema, item) {
  const scenarioInput = schema?.$defs?.scenarioInput;
  const scenarioExpect = schema?.$defs?.scenarioExpect;
  if (scenarioInput === undefined || scenarioExpect === undefined) return [];
  if (validate(scenarioInput, item.input, schema, "input").length !== 0) return [];
  const errors = validate(scenarioExpect, item.expect, schema, "expect");
  if (errors.length) return [`a scenario's expect must be a scenario expect: ${errors.join("; ")}`];
  const steps = item.input.steps.length;
  const trace = item.expect.trace.length;
  return trace === steps ? [] : [`expect.trace has ${trace} entries for ${steps} steps (want one per step)`];
}

// A string (pending on both sides) or {"go"?, "swift"?} with at least one side; returns the problem, or "".
function pendingProblem(value) {
  if (typeof value === "string") return value.trim() === "" ? "pending is empty" : "";
  if (jsonType(value) !== "object") return `pending must be a non-empty string or an object of go/swift reasons, got ${JSON.stringify(value)}`;
  const sides = Object.keys(value);
  const unknown = sides.filter(side => side !== "go" && side !== "swift");
  if (unknown.length) return `pending has unknown side(s) ${unknown.join(", ")} (want go, swift)`;
  if (sides.length === 0) return "pending names no side";
  const empty = sides.filter(side => typeof value[side] !== "string" || value[side].trim() === "");
  return empty.length ? `pending.${empty.join(", pending.")} must be a non-empty string` : "";
}

// JSON.parse rounds big integers, so the parse keeps each number's source text beside its holder object or array.
const numberSources = new WeakMap();
function parseKeepingNumbers(text) {
  return JSON.parse(text, function (key, value, context) {
    if (typeof value === "number" && context?.source !== undefined) {
      if (!numberSources.has(this)) numberSources.set(this, {});
      numberSources.get(this)[key] = context.source;
    }
    return value;
  });
}
// Yields every integer literal under holder[key] that is outside the int64 range.
function* bigIntegers(holder, key) {
  const value = holder[key];
  const literal = numberSources.get(holder)?.[key];
  if (typeof value === "number" && literal !== undefined && /^-?\d+$/.test(literal)) {
    const big = BigInt(literal);
    if (big < INT64_MIN || big > INT64_MAX) yield literal;
  } else if (typeof value === "number" && Number.isInteger(value) && Math.abs(value) >= 2 ** 53) {
    yield literal ?? String(value);
  } else if (jsonType(value) === "object" || Array.isArray(value)) {
    for (const child of Object.keys(value)) yield* bigIntegers(value, child);
  }
}

selfCheck();
let failed = false;
let files = 0;
let cases = 0;
let pending = 0;
let grandfathered = 0;
const familyIDs = new Map();
for (const path of jsonFiles(root)) {
  const name = relative(root, path);
  let document;
  try { document = parseKeepingNumbers(readFileSync(path, "utf8")); } catch (error) {
    console.error(`FAIL ${name}: not valid JSON: ${error.message}`); failed = true; continue;
  }
  if (typeof document?.kind !== "string" || !document.kind.endsWith(".vectors")) continue;
  if (!Array.isArray(document.cases)) {
    if (GRANDFATHERED.has(name.split(sep).join("/"))) { grandfathered += 1; continue; }
    console.error(`FAIL ${name}: kind ${JSON.stringify(document.kind)} but no cases array (a misspelled cases key?); a pre-E1 fixture goes in GRANDFATHERED`);
    failed = true; continue;
  }
  const family = name.split(sep)[0];
  const schemaPath = join(root, family, "vectors.schema.json");
  let schema;
  if (existsSync(schemaPath)) {
    try { schema = JSON.parse(readFileSync(schemaPath, "utf8")); } catch (error) {
      console.error(`FAIL ${family}/vectors.schema.json: ${error.message}`); failed = true; continue;
    }
  }
  if (!familyIDs.has(family)) familyIDs.set(family, new Map());
  const result = checkFile(path, family, document, schema, familyIDs.get(family));
  files += 1; cases += document.cases.length; pending += result.pending;
  if (result.problems.length) {
    failed = true;
    console.error(`FAIL ${name}`);
    for (const problem of result.problems) console.error(`  ${problem}`);
  } else {
    console.log(`ok   ${name}: ${document.cases.length} cases${result.pending ? ` (${result.pending} pending)` : ""}`);
  }
}
for (const name of GRANDFATHERED) {
  if (!existsSync(join(root, name))) { console.error(`FAIL GRANDFATHERED lists ${name}, which doesn't exist: take it out`); failed = true; }
}
console.log(`${files} vector file(s), ${cases} case(s), ${pending} pending; ${grandfathered} grandfathered .vectors fixture(s) without cases skipped`);
if (failed) process.exit(1);
