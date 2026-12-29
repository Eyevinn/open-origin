// edit.js is config editing in the console (operator console FR-7, dev-1512), as
// the channel page's drawer (dev-1550's visual spec §10): one channel's
// declaration and the template it names, each in a textarea holding the
// operator's own CUE, saved through MON-9's transaction, with the value each
// field written as an expression evaluates to under it (dev-1547).
//
// It reads GET /api/config/channels/{id} and /templates/{id}, the document's
// own text with the ETag to save it against, and never GET /api/config's
// effective rendering: that has the template and every default merged in, and
// saving it back would sever the channel from its template (lead decision on
// dev-1512). Save is PUT with If-Match; it validates the whole document and is
// refused whole, so there is no separate validate button. Delete is DELETE
// with If-Match, behind a confirm. A refusal shows the transaction's own
// reason and per-field errors and never rewrites the textarea, so it costs
// the operator nothing they typed; a precondition or an out-of-band edit
// (428, 412, 409) also shows what this node holds now. A successful save
// reads both members again, since their tag moved, and puts back text typed
// into the other one and not saved yet.
//
// The evaluated values come from GET /api/config/{section}/{id}/evaluated
// (dev-1553), read with the members and again after a save, never while the
// operator types. The text a save sends stays the declared source.
//
// channel.js mounts it into the drawer and calls the function it returns when
// the drawer closes; that function's dirty() says whether any textarea holds
// text not saved. Everything but mount is a function of a fetch and a body, so
// edit.test.mjs runs it under Node with a fake fetch and no DOM.
import { clock, escape } from './overview.js';

// The two sections a member is in, by the word an operator reads.
export const SECTIONS = { channels: 'channel', templates: 'template' };

// The refusals after which the operator is shown what the node holds now:
// their edit was made against something that has moved.
const MOVED = [409, 412, 428];

const NOTE = 'This is the document\'s own text, not the effective configuration: what a template ' +
  'supplies is not repeated here, and saving it back unchanged changes nothing. Save runs MON-9\'s ' +
  'transaction — validated whole, written atomically, applied to the running channels or refused ' +
  'entirely — and is refused if this node\'s configuration moved since it was read.';

const target = (member) => `/api/config/${member.section}/${encodeURIComponent(member.id)}`;

// answer is a transaction's JSON body. A body that is not JSON (a 401's text,
// a proxy's page) is its text, as the refusal.
async function answer(response) {
  const text = await response.text();
  try {
    return JSON.parse(text);
  } catch {
    return { refusal: text.trim() || `the node answered ${response.status}` };
  }
}

// read is one member, {section, id, tag} and either its text or the refusal
// that stands where the editor would have been.
export async function read(fetch, section, id) {
  const member = { section, id };
  const response = await fetch(target(member), { cache: 'no-store' });
  member.tag = response.headers.get('ETag') ?? '';
  if (response.ok) member.text = await response.text();
  else member.refused = { status: response.status, ...(await answer(response)) };
  return member;
}

// evaluated is what the node evaluates a member's expression fields to, the
// evaluated route's {fields: [{path, value, expression}]}, or the sentence it
// was refused with.
export async function evaluated(fetch, member) {
  try {
    const response = await fetch(`${target(member)}/evaluated`, { cache: 'no-store' });
    if (!response.ok) return { error: (await answer(response)).refusal ?? `the node answered ${response.status}` };
    return await response.json();
  } catch (err) {
    return { error: err.message };
  }
}

// load is the channel's member and, when it names one, its template's, each
// with what its expression fields evaluate to, with GET /api/config's body for
// the template's name.
export async function load(fetch, id) {
  const response = await fetch('/api/config', { cache: 'no-store' });
  if (!response.ok) throw new Error(`/api/config answered ${response.status}`);
  const config = await response.json();
  const members = [await read(fetch, 'channels', id)];
  const template = config.effective?.channels?.[id]?.template;
  if (template) members.push(await read(fetch, 'templates', template));
  for (const member of members) {
    if (member.text !== undefined) member.evaluated = await evaluated(fetch, member);
  }
  return { config, members };
}

// save runs one transaction on member: a PUT of text, or a DELETE when text is
// null, pinned to the tag the member was read with. It answers the outcome,
// with the node's instant from its Date header, and the member as it now
// stands: the tag the answer carried, and the text the operator typed, kept
// whatever the answer was.
export async function save(fetch, member, text) {
  const remove = text === null;
  const response = await fetch(target(member), {
    method: remove ? 'DELETE' : 'PUT',
    headers: { 'If-Match': member.tag },
    ...(remove ? {} : { body: text }),
  });
  const outcome = { status: response.status, at: response.headers.get('Date'), ...(await answer(response)) };
  const next = { ...member, tag: response.headers.get('ETag') ?? member.tag, ...(remove ? {} : { text }) };
  if (MOVED.includes(response.status)) {
    const now = await read(fetch, member.section, member.id);
    outcome.current = now.text ?? null;
  }
  return { member: next, outcome };
}

// editor is one member's block: its title and ETag, its textarea, what its
// expression fields evaluate to, and its actions; or the sentence that says
// why there is nothing to edit.
export function editor(member) {
  const what = SECTIONS[member.section];
  const head = `<h3>${what} <code>${escape(member.id)}</code>` +
    (member.tag ? ` <span class="muted etag">ETag ${escape(member.tag)}</span>` : '') + '</h3>';
  if (member.refused) return `${head}<p class="empty">${escape(member.refused.refusal ?? '')}</p>`;
  return `${head}<textarea class="${member.section}" spellcheck="false" autocomplete="off">${escape(member.text)}</textarea>` +
    `<div class="evals">${evaluations(member.evaluated)}</div>` +
    '<div class="actions"><button type="button" class="btn primary" data-action="save">Save</button>' +
    '<button type="button" class="btn" data-action="discard">Discard changes</button><span class="spacer"></span>' +
    '<button type="button" class="btn danger" data-action="delete">Delete…</button></div>' +
    '<div class="outcome" hidden></div>';
}

// evaluations is a member's "Evaluates to" rows: each field whose declared
// text is not a literal, the value the node runs it with (JSON text) and the
// expression it is written as. A member declared whole as an expression is one
// field with an empty path whose value is the whole effective member, defaults
// included (dev-1553): it is folded, indented, under the expression.
export function evaluations(answer) {
  if (!answer) return '';
  if (answer.error) return `<p class="muted">The evaluated values could not be read: ${escape(answer.error)}</p>`;
  const fields = answer.fields ?? [];
  if (fields.length === 0) return '<p class="muted">No field here is an expression.</p>';
  return '<p class="muted">Evaluates to — as the node runs it now</p>' + fields.map((f) => (f.path === ''
    ? `<details class="eval whole"><summary>the whole member <span class="muted">← ${escape(f.expression)}</span></summary>` +
      `<pre>${escape(indented(f.value))}</pre></details>`
    : `<div class="eval"><span class="path">${escape(f.path)}</span><span class="to">${escape(f.value)} ` +
      `<span class="muted">← ${escape(f.expression)}</span></span></div>`)).join('');
}

function indented(json) {
  try {
    return JSON.stringify(JSON.parse(json), null, 2);
  } catch {
    return json;
  }
}

// outcome is what a save answered: the generation it applied and when, or the
// refusal, its fields, and what the node holds now when the edit was made
// against something that moved.
export function outcome(result) {
  if (result.status === 200) {
    const at = result.at ? ` at ${clock(result.at)}` : '';
    return `<p class="saved">Saved: applied as generation ${escape(result.generation)}${at}</p>` +
      findings(result.warnings, result.takes_effect_on_restart);
  }
  return `<p class="explain"><b>Refused ${result.status || 'no answer'}:</b> ${escape(result.refusal ?? '')}</p>` +
    (result.errors?.length ? table('error', result.errors.map((e) => [e.path || '—', e.msg])) : '') +
    (typeof result.current === 'string'
      ? `<details open><summary>what this node holds now</summary><pre>${escape(result.current)}</pre></details>`
      : '');
}

// held is the banner every view carries (app.js): the running generation's
// warnings and the fields only a restart applies (dev-671, dev-775), from
// GET /api/config, until a generation applied without any replaces them.
export function held(config) {
  const rows = findings(config.warnings, config.takes_effect_on_restart);
  return rows && '<section class="banner warnings"><p class="explain"><b>The running generation was applied with ' +
    `warnings.</b> They stay here until a generation without any is applied.</p>${rows}</section>`;
}

function findings(warnings = [], restart = []) {
  const rows = [...warnings.map((w) => [w.path, w.msg]),
    ...restart.map((field) => [field, 'takes effect on restart: differs from what this node started with, ' +
      'and the rest of the generation is applied without it'])];
  return rows.length ? table('warning', rows) : '';
}

function table(heading, rows) {
  return `<table class="errors"><thead><tr><th>field</th><th>${heading}</th></tr></thead><tbody>` +
    rows.map(([path, msg]) => `<tr><td><code>${escape(path)}</code></td><td>${escape(msg)}</td></tr>`).join('') +
    '</tbody></table>';
}

const key = (member) => `${member.section}/${member.id}`;

// unsaved is the text typed into each member but the one at index saved that
// differs from what the node answered for it (members, as drawn; values, each
// textarea's value by the same index), keyed by section and id. A successful
// save moves every member's tag, so the editor reads them all again, and that
// must not cost the operator an edit they have not saved yet (dev-1512 review).
// The text it keeps is saved against the new tag.
export function unsaved(members, values, saved) {
  return new Map(members.flatMap((member, index) => index !== saved && member.text !== undefined &&
    values[index] !== undefined && values[index] !== member.text ? [[key(member), values[index]]] : []));
}

export function mount(element, id) {
  let mounted = true;
  const channelHash = `#/channel/${encodeURIComponent(id)}`;
  element.innerHTML = `<div class="dh"><strong>Edit ${escape(id)}</strong><span class="muted">Esc closes</span>` +
    '<button type="button" class="icon-btn" data-close aria-label="close">✕</button></div>' +
    `<div class="edit"></div><p class="member muted note">${escape(NOTE)}</p>`;
  element.querySelector('[data-close]').addEventListener('click', () => { location.hash = channelHash; });
  const area = element.querySelector('.edit');
  // drawn is each member as the node answered it at the last draw, which is
  // what a textarea's value is compared against to find an unsaved edit.
  let drawn = [];
  const values = () => [...area.children].map((block) => block.querySelector('textarea')?.value);

  // draw reads both members again: a save moves the tag both are pinned to.
  // shown is a saved outcome to put back under the member it came from. Text
  // typed into the other member and not saved is put back over the node's.
  async function draw(shown) {
    const kept = unsaved(drawn, values(), shown?.index);
    let loaded;
    try {
      loaded = await load(fetch, id);
    } catch (err) {
      if (mounted) area.textContent = `The configuration could not be read: ${err.message}`;
      return;
    }
    if (!mounted) return;
    drawn = loaded.members;
    area.innerHTML = loaded.members
      .map((member) => `<div class="member">${editor({ ...member, text: kept.get(key(member)) ?? member.text })}</div>`).join('');
    loaded.members.forEach((member, index) => wire(area.children[index], member, index));
    const out = shown && area.children[shown.index]?.querySelector('.outcome');
    if (out) show(out, shown.html, true);
  }

  function show(out, html, ok) {
    out.hidden = false;
    out.className = `outcome ${ok ? 'ok' : 'bad'}`;
    out.innerHTML = html;
  }

  function wire(block, member, index) {
    const textarea = block.querySelector('textarea');
    if (!textarea) return;
    const out = block.querySelector('.outcome');
    for (const button of block.querySelectorAll('button')) {
      button.addEventListener('click', async () => {
        const action = button.dataset.action;
        if (action === 'discard') {
          textarea.value = drawn[index].text;
          out.hidden = true;
          return;
        }
        const remove = action === 'delete';
        if (remove && !confirm(`Delete ${SECTIONS[member.section]} ${member.id} from this node's configuration?`)) return;
        button.disabled = true;
        let result;
        try {
          result = await save(fetch, member, remove ? null : textarea.value);
        } catch (err) {
          result = { member, outcome: { status: 0, refusal: err.message } };
        }
        button.disabled = false;
        if (!mounted) return;
        member = result.member;
        if (result.outcome.status !== 200) {
          show(out, outcome(result.outcome), false);
        } else if (remove && member.section === 'channels') {
          drawn = [];
          location.hash = '#/';
        } else {
          draw({ index, html: outcome(result.outcome) });
        }
      });
    }
  }

  draw();
  const unmount = () => {
    mounted = false;
  };
  unmount.dirty = () => unsaved(drawn, values()).size > 0;
  return unmount;
}
