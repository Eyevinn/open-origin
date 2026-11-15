// The console reads only from the node that serves it (#1643): every fetch,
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
