// Deterministic locale gate: every Paraglide locale catalog carries
// exactly the English keys with identical interpolation tokens, every literal
// key the app source passes to a translation helper exists in the English
// catalog, every Windows client base .resx has compiled catalogs for all
// required non-English locales with matching names and {n} tokens, and no
// stranded .resx.pending files remain under the Windows client directory.
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { verifyCompiledCatalog } from "./compile-paraglide.mjs";

const appRoot = path.resolve(import.meta.dirname, "..");
export const REQUIRED_LOCALES = ["en", "de", "es", "zh-Hans", "hi", "ar", "fr"];
const REQUIRED_NON_ENGLISH_LOCALES = REQUIRED_LOCALES.filter(
  (locale) => locale !== "en",
);

const tokens = (value) => (value.match(/\{[^{}]*\}/g) ?? []).sort().join("|");

const XML_NAME_RE = /^[A-Za-z_:][\w:.-]*$/;
const XML_DECL_RE =
  /^xml[ \t\r\n]+version[ \t\r\n]*=[ \t\r\n]*(?:"1\.0"|'1\.0')(?:[ \t\r\n]+encoding[ \t\r\n]*=[ \t\r\n]*(?:"[A-Za-z][A-Za-z0-9._-]*"|'[A-Za-z][A-Za-z0-9._-]*'))?(?:[ \t\r\n]+standalone[ \t\r\n]*=[ \t\r\n]*(?:"(?:yes|no)"|'(?:yes|no)'))?[ \t\r\n]*$/;
const BASE_RESX_NAME_RE = /^[A-Za-z][A-Za-z0-9_]*$/;
const DOTNET_COMPOSITE_FORMAT_LIMIT = 1_000_000;
const DOTNET_COMPOSITE_ALIGNMENT_LIMIT = 10_000_000;
const NAMED_XML_ENTITIES = {
  amp: "&",
  lt: "<",
  gt: ">",
  quot: '"',
  apos: "'",
};

function isLegalXmlCodePoint(cp) {
  return (
    cp === 0x9 ||
    cp === 0xa ||
    cp === 0xd ||
    (cp >= 0x20 && cp <= 0xd7ff) ||
    (cp >= 0xe000 && cp <= 0xfffd) ||
    (cp >= 0x10000 && cp <= 0x10ffff)
  );
}

function decodeXmlText(raw, { isAttribute = false } = {}) {
  if (isAttribute && raw.includes("<")) {
    throw new Error("unescaped '<' in attribute value");
  }
  if (!isAttribute && raw.includes("]]>")) {
    throw new Error("unexpected ']]>' in character data");
  }
  let out = "";
  let i = 0;
  while (i < raw.length) {
    const ch = raw[i];
    if (ch !== "&") {
      out += ch;
      i++;
      continue;
    }
    const semi = raw.indexOf(";", i + 1);
    if (semi === -1) {
      throw new Error("unescaped '&'");
    }
    const entity = raw.slice(i + 1, semi);
    if (Object.hasOwn(NAMED_XML_ENTITIES, entity)) {
      out += NAMED_XML_ENTITIES[entity];
    } else if (/^#[0-9]+$/.test(entity)) {
      const cp = Number.parseInt(entity.slice(1), 10);
      if (!isLegalXmlCodePoint(cp)) {
        throw new Error(`illegal numeric XML character reference &${entity};`);
      }
      out += String.fromCodePoint(cp);
    } else if (/^#x[0-9A-Fa-f]+$/.test(entity)) {
      const cp = Number.parseInt(entity.slice(2), 16);
      if (!isLegalXmlCodePoint(cp)) {
        throw new Error(`illegal hex XML character reference &${entity};`);
      }
      out += String.fromCodePoint(cp);
    } else {
      throw new Error(`unescaped '&' or unknown XML entity &${entity};`);
    }
    i = semi + 1;
  }
  return out;
}

export function parseResxXml(rawContent) {
  const content = rawContent.startsWith("\uFEFF")
    ? rawContent.slice(1)
    : rawContent;
  for (const ch of content) {
    const cp = ch.codePointAt(0);
    if (!isLegalXmlCodePoint(cp)) {
      throw new Error(
        `illegal XML 1.0 character U+${cp.toString(16).toUpperCase().padStart(4, "0")}`,
      );
    }
  }
  const entries = new Map();
  const duplicates = [];
  const stack = [];
  let rootSeen = false;
  let pos = 0;

  const isWs = (ch) => ch === " " || ch === "\t" || ch === "\r" || ch === "\n";
  const skipWs = () => {
    while (pos < content.length && isWs(content[pos])) pos++;
  };

  const finishElement = (node) => {
    if (
      stack.length === 2 &&
      stack[0].name === "root" &&
      stack[1].name === "data" &&
      node.name === "value"
    ) {
      const dataNode = stack[1];
      if (dataNode.hasValue) {
        throw new Error(
          `duplicate <value> element in <data name="${dataNode.attrs.get("name") ?? ""}">`,
        );
      }
      dataNode.hasValue = true;
      dataNode.valueText = node.text;
    } else if (
      stack.length === 1 &&
      stack[0].name === "root" &&
      node.name === "data"
    ) {
      const name = node.attrs.get("name");
      if (!name || name.trim() === "") {
        throw new Error("<data> element is missing a non-empty name attribute");
      }
      if (!node.hasValue) {
        throw new Error(`<data name="${name}"> is missing a <value> element`);
      }
      if (entries.has(name)) {
        duplicates.push(name);
      }
      entries.set(name, node.valueText);
    }
  };

  while (pos < content.length) {
    const nextLt = content.indexOf("<", pos);
    if (nextLt === -1) {
      const tail = decodeXmlText(content.slice(pos));
      if (stack.length === 0) {
        if (tail.trim() !== "") {
          throw new Error("unexpected character data outside root element");
        }
      } else {
        stack[stack.length - 1].text += tail;
      }
      break;
    }

    if (nextLt > pos) {
      const text = decodeXmlText(content.slice(pos, nextLt));
      if (stack.length === 0) {
        if (text.trim() !== "") {
          throw new Error("unexpected character data outside root element");
        }
      } else {
        stack[stack.length - 1].text += text;
      }
      pos = nextLt;
    }

    if (content.startsWith("<!--", pos)) {
      const end = content.indexOf("-->", pos + 4);
      if (end === -1) {
        throw new Error("unclosed XML comment");
      }
      const body = content.slice(pos + 4, end);
      if (body.includes("--") || body.endsWith("-")) {
        throw new Error("illegal '--' inside XML comment");
      }
      pos = end + 3;
      continue;
    }

    if (content.startsWith("<![CDATA[", pos)) {
      if (stack.length === 0) {
        throw new Error("CDATA section outside root element");
      }
      const end = content.indexOf("]]>", pos + 9);
      if (end === -1) {
        throw new Error("unclosed CDATA section");
      }
      stack[stack.length - 1].text += content.slice(pos + 9, end);
      pos = end + 3;
      continue;
    }

    if (content.startsWith("<?", pos)) {
      const end = content.indexOf("?>", pos + 2);
      if (end === -1) {
        throw new Error("unclosed processing instruction");
      }
      const piBody = content.slice(pos + 2, end);
      let targetEnd = 0;
      while (targetEnd < piBody.length && !isWs(piBody[targetEnd])) targetEnd++;
      const piTarget = piBody.slice(0, targetEnd);
      if (!XML_NAME_RE.test(piTarget)) {
        throw new Error(`invalid processing instruction target <?${piTarget}`);
      }
      if (piTarget.toLowerCase() === "xml") {
        if (pos !== 0) {
          throw new Error("XML declaration must appear at start of document");
        }
        if (!XML_DECL_RE.test(piBody)) {
          throw new Error("invalid XML declaration");
        }
      }
      pos = end + 2;
      continue;
    }

    if (content.startsWith("<!", pos)) {
      throw new Error("unsupported XML declaration or DOCTYPE");
    }

    if (content.startsWith("</", pos)) {
      pos += 2;
      const start = pos;
      while (
        pos < content.length &&
        !isWs(content[pos]) &&
        content[pos] !== ">"
      )
        pos++;
      const tagName = content.slice(start, pos);
      if (!XML_NAME_RE.test(tagName)) {
        throw new Error(`malformed closing tag </${tagName}>`);
      }
      skipWs();
      if (content[pos] !== ">") {
        throw new Error(`expected '>' in closing tag </${tagName}>`);
      }
      pos++;
      if (stack.length === 0) {
        throw new Error(`unexpected closing tag </${tagName}>`);
      }
      const popped = stack.pop();
      if (popped.name !== tagName) {
        throw new Error(
          `mismatched closing tag </${tagName}> for <${popped.name}>`,
        );
      }
      finishElement(popped);
      continue;
    }

    // Opening or self-closing tag
    pos++;
    const nameStart = pos;
    while (
      pos < content.length &&
      !isWs(content[pos]) &&
      content[pos] !== ">" &&
      content[pos] !== "/"
    ) {
      pos++;
    }
    const tagName = content.slice(nameStart, pos);
    if (!XML_NAME_RE.test(tagName)) {
      throw new Error(`malformed opening tag <${tagName}>`);
    }

    const attrs = new Map();
    let selfClosing = false;
    while (pos < content.length) {
      const beforeWs = pos;
      skipWs();
      if (pos >= content.length) {
        throw new Error(`unclosed tag <${tagName}>`);
      }
      if (content[pos] === ">") {
        pos++;
        break;
      }
      if (content.startsWith("/>", pos)) {
        selfClosing = true;
        pos += 2;
        break;
      }
      if (pos === beforeWs) {
        throw new Error(`missing whitespace before attribute in <${tagName}>`);
      }
      const attrStart = pos;
      while (
        pos < content.length &&
        !isWs(content[pos]) &&
        content[pos] !== "=" &&
        content[pos] !== ">" &&
        content[pos] !== "/"
      ) {
        pos++;
      }
      const attrName = content.slice(attrStart, pos);
      if (!XML_NAME_RE.test(attrName)) {
        throw new Error(`malformed attribute name in <${tagName}>`);
      }
      skipWs();
      if (content[pos] !== "=") {
        throw new Error(`expected '=' after attribute ${attrName}`);
      }
      pos++;
      skipWs();
      const quote = content[pos];
      if (quote !== '"' && quote !== "'") {
        throw new Error(`attribute ${attrName} value must be quoted`);
      }
      pos++;
      const valStart = pos;
      const valEnd = content.indexOf(quote, valStart);
      if (valEnd === -1) {
        throw new Error(`unclosed attribute value for ${attrName}`);
      }
      const attrVal = decodeXmlText(content.slice(valStart, valEnd), {
        isAttribute: true,
      });
      pos = valEnd + 1;
      if (attrs.has(attrName)) {
        throw new Error(`duplicate attribute ${attrName} on <${tagName}>`);
      }
      attrs.set(attrName, attrVal);
    }

    if (stack.length === 0) {
      if (rootSeen) {
        throw new Error(`multiple root elements (unexpected <${tagName}>)`);
      }
      if (tagName !== "root") {
        throw new Error(`expected <root> element, got <${tagName}>`);
      }
      rootSeen = true;
    }

    const node = {
      name: tagName,
      attrs,
      text: "",
      hasValue: false,
      valueText: "",
    };
    if (selfClosing) {
      finishElement(node);
    } else {
      stack.push(node);
    }
  }

  if (!rootSeen) {
    throw new Error("missing <root> element");
  }
  if (stack.length > 0) {
    throw new Error(`unclosed element <${stack[stack.length - 1].name}>`);
  }

  return { entries, duplicates };
}

export function parseDotNetCompositeFormat(value) {
  const placeholders = [];
  let i = 0;
  while (i < value.length) {
    const ch = value[i];
    if (ch === "{") {
      if (value[i + 1] === "{") {
        i += 2;
        continue;
      }
      i++;
      const indexStart = i;
      while (i < value.length && value[i] >= "0" && value[i] <= "9") i++;
      if (i === indexStart) {
        return { valid: false, error: "invalid or missing placeholder index" };
      }
      const index = Number.parseInt(value.slice(indexStart, i), 10);
      if (
        !Number.isSafeInteger(index) ||
        index < 0 ||
        index >= DOTNET_COMPOSITE_FORMAT_LIMIT
      ) {
        return { valid: false, error: "placeholder index out of range" };
      }
      while (i < value.length && value[i] === " ") i++;
      if (value[i] === ",") {
        i++;
        while (i < value.length && value[i] === " ") i++;
        if (value[i] === "-") i++;
        const alignStart = i;
        while (i < value.length && value[i] >= "0" && value[i] <= "9") i++;
        if (i === alignStart) {
          return { valid: false, error: "invalid alignment specifier" };
        }
        const alignmentMagnitude = Number.parseInt(
          value.slice(alignStart, i),
          10,
        );
        if (
          !Number.isSafeInteger(alignmentMagnitude) ||
          alignmentMagnitude >= DOTNET_COMPOSITE_ALIGNMENT_LIMIT
        ) {
          return { valid: false, error: "alignment width out of range" };
        }
        while (i < value.length && value[i] === " ") i++;
      }
      let formatSpec = "";
      if (value[i] === ":") {
        i++;
        const fmtStart = i;
        while (i < value.length && value[i] !== "}" && value[i] !== "{") i++;
        if (i >= value.length || value[i] !== "}") {
          return { valid: false, error: "unclosed or malformed format item" };
        }
        formatSpec = value.slice(fmtStart, i);
      }
      if (value[i] !== "}") {
        return { valid: false, error: "unclosed '{' placeholder" };
      }
      placeholders.push(formatSpec ? `{${index}:${formatSpec}}` : `{${index}}`);
      i++;
      continue;
    }
    if (ch === "}") {
      if (value[i + 1] === "}") {
        i += 2;
        continue;
      }
      return { valid: false, error: "unescaped '}'" };
    }
    i++;
  }
  return { valid: true, tokens: placeholders.sort().join("|") };
}

function* walkFiles(dir) {
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const file = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      if (entry.name !== "bin" && entry.name !== "obj") {
        yield* walkFiles(file);
      }
    } else {
      yield file;
    }
  }
}

function readResx(filePath, label, failures) {
  const content = fs.readFileSync(filePath, "utf8");
  try {
    const { entries, duplicates } = parseResxXml(content);
    for (const name of duplicates) {
      failures.push(`resx ${label}: duplicate ${name}`);
    }
    return entries;
  } catch (error) {
    failures.push(
      `resx ${label}: invalid XML (${error instanceof Error ? error.message : String(error)})`,
    );
    return null;
  }
}

export function checkWindowsResxCatalogs({
  windowsRoot = path.resolve(import.meta.dirname, "../../clients/windows"),
  clientDir = path.resolve(
    import.meta.dirname,
    "../../clients/windows/Kombify.Homelab.Client",
  ),
  requiredLocales = REQUIRED_NON_ENGLISH_LOCALES,
} = {}) {
  const failures = [];
  const report = [];

  for (const file of walkFiles(windowsRoot)) {
    if (file.endsWith(".resx.pending")) {
      const relative = path.relative(windowsRoot, file).replaceAll("\\", "/");
      failures.push(`resx pending: stranded uncompiled catalog ${relative}`);
    }
  }

  const clientEntries = fs.readdirSync(clientDir).sort();
  const resxFiles = clientEntries.filter((f) => f.endsWith(".resx"));
  const baseFiles = [];
  const cultureFiles = [];
  for (const file of resxFiles) {
    const stem = file.slice(0, -".resx".length);
    if (!stem.includes(".")) {
      if (BASE_RESX_NAME_RE.test(stem)) {
        baseFiles.push(file);
      } else {
        failures.push(`resx invalid filename: ${file}`);
      }
    } else {
      cultureFiles.push(file);
    }
  }

  const baseNames = new Set(baseFiles.map((f) => f.slice(0, -".resx".length)));
  const variantsByBase = new Map(
    [...baseNames].map((base) => [base, new Set()]),
  );
  for (const file of cultureFiles) {
    const stem = file.slice(0, -".resx".length);
    const dot = stem.indexOf(".");
    const base = stem.slice(0, dot);
    const culture = stem.slice(dot + 1);
    if (!BASE_RESX_NAME_RE.test(base) || culture.length === 0) {
      failures.push(`resx invalid filename: ${file}`);
      continue;
    }
    if (!baseNames.has(base)) {
      failures.push(
        `resx orphan: ${file} has no neutral base catalog ${base}.resx`,
      );
      continue;
    }
    variantsByBase.get(base).add(culture);
  }

  if (baseFiles.length === 0) {
    failures.push(`resx: no base .resx catalogs found in ${clientDir}`);
    return { failures, report };
  }

  for (const file of baseFiles) {
    const base = file.slice(0, -".resx".length);
    const neutral = readResx(
      path.join(clientDir, file),
      `${base}.en`,
      failures,
    );
    if (!neutral) {
      continue;
    }
    report.push(`resx ${base} en: ${neutral.size} names`);
    if (neutral.size === 0) {
      failures.push(`resx ${base}.en: catalog has no entries`);
    }
    const neutralFormats = new Map();
    for (const [name, value] of neutral) {
      if (value.trim() === "") {
        failures.push(`resx ${base}.en: empty ${name}`);
      }
      const parsedFormat = parseDotNetCompositeFormat(value);
      if (!parsedFormat.valid) {
        failures.push(
          `resx ${base}.en: invalid .NET format in ${name} (${parsedFormat.error})`,
        );
      } else {
        neutralFormats.set(name, parsedFormat.tokens);
      }
    }

    const culturesToCheck = new Set(requiredLocales);
    for (const culture of variantsByBase.get(base) ?? []) {
      culturesToCheck.add(culture);
    }

    for (const culture of culturesToCheck) {
      const variant = `${base}.${culture}.resx`;
      const variantPath = path.join(clientDir, variant);
      if (!fs.existsSync(variantPath)) {
        failures.push(`resx ${base}.${culture}: missing ${variant}`);
        continue;
      }
      const own = readResx(variantPath, `${base}.${culture}`, failures);
      if (!own) {
        continue;
      }
      report.push(`resx ${base} ${culture}: ${own.size} names`);
      for (const [name] of neutral) {
        if (!own.has(name) || own.get(name).trim() === "") {
          failures.push(`resx ${base}.${culture}: missing ${name}`);
          continue;
        }
        const ownFormat = parseDotNetCompositeFormat(own.get(name));
        if (!ownFormat.valid) {
          failures.push(
            `resx ${base}.${culture}: invalid .NET format in ${name} (${ownFormat.error})`,
          );
        } else if (
          neutralFormats.has(name) &&
          ownFormat.tokens !== neutralFormats.get(name)
        ) {
          failures.push(
            `resx ${base}.${culture}: placeholder mismatch ${name}`,
          );
        }
      }
      for (const name of own.keys()) {
        if (!neutral.has(name)) {
          failures.push(`resx ${base}.${culture}: extra ${name}`);
        }
      }
    }
  }

  return { failures, report };
}

async function main() {
  const settingsPath = path.join(appRoot, "project.inlang", "settings.json");
  const settings = JSON.parse(fs.readFileSync(settingsPath, "utf8"));
  const locales = Array.isArray(settings.locales) ? settings.locales : [];
  const failures = [];
  const report = [];

  if (settings.baseLocale !== "en") {
    failures.push(
      `project.inlang/settings.json: baseLocale must be "en", got ${JSON.stringify(settings.baseLocale)}`,
    );
  }
  for (const required of REQUIRED_LOCALES) {
    if (!locales.includes(required)) {
      failures.push(
        `project.inlang/settings.json: missing required locale ${required}`,
      );
    }
  }

  const readCatalog = (locale) => {
    const file = path.join(appRoot, "messages", `${locale}.json`);
    if (!fs.existsSync(file)) {
      failures.push(`web ${locale}: missing messages/${locale}.json`);
      return {};
    }
    const parsed = JSON.parse(fs.readFileSync(file, "utf8"));
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
      failures.push(
        `web ${locale}: messages/${locale}.json must be a JSON object`,
      );
      return {};
    }
    return parsed;
  };

  const en = readCatalog("en");
  for (const code of locales) {
    const dict = code === "en" ? en : readCatalog(code);
    const keys = Object.keys(dict);
    report.push(`web ${code}: ${keys.length} keys`);
    if (code === "en") {
      for (const key of keys) {
        if (typeof dict[key] !== "string" || dict[key].trim() === "") {
          failures.push(`web en: empty message ${key}`);
        }
      }
      continue;
    }
    for (const key of Object.keys(en)) {
      if (typeof dict[key] !== "string" || dict[key].trim() === "") {
        failures.push(`web ${code}: missing ${key}`);
      } else if (tokens(dict[key]) !== tokens(en[key])) {
        failures.push(`web ${code}: placeholder mismatch ${key}`);
      }
    }
    for (const key of keys) {
      if (!(key in en)) failures.push(`web ${code}: extra ${key}`);
    }
  }

  // A literal key passed to tr/t/trn/trParts must exist. Without this a missing
  // key renders as the raw key in the product ("common.retry"), which no locale
  // parity check can see because the key is absent from every locale alike.
  const MESSAGE_KEY = /^[A-Za-z][\w-]*(\.[\w-]+)+$/;
  const HELPER_CALL = /(?<![\w$])(tr|trn|trParts)\(\s*|(?<![\w$.])(t)\(\s*/g;
  const sourceRoot = path.resolve(import.meta.dirname, "../src");

  function* sourceFiles(dir) {
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
      const file = path.join(dir, entry.name);
      if (entry.isDirectory()) {
        if (
          entry.name !== "node_modules" &&
          entry.name !== ".svelte-kit" &&
          file !== path.join(sourceRoot, "lib", "paraglide")
        ) {
          yield* sourceFiles(file);
        }
      } else if (
        /\.(ts|js|svelte)$/.test(entry.name) &&
        !/\.(test|spec|d)\.(ts|js)$/.test(entry.name)
      ) {
        yield file;
      }
    }
  }

  /**
   * The string literals of the first argument expression that starts at
   * `start`: the literal itself when the argument is one bare literal, only the
   * key-shaped ones when the expression chooses between several
   * (`cond ? "a.b" : "c.d"`, `x ?? "e.f"`), so an English fallback sentence is
   * never mistaken for a key. Template literals with interpolation are dynamic
   * and skipped.
   */
  function firstArgumentLiterals(text, start) {
    const found = [];
    let depth = 0;
    let i = start;
    while (i < text.length) {
      const char = text[i];
      if (char === '"' || char === "'" || char === "`") {
        let j = i + 1;
        let dynamic = false;
        while (j < text.length && text[j] !== char) {
          if (text[j] === "\\") j++;
          else if (char === "`" && text[j] === "$" && text[j + 1] === "{")
            dynamic = true;
          j++;
        }
        if (!dynamic) found.push(text.slice(i + 1, j));
        i = j + 1;
        continue;
      }
      if (char === "(" || char === "[" || char === "{") depth++;
      else if (char === ")" || char === "]" || char === "}") {
        if (depth === 0) break;
        depth--;
      } else if (char === "," && depth === 0) break;
      i++;
    }
    const argument = text.slice(start, i).trim();
    const bare = found.length === 1 && argument.length === found[0].length + 2;
    return bare ? found : found.filter((value) => MESSAGE_KEY.test(value));
  }

  const missingKeys = new Map();
  for (const file of sourceFiles(sourceRoot)) {
    const text = fs.readFileSync(file, "utf8");
    for (const call of text.matchAll(HELPER_CALL)) {
      const line = text.slice(0, call.index).split("\n").length;
      const literals = firstArgumentLiterals(text, call.index + call[0].length);
      const helper = call[1] ?? call[2];
      for (const key of literals) {
        const candidates = helper === "trn" ? [`${key}.other`] : [key];
        if (candidates.some((candidate) => candidate in en)) continue;
        const where = `${path.relative(sourceRoot, file)}:${line}`;
        missingKeys.set(`${key}@${where}`, `${helper}("${key}") at ${where}`);
      }
    }
  }
  report.push(`source: ${missingKeys.size} literal keys without catalog entry`);
  for (const usage of missingKeys.values())
    failures.push(`web en: no catalog entry for ${usage}`);

  const windowsResx = checkWindowsResxCatalogs();
  report.push(...windowsResx.report);
  failures.push(...windowsResx.failures);

  try {
    await verifyCompiledCatalog({ cwd: appRoot });
    report.push(`compiled paraglide: ${Object.keys(en).length} keys`);
  } catch (error) {
    failures.push(error instanceof Error ? error.message : String(error));
  }

  if (process.argv.includes("--counts")) console.log(report.join("\n"));
  if (failures.length > 0) {
    console.error(failures.join("\n"));
    process.exit(1);
  }
  console.log("i18n parity ok");
}

if (
  process.argv[1] &&
  path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)
) {
  await main();
}
