// The console reads only from the node that serves it (dev-1643): every fetch,
// src and href its files write is under /api/, /origin/ or /preview.jpg, the
// control listener's own routes (handler.go), the page's own files under /app/
// or its vendor/ beside player.js, or an in-page #/ route, and no file names
// another host. A scan of the sources, so a URL built from a variable is held
// by the literal it is built from. Run by `make console-check`.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readdirSync, readFileSync } from 'node:fs';

const files = readdirSync(new URL('.', import.meta.url))
  .filter((name) => /\.(js|html|css)$/.test(name))
  .map((name) => [name, readFileSync(new URL(name, import.meta.url), 'utf8')]);

const ALLOWED = ['/api/', '/origin/', '/preview.jpg', '/app/', 'vendor/', '#'];

// A sink's argument or attribute, when it begins with a literal: fetch('…'),
// read(`…`), new URL('…'), src="…", href="…". One that begins with a variable
// or ${…} is held where that variable's literal is written: PATHS, any literal
// that is a path of the node, a segment and a / or ? after it (not '/s').
const SINKS = /(?:\b(?:fetch|read|EventSource|WebSocket|URL)\(\s*|\b(?:src|href)\s*=\s*)(['"`])(?!\$\{)([^'"`]*)/g;
const PATHS = /(['"`])(\/[a-z][\w.-]*[/?][^'"`]*)/gi;

test('the console names no other host', () => {
  assert.ok(files.length > 5, 'the scan found the console\'s files');
  for (const [name, text] of files) {
    const absolute = text.match(/\b[a-z][a-z0-9+.-]*:\/\/|(['"`(])\/\//i);
    assert.equal(absolute, null, `${name} names a URL with a host: ${absolute?.[0]}…`);
  }
});

test('every fetch, src and href is a route of the node or a file of the page', () => {
  const seen = [];
  for (const [name, text] of files) {
    for (const [, , target] of [...text.matchAll(SINKS), ...text.matchAll(PATHS)]) {
      seen.push(target);
      assert.ok(ALLOWED.some((prefix) => target.startsWith(prefix)), `${name}: ${JSON.stringify(target)} is not under ${ALLOWED.join(', ')}`);
    }
  }
  for (const prefix of ['/api/', '/origin/', '/preview.jpg', '/app/', 'vendor/']) {
    assert.ok(seen.some((target) => target.startsWith(prefix)), `the scan saw no ${prefix}: it no longer reads the sources`);
  }
});

// The console changes nothing except through the Control API's declared
// mutating routes (MON-3, dev-1512, dev-2222). The declared set is the one the
// server side holds, read from the Go test that walks the control router
// (monitor/auth_test.go), so a route added there and a call added here meet in
// one list. A scan, like the one above: every fetch with a `method` names a
// verb and a route that list declares. A URL built from a call (target(member))
// is read from the const arrow that builds it; a HEAD, which changes nothing,
// may be left unresolved (the player's origin probe), no other verb.
const GO = readFileSync(new URL('../../auth_test.go', import.meta.url), 'utf8');
const declaredSource = GO.slice(GO.indexOf('func TestEveryNonGetControlRouteIsOneOfTheDeclaredMutations'));
const DECLARED = [...declaredSource.slice(0, declaredSource.indexOf('\nfunc ', 1)).matchAll(/Method: http\.Method(\w+), Pattern: "([^"]+)"/g)]
  .map(([, verb, pattern]) => [verb.toUpperCase(), pattern]);

// A segment matches when either side is a wildcard: {id} or * in the route,
// ${…} (made *) in the call.
const same = (a, b) => a === b || [a, b].some((s) => s === '*' || /^\{.*\}$/.test(s));
const declares = (verb, url) => DECLARED.some(([v, pattern]) => {
  if (v !== verb) return false;
  const [have, want] = [url.split('/'), pattern.split('/')];
  return pattern.endsWith('/*') ? have.length >= want.length - 1 && want.slice(0, -1).every((s, i) => same(s, have[i]))
    : have.length === want.length && want.every((s, i) => same(s, have[i]));
});

// The text of the parenthesis that opens at text[open], to its match.
function balanced(text, open) {
  for (let depth = 0, i = open; i < text.length; i++) {
    depth += text[i] === '(' ? 1 : text[i] === ')' ? -1 : 0;
    if (depth === 0) return text.slice(open + 1, i);
  }
  throw new Error('unbalanced parenthesis');
}

// What follows the first top-level comma of a call's arguments, or ''.
function second(args) {
  for (let depth = 0, quote = '', i = 0; i < args.length; i++) {
    const c = args[i];
    if (quote) quote = c === '\\' ? (i++, quote) : c === quote ? '' : quote;
    else if ('\'"`'.includes(c)) quote = c;
    else if ('([{'.includes(c)) depth++;
    else if (')]}'.includes(c)) depth--;
    else if (c === ',' && depth === 0) return args.slice(i + 1).trim();
  }
  return '';
}

function writes(name, text) {
  const found = [];
  for (const call of text.matchAll(/\bfetch\(/g)) {
    const args = balanced(text, call.index + call[0].length - 1);
    // A fetch is read as a GET only from what is written in the call: options
    // that are an inline object, with no method but as `method:` and no spread
    // of a name (`...init` could carry one). A fetch(url, init) is a failure.
    const options = second(args);
    assert.ok(options === '' || options.startsWith('{'), `${name}: fetch(${args.slice(0, 40)}…) has options that are not an inline object`);
    assert.ok(!/\bmethod\b(?!\s*:)|\.\.\.\s*[A-Za-z_$]/.test(options), `${name}: fetch(${args.slice(0, 40)}…) has a method or a spread this scan cannot read`);
    const method = args.match(/\bmethod:\s*([^,}\n]+)/);
    if (!method) continue;
    const verbs = [...method[1].matchAll(/['"]([A-Z]+)['"]/g)].map(([, verb]) => verb);
    assert.ok(verbs.length, `${name}: fetch(${args.slice(0, 40)}…) has a method this scan cannot read`);
    let url = args.match(/^\s*(['"`])((?:(?!\1).)*)\1/)?.[2];
    const built = args.match(/^\s*(\w+)\(/)?.[1];
    if (url === undefined && built) {
      url = text.match(new RegExp(`const ${built} = \\([^)]*\\) => \`([^\`]*)\``))?.[1];
    }
    found.push([name, verbs, url?.replace(/\$\{(?:[^{}]|\{[^{}]*\})*\}/g, '*')]);
  }
  return found;
}

test('every non-GET fetch the console makes is one of the declared mutating routes', () => {
  assert.ok(DECLARED.some(([verb]) => verb === 'POST'), 'the scan found no declared POST in monitor/auth_test.go');
  const seen = files.filter(([name]) => name.endsWith('.js')).flatMap(([name, text]) => writes(name, text));
  for (const [name, verbs, url] of seen) {
    for (const verb of verbs) {
      if (url === undefined) assert.equal(verb, 'HEAD', `${name}: a ${verb} fetch whose route this scan cannot read`);
      else assert.ok(declares(verb, url), `${name}: ${verb} ${url} is not a declared mutating route (monitor/auth_test.go)`);
    }
  }
  for (const route of ['POST /api/node/restart', 'PUT /api/config/*/*', 'DELETE /api/config/*/*']) {
    assert.ok(seen.some(([, verbs, url]) => verbs.some((verb) => `${verb} ${url}` === route)), `the scan saw no ${route}: it no longer reads the sources`);
  }
});
