const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const path = require('node:path');
const html = fs.readFileSync(path.join(__dirname, 'index.html'), 'utf8');
function loadFunction(name, context) {
  let start = html.indexOf(`function ${name}(`);
  assert.notEqual(start, -1);
  if (html.slice(start - 6, start) === 'async ') start -= 6;
  const end = html.indexOf('\n}', start) + 2;
  vm.runInNewContext(html.slice(start, end), context);
}
function testAllHarness() {
  const ids = ['test-title', 'test-results-head', 'test-delete', 'test-disable', 'test-hide', 'test-response-mode', 'test-max-models', 'test-include-disabled', 'test-ignore-limited', 'test-debug-options', 'test-save-debug', 'test-debug-status', 'test-options', 'test-run', 'test-cancel', 'test-modal-body', 'test-modal-summary'];
  const elements = Object.fromEntries(ids.map(id => [id, {checked:false, disabled:false}]));
  elements['test-include-disabled'].checked = true;
  elements['test-ignore-limited'].checked = true;
  elements['test-response-mode'].value = 'list_models';
  elements['test-max-models'].value = '0';
  elements['test-cancel'].disabled = true;
  elements['test-debug-status'].hidden = true;
  elements['test-run'].focus = function() { this.focused = true; };
  elements['test-modal-body'].children = [];
  elements['test-modal-body'].insertAdjacentHTML = function(position, row) { this.children.unshift(row); };
  const harness = {elements, summaries:[], confirmations:[], requests:[], modals:[], refreshes:0, healthRefreshes:0};
  Object.defineProperty(elements['test-modal-summary'], 'textContent', {
    get: () => harness.summaries[harness.summaries.length - 1],
    set: text => harness.summaries.push(text)
  });
  const context = {
    $: id => elements[id], upTestController:null, modelAvailabilityTest:false, AbortController, TextDecoder, ADMIN_BASE_PATH:'/panel',
    esc: value => String(value ?? ''),
    openModal: id => harness.modals.push(id),
    uiConfirm: async (message, options) => { harness.confirmations.push({message, options}); return true; },
    fetch: async (url, options) => {
      harness.requests.push({url, options, confirmations:harness.confirmations.length, runDisabled:elements['test-run'].disabled, optionsDisabled:elements['test-options'].disabled, cancelDisabled:elements['test-cancel'].disabled});
      const request = JSON.parse(options.body), checks = request.checks;
      const debug = request.save_debug ? {debug_log:'/aisense/aisense-test-debug-fixture.jsonl'} : {};
      const events = harness.events || [
        {type:'start', total:1, checks, ...debug},
        {type:'result', completed:1, total:1, ok_count:1, result:{id:'mock-upstream', valid:'yes', requests:2, valid_keys:1, key_total:1}},
        {type:'complete', total:1, ok_count:1, requests:2, changed:0, ...debug, ...(request.save_debug?{debug_saved:true}:{})}
      ];
      const stream = events.map(event => `data: ${JSON.stringify(event)}`).join('\n\n');
      // Split an SSE line and leave the last event without a newline.
      const chunks = [Buffer.from(stream.slice(0, 13)), Buffer.from(stream.slice(13))];
      return {ok:true, status:200, body:{getReader:() => ({read:async () => {
        if (harness.readError) throw harness.readError;
        return chunks.length ? {done:false, value:chunks.shift()} : {done:true};
      }})}};
    },
    refreshState: async () => { harness.refreshes++; },
    refreshUpstreamHealth: async () => { harness.healthRefreshes++; },
    renderCachedUpstreams: async () => { harness.cacheRefreshes = (harness.cacheRefreshes || 0) + 1; }
  };
  for (const name of ['updateTestTasks', 'updateTestDebugOptions', 'testAllUps', 'testAllModels', 'cancelUpTests', 'runAllUps']) loadFunction(name, context);
  context.updateTestDebugOptions();
  harness.context = context;
  return harness;
}

test('dashboard availability scan tests all models safely and streams responsive combinations', async () => {
  const h = testAllHarness();
  h.elements['test-delete'].checked = true;
  h.elements['test-max-models'].value = '1';
  h.events = [
    {type:'start', total:1},
    ...[1,2].map(key_index=>({type:'progress', id:'up', key_index, key_total:2, model:'gemma-4-12b-it', check:'model summary', valid:'valid'})),
    {type:'progress', id:'up', key_index:1, model:'missing', check:'model summary', valid:'unknown'},
    {type:'complete', total:1, requests:3, changed:0}
  ];
  h.context.testAllModels();
  assert.equal(h.elements['test-options'].hidden, true);
  assert.equal(h.requests.length, 0);
  await h.context.runAllUps();
  const request = JSON.parse(h.requests[0].options.body);
  assert.equal(request.read_only, true);
  assert.equal(request.cache_responses, true);
  assert.deepEqual(request.tasks, {});
  assert.equal(request.include_disabled, false);
  assert.equal(request.checks.max_models, 0);
  assert.equal(request.checks.tier_models_only, true);
  assert.ok(h.summaries.some(text=>text.includes('auto-best / auto-cheap')));
  assert.equal(h.elements['test-modal-body'].children.length, 2);
  assert.match(h.summaries.at(-1), /2 responsive model\/key combinations/);
  assert.ok(h.cacheRefreshes > 0);
  h.context.testAllUps();
  assert.equal(h.context.modelAvailabilityTest, false);
  assert.equal(h.elements['test-options'].hidden, false);
  assert.match(html, /id="cached-test-all-models"[^>]*>Test all models<\/a>/);
});

test('cached upstreams show and filter every successful combination for a model', () => {
  const elements = {'cached-upstreams-body':{}, 'cached-ups-count':{}};
  const ctx = {
    $:id=>elements[id], esc:s=>String(s??''), protoIcon:()=>'', maskKeyShort:s=>s,
    fmtTime:s=>s, fmtRelTime:()=> 'now',
    DASHBOARD_CACHED_UPS_CACHE:[
      {model:'gpt-5.5', rawModel:'vendor/gpt-5.5', usedKey:'older-working-key', type:'openai', cachedAt:'2026-10-16T10:00:00Z', upstream:{base_url:'https://one.invalid'}},
      {model:'gpt-5.5', rawModel:'vendor/gpt-5.5', usedKey:'newer-working-key', type:'openai', cachedAt:'2026-10-16T11:00:00Z', upstream:{base_url:'https://one.invalid'}}
    ]
  };
  loadFunction('hitchanceHTML',ctx);
  loadFunction('applyCachedUpstreamsFilter',ctx);
  ctx.applyCachedUpstreamsFilter('',24);
  assert.match(elements['cached-upstreams-body'].innerHTML,/older-working-key/);
  assert.match(elements['cached-upstreams-body'].innerHTML,/newer-working-key/);
  assert.match(elements['cached-ups-count'].textContent,/2 combinations/);
  ctx.applyCachedUpstreamsFilter('older-working',24);
  assert.match(elements['cached-upstreams-body'].innerHTML,/older-working-key/);
  assert.doesNotMatch(elements['cached-upstreams-body'].innerHTML,/newer-working-key/);
});

test('hitchance distinguishes failed, measured and untested keys', () => {
  const ctx={esc:value=>String(value??'')};
  loadFunction('hitchanceHTML',ctx);
  assert.match(ctx.hitchanceHTML({percent:0,samples:3,average_ms:12000}),/>0%<.*12\.00s avg/s);
  assert.match(ctx.hitchanceHTML({percent:90,samples:2,average_ms:12000}),/>90%</);
  assert.match(ctx.hitchanceHTML({percent:null}),/No recent response measurement/);
  assert.doesNotMatch(ctx.hitchanceHTML({percent:null}),/>0%</);
  assert.match(html,/>Hitchance<\/th>/);
});

test('model variants keeps only the automatic variants toggle', () => {
  assert.match(html, /<fieldset><legend>Model variants<\/legend>/);
  assert.match(html, /id="automatic-variants"/);
  assert.match(html, /Automatically switch to another model variants/);
  assert.doesNotMatch(html, /id="variant-text-match"|id="variant-list"|id="variant-count"/);
});

test('proxy rotation uses public and free proxies only without Tor or private credentials', () => {
  assert.doesNotMatch(html, /id="p-tor-panel"|id="overlay-tor-config"|id="p-mode-tabs"|id="p-private-panel"|id="overlay-proxy-creds"/);
  assert.match(html, /id="p-enabled"/);
  assert.match(html, /id="p-public-sources"/);
  assert.match(html, /id="p-public-fetch"/);
  assert.match(html, /id="p-recheck-btn"/);
  assert.match(html, /id="p-prune-btn"/);
  const elements = Object.fromEntries(['p-enabled', 'p-public-sources'].map(id => [id, {}]));
  elements['p-enabled'].checked = true;
  elements['p-public-sources'].value = ' https://example.com/free-http.txt \n\nhttps://example.com/free-socks5.txt ';
  const ctx = {$: id => elements[id], STATE: {proxies: {check_url: 'https://api.ipify.org', exclude_countries: ['CN']}}};
  loadFunction('readProxySettings', ctx);
  const cfg = ctx.readProxySettings();
  assert.deepEqual(JSON.parse(JSON.stringify(cfg)), {
    enabled: true,
    check_url: 'https://api.ipify.org',
    exclude_countries: ['CN'],
    public_sources: ['https://example.com/free-http.txt', 'https://example.com/free-socks5.txt'],
  });
  assert.equal('tor' in cfg, false);
});
test('all logging configuration is removed from Settings and test dialog', () => {
  assert.doesNotMatch(html, /id="logging-enabled"|Last response logging|Statistics and logging|id="test-save-debug"|id="test-debug-options"|id="test-debug-status"|logging_enabled|save_debug/);
});
test('routing settings default the provider search timeout to ten seconds', () => {
  const ids = ['routing-start-timeout','routing-search-timeout','routing-stream-idle','routing-sticky-hours','routing-parallel-upstreams','routing-parallel-delay','routing-remove-invalid-keys','routing-queue-target-requests'];
  const elements = Object.fromEntries(ids.map(id=>[id,{}]));
  const ctx = {$:id=>elements[id],STATE:{routing:{}}};
  loadFunction('routingNumberFields',ctx);
  loadFunction('fillRouting',ctx);
  ctx.fillRouting();
  assert.equal(elements['routing-search-timeout'].value,10);
});
test('both pages have syntactically valid JavaScript and an animated top divider', () => {
  for (const file of ['index.html', 'login.html']) {
    const text = fs.readFileSync(path.join(__dirname, file), 'utf8');
    for (const match of text.matchAll(/<script[^>]*>([\s\S]*?)<\/script>/g)) new vm.Script(match[1]);
    assert.match(text, /\.top-divider\{position:sticky;top:0;/);
    assert.match(text, /divider-flow \d+(\.\d+)?s linear infinite/);
    // Only the colours flow: no white highlight sweeps across the divider.
    assert.doesNotMatch(text, /divider-shine|\.top-divider::after/);
    // Reduced motion only slows the divider down; it must never switch the animation off.
    const reduced = text.match(/@media\(prefers-reduced-motion:reduce\)\{((?:[^{}]*\{[^{}]*\})*)\s*\}/);
    assert.ok(reduced, 'reduced-motion rule');
    assert.doesNotMatch(reduced[1], /animation:none/);
  }
});
test('popups are in-page modals, never native browser dialogs', () => {
  assert.doesNotMatch(html, /(^|[^.\w])(confirm|alert|prompt)\(/m);
  assert.doesNotMatch(html, /<dialog|showModal\(/);
  for (const id of ['overlay-confirm', 'confirm-message', 'confirm-ok', 'toast-stack']) assert.ok(html.includes(`id="${id}"`), id);
  assert.match(html, /function uiConfirm\(/);
});
test('tasks mutually exclude, clear others, and allow unchecking to choose another', () => {
  const ids = ['test-delete', 'test-disable', 'test-hide'];
  const elements = Object.fromEntries(ids.map(id => [id, {checked:false, disabled:false}]));
  const context = {$: id => elements[id]};
  loadFunction('updateTestTasks', context);
  for (const active of ids) {
    elements[active].checked = true;
    context.updateTestTasks();
    for (const id of ids) {
      assert.equal(elements[id].checked, id === active);
      assert.equal(elements[id].disabled, id !== active);
    }
    elements[active].checked = false;
    context.updateTestTasks();
    for (const id of ids) assert.equal(elements[id].disabled, false);
  }
  elements['test-delete'].checked = elements['test-hide'].checked = true;
  context.updateTestTasks();
  assert.equal(elements['test-hide'].checked, false);
});
test('test-all has four exclusive modes and the quota-ignore checkbox, without separate checks', () => {
  assert.match(html, /<h2 id="test-title">Test all upstreams<\/h2>/);
  const options = html.match(/<fieldset id="test-options">([\s\S]*?)<\/fieldset>/)[1];
  const includeDisabled = options.match(/<input\b[^>]*id="test-include-disabled"[^>]*>/)[0];
  assert.match(includeDisabled, /type="checkbox"/);
  assert.match(includeDisabled, /\schecked(?:\s|\/?>)/);
  assert.match(options, /Uncheck to test only enabled upstreams/);
  assert.doesNotMatch(html, /id="test-models"|id="test-responses"|updateTestResponseMode/);
  const ignore = options.match(/<input\b[^>]*id="test-ignore-limited"[^>]*>/)[0];
  assert.match(ignore, /type="checkbox"/);
  assert.match(ignore, /\schecked(?:\s|\/?>)/);
  assert.match(options, /Ignore upstreams where rate-limited or no quota/);
  assert.match(options, /stop the whole upstream and discard its planned changes/);
  const mode = options.match(/<select id="test-response-mode"[^>]*>([\s\S]*?)<\/select>/);
  assert.doesNotMatch(mode[0], /\sdisabled(?:\s|>)/);
  assert.deepEqual(Array.from(mode[1].matchAll(/<option value="([^"]+)">([^<]+)<\/option>/g), match => [match[1], match[2]]), [
    ['list_models', 'List of models'], ['only_response', 'Only response'], ['tool_call', 'Tool-call test'], ['create_file', 'Create a file']
  ]);
  assert.match(options, /unique randomized response challenge/);
  assert.match(options, /randomized calculation through a real structured tool call/);
  assert.match(options, /preliminary text, reasoning and virtual directory inspection/);
  assert.match(options, /up to four agent turns/);
  assert.match(options, /fresh unique-response challenge follows: a model that still answers it is retained as inconclusive, not invalid/);
  assert.match(options, /explicitly rejects \(invalid, revoked or expired key on every request\) is removed/);
  const sample = options.match(/<select id="test-max-models"[^>]*>([\s\S]*?)<\/select>/);
  assert.deepEqual(Array.from(sample[1].matchAll(/<option value="(\d+)">/g), match => match[1]), ['0', '1', '3', '5', '8']);
  assert.match(options, /OpenCode <code>write<\/code>\/<code>apply_patch<\/code> call/);
  assert.match(options, /written and read back in an isolated temporary sandbox, then removed/);
  assert.match(options, /No model-generated shell commands or code are executed/);
  assert.match(options, /CSV is Excel-compatible, not a native xlsx workbook/);
  assert.match(options, /Text-only models fail the tool\/file tests/);
  assert.match(options, /not proof of model identity/);
  assert.match(options, /repeatedly fail[\s\S]*blocked for that key[\s\S]*key or upstream[\s\S]*removed, even without a task/);
  assert.match(options, /quota, daily\/weekly limits, rate limits, permission errors or timeouts are retained/);
  assert.doesNotMatch(options, /Sends "hi"/);
});
test('every mode is selectable immediately and only Run starts the selected test', async () => {
  for (const mode of ['list_models', 'only_response', 'tool_call', 'create_file']) {
    const {context, elements, modals, requests} = testAllHarness();
    context.testAllUps();
    assert.equal(elements['test-response-mode'].disabled, false);
    assert.deepEqual(modals, ['overlay-up-test']);
    assert.equal(elements['test-run'].focused, true);
    elements['test-response-mode'].value = mode;
    assert.equal(elements['test-response-mode'].disabled, false);
    assert.equal(requests.length, 0, 'changing a mode does not start a live test');
    await context.runAllUps();
    assert.deepEqual(JSON.parse(requests[0].options.body).checks, {models:mode==='list_models', responses:mode!=='list_models', mode});
    context.testAllUps();
    assert.equal(elements['test-response-mode'].disabled, false);
    assert.equal(elements['test-response-mode'].value, mode);
    assert.equal(requests.length, 1, 'reopening the dialog does not start a test');
  }
});
test('test-all confirms scope and mode, sends the exact contract, and consumes mocked SSE', async t => {
  const cases = [
    {mode:'list_models', includeDisabled:true, ignoreLimited:true, task:null},
    {mode:'list_models', includeDisabled:false, ignoreLimited:false, task:'test-delete'},
    {mode:'only_response', includeDisabled:true, ignoreLimited:false, task:null},
    {mode:'tool_call', includeDisabled:true, ignoreLimited:true, task:null},
    {mode:'create_file', includeDisabled:false, ignoreLimited:true, task:'test-hide'},
    {mode:'create_file', includeDisabled:true, ignoreLimited:false, task:'test-disable'}
  ];
  for (const settings of cases) await t.test(JSON.stringify(settings), async () => {
    const harness = testAllHarness();
    const {context, elements} = harness;
    elements['test-response-mode'].value = settings.mode;
    elements['test-include-disabled'].checked = settings.includeDisabled;
    elements['test-ignore-limited'].checked = settings.ignoreLimited;
    if (settings.task) elements[settings.task].checked = true;
    context.updateTestTasks();
    await context.runAllUps();
    assert.equal(harness.requests.length, 1);
    const sent = harness.requests[0];
    assert.equal(sent.url, '/panel/admin/api/upstreams/test-all/stream');
    assert.equal(sent.options.method, 'POST');
    assert.equal(sent.options.credentials, 'same-origin');
    assert.equal(sent.options.headers['Content-Type'], 'application/json');
    assert.equal(sent.options.headers.Accept, 'text/event-stream');
    assert.equal(sent.options.headers['X-Aisense-Request'], '1');
    assert.deepEqual(JSON.parse(sent.options.body), {
      tasks:{delete_invalid:settings.task === 'test-delete', disable_invalid:settings.task === 'test-disable', hide_invalid:settings.task === 'test-hide'},
      checks:{models:settings.mode==='list_models', responses:settings.mode!=='list_models', mode:settings.mode},
      include_disabled:settings.includeDisabled, ignore_limited:settings.ignoreLimited, confirm:true
    });
    assert.equal(sent.confirmations, 1);
    assert.equal(sent.runDisabled, true);
    assert.equal(sent.optionsDisabled, true);
    assert.equal(sent.cancelDisabled, false);
    assert.equal(sent.options.signal.aborted, false);
    const confirmation = harness.confirmations[0];
    assert.equal(confirmation.options.title, 'Test all upstreams');
    assert.equal(confirmation.options.ok, 'Run tests');
    const scope = settings.includeDisabled ? 'all upstreams, including disabled ones' : 'all enabled upstreams';
    assert.ok(confirmation.message.includes(`Run tests on ${scope}?`));
    assert.match(confirmation.message, /Changes are applied together after the whole run completes/);
    const start = harness.summaries.find(text => text.startsWith('Upstreams:'));
    assert.ok(start.includes(scope));
    const label = {list_models:'List of models', only_response:'Only response', tool_call:'Tool-call test', create_file:'Create a file'}[settings.mode];
    assert.ok(confirmation.message.includes(label));
    assert.ok(harness.summaries[0].includes(`Mode: ${label}`));
    assert.ok(start.includes(`Mode: ${label}`));
    if (settings.mode!=='list_models') {
      assert.match(confirmation.message, /consume tokens[\s\S]*permanently remove keys or upstreams even with no Tasks selected/);
      assert.match(confirmation.message, /Quota, daily\/weekly limits, rate limits, permission errors and timeouts are retained/);
    } else {
      assert.match(confirmation.message, /Unknown results are retained/);
      assert.match(confirmation.message, /without using generation tokens/);
      assert.doesNotMatch(confirmation.message, /consume tokens/);
    }
    assert.match(confirmation.message, settings.ignoreLimited ? /ignored without changes/ : /other credentials may still be checked/);
    assert.match(elements['test-modal-summary'].textContent, /1 complete: 1 valid/);
    assert.match(elements['test-modal-body'].children[0], /mock-upstream/);
    assert.equal(harness.refreshes, 1);
    assert.equal(harness.healthRefreshes, 1);
    assert.equal(context.upTestController, null);
    assert.equal(elements['test-run'].disabled, false);
    assert.equal(elements['test-options'].disabled, false);
    assert.equal(elements['test-cancel'].disabled, true);
    assert.equal(elements['test-response-mode'].disabled, false);
    assert.equal(elements['test-response-mode'].value, settings.mode);
    assert.equal(elements['test-include-disabled'].checked, settings.includeDisabled);
    assert.equal(elements['test-ignore-limited'].checked, settings.ignoreLimited);
    for (const id of ['test-delete', 'test-disable', 'test-hide']) {
      assert.equal(elements[id].checked, id === settings.task);
      assert.equal(elements[id].disabled, !!settings.task && id !== settings.task);
    }
  });
});
test('test-all waits for explicit confirmation and declining sends no request', async () => {
  const harness = testAllHarness();
  const {context, elements} = harness;
  let settle;
  context.uiConfirm = (message, options) => {
    harness.confirmations.push({message, options});
    return new Promise(resolve => { settle = resolve; });
  };
  const running = context.runAllUps();
  assert.equal(harness.confirmations.length, 1);
  assert.equal(harness.requests.length, 0);
  assert.equal(context.upTestController, null);
  assert.equal(elements['test-options'].disabled, false);
  settle(false);
  await running;
  assert.equal(harness.requests.length, 0);
  assert.equal(harness.summaries.length, 0);
  assert.equal(harness.refreshes, 0);
  assert.equal(elements['test-run'].disabled, false);
  assert.equal(elements['test-cancel'].disabled, true);
  assert.equal(elements['test-response-mode'].disabled, false);
});
test('test-all restores mode and task controls after stream errors or cancellation', async t => {
  for (const mode of ['list_models', 'tool_call']) for (const cancelled of [false, true]) await t.test(`mode=${mode}, cancelled=${cancelled}`, async () => {
    const harness = testAllHarness();
    const {context, elements} = harness;
    elements['test-response-mode'].value = mode;
    elements['test-disable'].checked = true;
    context.updateTestTasks();
    harness.readError = Object.assign(new Error('Mock stream failure'), {name:cancelled ? 'AbortError' : 'Error'});
    await context.runAllUps();
    assert.equal(harness.requests[0].options.signal.aborted, true);
    assert.match(elements['test-modal-summary'].textContent, cancelled ? /Run cancelled.*Uncommitted changes were discarded/ : /Mock stream failure/);
    assert.equal(harness.refreshes, 1);
    assert.equal(context.upTestController, null);
    assert.equal(elements['test-options'].disabled, false);
    assert.equal(elements['test-run'].disabled, false);
    assert.equal(elements['test-cancel'].disabled, true);
    assert.equal(elements['test-response-mode'].disabled, false);
    assert.equal(elements['test-response-mode'].value, mode);
    assert.equal(elements['test-disable'].checked, true);
    assert.equal(elements['test-delete'].disabled, true);
    assert.equal(elements['test-hide'].disabled, true);
  });
});
test('ignored limited upstreams are shown separately from inconclusive failures', async () => {
  const harness = testAllHarness();
  harness.events = [
    {type:'start', total:1, checks:{models:true, responses:false, mode:'list_models'}},
    {type:'result', completed:1, total:1, ignored_count:1, result:{id:'limited-upstream', valid:'ignored', ignored_limited:true, requests:0, key_total:2}},
    {type:'complete', total:1, ignored_count:1, requests:0, changed:0}
  ];
  await harness.context.runAllUps();
  assert.match(harness.elements['test-modal-body'].children[0], />Ignored<\/span>/);
  assert.match(harness.elements['test-modal-summary'].textContent, /0 not verified, 1 ignored due to limits/);
  assert.match(harness.elements['test-modal-summary'].textContent, /0 upstreams changed/);
});
test('model sampling is sent only for response modes and disabled for the catalog mode', async () => {
  for (const [mode, value, sent] of [['tool_call', '5', 5], ['only_response', '1', 1], ['create_file', '0', undefined], ['list_models', '8', undefined]]) {
    const harness = testAllHarness();
    const {context, elements} = harness;
    elements['test-response-mode'].value = mode;
    elements['test-max-models'].value = value;
    context.updateTestDebugOptions();
    assert.equal(elements['test-max-models'].disabled, mode === 'list_models');
    await context.runAllUps();
    const checks = JSON.parse(harness.requests[0].options.body).checks;
    assert.equal(checks.max_models, sent);
    if (sent) assert.match(harness.confirmations[0].message, new RegExp(`Only the best ${sent === 1 ? 'model family' : sent + ' model families'} per upstream`));
  }
});
test('rejected credentials, plan restrictions and commit conflicts are reported', async () => {
  const harness = testAllHarness();
  harness.elements['test-response-mode'].value = 'tool_call';
  harness.events = [
    {type:'start', total:2, checks:{models:false, responses:true, mode:'tool_call'}},
    {type:'result', completed:1, total:2, fail_count:1, result:{id:'dead-upstream', valid:'no', requests:4, valid_keys:0, key_total:2, rejected_keys:2, tested:0, succeeded:0, blocked:0, unknown:0, skipped:0}},
    {type:'result', completed:2, total:2, ok_count:1, fail_count:1, result:{id:'edited-upstream', valid:'yes', requests:9, valid_keys:1, key_total:1, limited_keys:0, tested:3, succeeded:2, blocked:0, unknown:0, skipped:0, restricted:1}},
    {type:'complete', total:2, ok_count:1, fail_count:1, requests:13, changed:1, rejected_keys:2, conflicts:[{id:'edited-upstream', reason:'upstream settings or credentials changed during the test; no change applied to this upstream'}]}
  ];
  await harness.context.runAllUps();
  const rows = harness.elements['test-modal-body'].children;
  assert.match(rows[1], /2 rejected by the provider/);
  assert.match(rows[0], /1 plan-restricted/);
  const summary = harness.elements['test-modal-summary'].textContent;
  assert.match(summary, /2 complete: 1 valid/);
  assert.match(summary, /2 credentials were explicitly rejected/);
  assert.match(summary, /1 upstream was edited or newly rate-limited during the run and left unchanged: edited-upstream/);
});
test('test-all rejects an incomplete stream and does not report successful completion', async () => {
  const harness = testAllHarness();
  harness.events = [{type:'start', total:1, checks:{responses:false}}];
  await harness.context.runAllUps();
  assert.match(harness.elements['test-modal-summary'].textContent, /Stream ended without completion/);
  assert.equal(harness.elements['test-response-mode'].disabled, false);
  assert.equal(harness.elements['test-options'].disabled, false);
  assert.equal(harness.context.upTestController, null);
  assert.equal(harness.healthRefreshes, 0);
});
test('one Add dialog switches single and batch fields and actions', () => {
  const elements = Object.fromEntries(['up-single-fields', 'up-batch-fields', 'up-save-btn', 'up-test-btn', 'up-import-btn'].map(id => [id, {}]));
  const context = {$: id => elements[id]};
  loadFunction('setUpAddMode', context);
  context.setUpAddMode('batch');
  assert.equal(elements['up-single-fields'].hidden, true);
  assert.equal(elements['up-import-btn'].hidden, false);
  context.setUpAddMode('single');
  assert.equal(elements['up-single-fields'].hidden, false);
  assert.equal(elements['up-import-btn'].hidden, true);
  assert.equal((html.match(/onclick="upModal\(\)">Add<\/button>/g) || []).length, 1);
  for (const obsolete of ['ups-test-results', 'ups-test-summary', 'ups-test-live-body', 'overlay-up-import']) assert.equal(html.includes(obsolete), false);
});
test('upstream keys use one numbered multiline editor', () => {
  assert.match(html, /<textarea id="u-keys"[^>]*rows="8"/);
  assert.doesNotMatch(html, /upstream-key-input|addUpstreamKey\(|removeUpstreamKey\(/);
  const elements = {'u-keys': {value: ''}};
  const context = {$: id => elements[id]};
  for (const name of ['formatUpstreamKeys', 'parseUpstreamKeys', 'renumberUpstreamKeys', 'renderUpstreamKeyInputs']) loadFunction(name, context);
  context.renderUpstreamKeyInputs(['sk-first', 'sk-second']);
  assert.equal(elements['u-keys'].value, 'sk-first # 1\nsk-second # 2');
  elements['u-keys'].value = '  sk-first # 1\r\nsk-second # 2\n\nsk-third#literal\n';
  assert.deepEqual(Array.from(context.parseUpstreamKeys(elements['u-keys'].value)), ['sk-first', 'sk-second', 'sk-third#literal']);
  context.renumberUpstreamKeys();
  assert.equal(elements['u-keys'].value, 'sk-first # 1\nsk-second # 2\nsk-third#literal # 3');
});
test('empty installation identifies the active settings file', () => {
  const elements = {'hdr-summary': {}, 'setup-notice': {}, 'setup-config-path': {}};
  const context = {
    $: id => elements[id], STATE: {upstreams: [], api_keys: [], proxies: {list: []}, config_path: 'C:\\sandbox\\config.json'}, currentView: 'dashboard',
    syncUsageVisibility:()=>{}, renderKeys:()=>{}, renderUps:()=>{}, renderCombos:()=>{}, fillSettings:()=>{}, renderDashboardModels:()=>{}, loadStats:async()=>{}, loadUsage:async()=>{}
  };
  loadFunction('renderAll', context);
  context.renderAll();
  assert.equal(elements['setup-notice'].hidden, false);
  assert.equal(elements['setup-config-path'].textContent, 'C:\\sandbox\\config.json');
  context.STATE.upstreams = [{id: 'up'}];
  context.renderAll();
  assert.equal(elements['setup-notice'].hidden, true);
});
test('the combos tab shows the model chain and refuses unusable combos', () => {
  for (const id of ['v-combos', 'combos-body', 'overlay-combo', 'combo-name', 'combo-models', 'combo-pick']) assert.ok(html.includes(`id="${id}"`), id);
  assert.match(html, /data-v="combos"/, 'combos is reachable from the menu');
  const elements = {'combos-body': {innerHTML: ''}};
  const esc = s => String(s ?? '').replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
  const context = {$: id => elements[id], esc, STATE: {combos: [{name: 'favourite', models: ['kimi-k3', 'glm-5.3', 'glm-5.3-flash']}]}};
  for (const name of ['renderCombos', 'comboModelList', 'comboProblem']) loadFunction(name, context);
  context.renderCombos();
  assert.match(elements['combos-body'].innerHTML, /favourite[\s\S]*kimi-k3[\s\S]*glm-5\.3[\s\S]*glm-5\.3-flash/, 'models keep their order');
  assert.match(elements['combos-body'].innerHTML, /delCombo\(&quot;favourite&quot;\)/, 'the name is escaped into the handler');
  context.STATE.combos = [];
  context.renderCombos();
  assert.match(elements['combos-body'].innerHTML, /No combos yet/);
  context.STATE.combos = [{name: '<img src=x>', models: ['<b>']}];
  context.renderCombos();
  assert.doesNotMatch(elements['combos-body'].innerHTML, /<img|<b>/, 'combo names and models are escaped');
  assert.deepEqual(Array.from(context.comboModelList(' kimi-k3 , glm-5.3 ,, ')), ['kimi-k3', 'glm-5.3']);
  assert.equal(context.comboProblem('favourite', ['kimi-k3']), '');
  for (const [name, models, want] of [['', ['m'], /name/], ['my combo', ['m'], /spaces/], ['favourite', [], /at least one/], ['favourite', ['Favourite'], /itself/]]) {
    assert.match(context.comboProblem(name, models), want);
  }
});
test('settings keep one control per job', () => {
  assert.doesNotMatch(html, /id="auto-models-discovery"|Enable auto models discovery|Periodic refresh is optional/);
  assert.equal((html.match(/id="md-enabled"/g) || []).length, 1);
  assert.doesNotMatch(html, /overlay-proxy-checker|openProxyCheckerModal|overlay-access/);
  for (const id of ['p-add', 'p-check-btn', 'p-add-btn']) assert.ok(html.includes(`id="${id}"`), id);
});
test('API key management is configured in API Keys, not duplicated in Settings', () => {
  for (const removed of [
    'key-management-status', 'key-management-token-generate', 'key-management-token-revoke',
    'key-management-token-value', 'key-management-permissions-save',
    'km-add-api-keys', 'km-change-aisense-config', '<legend>API key management</legend>',
  ]) assert.equal(html.includes(removed), false, 'removed settings control: ' + removed);
  for (const permission of [
    'add_api_keys', 'test_api_keys', 'delete_api_keys', 'view_api_keys',
    'create_aisense_api_keys', 'delete_aisense_api_keys',
    'view_aisense_api_keys', 'view_api_providers', 'create_api_providers',
    'delete_api_providers', 'change_aisense_config',
  ]) assert.ok(html.includes(`['${permission}'`), permission);
});
test('create API key dialog lets you select key for use or key for management', async () => {
  assert.match(html, /id="k-type-tabs"[\s\S]*data-type="use"[^>]*>Key for use<\/button>[\s\S]*data-type="management"[^>]*>Key for management<\/button>/);
  const permIds = [
    'k-perm-add-api-keys', 'k-perm-test-api-keys', 'k-perm-delete-api-keys', 'k-perm-view-api-keys',
    'k-perm-create-aisense-api-keys', 'k-perm-delete-aisense-api-keys', 'k-perm-view-aisense-api-keys',
    'k-perm-view-api-providers', 'k-perm-create-api-providers', 'k-perm-delete-api-providers',
    'k-perm-change-aisense-config',
  ];
  for (const id of permIds) assert.ok(html.includes(`id="${id}"`), id);

  const tabs = [
    {dataset:{type:'use'}, classList:{toggle(c,v){this[c]=v}}, attrs:{}, setAttribute(k,v){this.attrs[k]=v}},
    {dataset:{type:'management'}, classList:{toggle(c,v){this[c]=v}}, attrs:{}, setAttribute(k,v){this.attrs[k]=v}},
  ];
  const elements = Object.fromEntries([
    'k-id', 'k-type', 'k-type-row', 'k-type-readonly', 'k-name', 'k-use-fields', 'k-mgmt-fields',
    'k-mgmt-api-path', 'k-model-policy', 'k-models', 'k-rpm', 'k-rpd', 'k-tpd', 'k-enabled', 'keys-body',
    'keys-selected', 'keys-select-all', ...permIds,
  ].map(id => [id, {value:'', checked:false, hidden:false, textContent:'', innerHTML:''}]));
  elements['overlay-key'] = {querySelector: () => ({textContent:''})};
  let sentBody = null;
  const ctx = {
    $: id => elements[id],
    ADMIN_BASE_PATH: '/panel',
    document: {querySelectorAll: sel => sel === '#k-type-tabs button' ? tabs : []},
    KEY_MODAL_PERMISSION_FIELDS: [
      ['add_api_keys', 'k-perm-add-api-keys'], ['test_api_keys', 'k-perm-test-api-keys'],
      ['delete_api_keys', 'k-perm-delete-api-keys'], ['view_api_keys', 'k-perm-view-api-keys'],
      ['create_aisense_api_keys', 'k-perm-create-aisense-api-keys'], ['delete_aisense_api_keys', 'k-perm-delete-aisense-api-keys'],
      ['view_aisense_api_keys', 'k-perm-view-aisense-api-keys'], ['view_api_providers', 'k-perm-view-api-providers'],
      ['create_api_providers', 'k-perm-create-api-providers'], ['delete_api_providers', 'k-perm-delete-api-providers'],
      ['change_aisense_config', 'k-perm-change-aisense-config'],
    ],
    syncPolicyLabel: () => {},
    openModal: () => {},
    closeModal: () => {},
    toast: () => {},
    refreshState: async () => {},
    api: async (_route, opts) => { sentBody = JSON.parse(opts.body); return {ok:'saved', created:true, key:{key:'aisense_mgmt_test'}}; },
    selectedKeys: new Set(),
    revealedKeys: new Set(),
    keyFilterMode: 'all',
    editingKeySecret: '',
    editingKeyRevealed: false,
    syncKeyModalValue: () => {},
    STATE: {api_keys: [
      {id:'k1', name:'proxy-client', type:'use', key:'sk-1234567890abcdef', enabled:true, allowed_models:['*']},
      {id:'k2', name:'ops-bot', type:'management', key:'aisense_mgmt_1234567890abcdef', enabled:true, permissions:{view_api_providers:true, delete_api_providers:true}},
    ]},
    esc: s => String(s ?? ''),
    fmtTime: s => s,
    updateKeySelectionUI: () => {},
  };
  for (const fn of ['setKeyType', 'setAllKeyModalPermissions', 'readKeyModalPermissions', 'keyModal', 'saveKey', 'maskKeyShort', 'renderKeys']) {
    loadFunction(fn, ctx);
  }

  ctx.keyModal();
  assert.equal(elements['k-type'].value, 'use');
  assert.equal(elements['k-use-fields'].hidden, false);
  assert.equal(elements['k-mgmt-fields'].hidden, true);
  assert.equal(elements['k-type-row'].hidden, false);

  ctx.setKeyType('management');
  assert.equal(elements['k-type'].value, 'management');
  assert.equal(elements['k-use-fields'].hidden, true);
  assert.equal(elements['k-mgmt-fields'].hidden, false);
  assert.equal(elements['k-mgmt-api-path'].textContent, '/panel/api/v1');

  elements['k-name'].value = 'ci-manager';
  elements['k-perm-view-api-providers'].checked = true;
  elements['k-perm-delete-api-providers'].checked = true;
  await ctx.saveKey();
  assert.equal(sentBody.type, 'management');
  assert.equal(sentBody.permissions.view_api_providers, true);
  assert.equal(sentBody.permissions.delete_api_providers, true);
  assert.equal(sentBody.permissions.add_api_keys, false);
  assert.equal('allowed_models' in sentBody, false);

  ctx.renderKeys();
  assert.match(elements['keys-body'].innerHTML, /Management/);
  assert.match(elements['keys-body'].innerHTML, /2 permissions/);
  assert.match(elements['keys-body'].innerHTML, /aisense_mgmt_12345678…/);
  assert.match(elements['keys-body'].innerHTML, /toggleKeyReveal/);
  assert.match(elements['keys-body'].innerHTML, /proxy-client[\s\S]*Use[\s\S]*all models/);

  // Revealing a management key shows the full key value directly in the table.
  ctx.revealedKeys = new Set();
  ctx.keyFilterMode = 'all';
  loadFunction('toggleKeyReveal', ctx);
  loadFunction('setKeyFilter', ctx);
  ctx.toggleKeyReveal('k2');
  assert.match(elements['keys-body'].innerHTML, /aisense_mgmt_1234567890abcdef/);
  assert.match(elements['keys-body'].innerHTML, />hide<\/button>/);

  // Filtering to management keys hides use keys.
  ctx.setKeyFilter('management');
  assert.match(elements['keys-body'].innerHTML, /ops-bot/);
  assert.doesNotMatch(elements['keys-body'].innerHTML, /proxy-client/);
});
test('public model tier catalog is configurable and supports popular formats plus auto-best/auto-cheap/free', () => {
  for (const id of [
    'tier-catalog-enabled', 'tier-catalog-minutes', 'tier-catalog-sources',
    'tier-catalog-view-btn', 'tier-catalog-refresh-btn', 'overlay-tier-catalog',
    'tier-catalog-tabs', 'tier-catalog-format', 'tier-catalog-filter',
    'tier-catalog-body', 'tier-catalog-raw', 'keys-filter-tabs', 'k-value-row',
  ]) assert.ok(html.includes(`id="${id}"`), id);
  for (const fmt of ['table', 'json', 'litellm', 'openrouter', 'csv', 'tsv', 'markdown', 'text']) {
    assert.ok(html.includes(`<option value="${fmt}">`), 'format option ' + fmt);
  }
  for (const scope of ['public', 'auto-best', 'auto-cheap', 'free']) {
    assert.ok(html.includes(`data-scope="${scope}"`), 'tier scope ' + scope);
  }
});
test('both pages match the Gamesense folder Cobalt.min.css and main.tpl style', () => {
  for (const file of ['index.html', 'login.html']) {
    const text = fs.readFileSync(path.join(__dirname, file), 'utf8');
    assert.match(text, /fonts\.googleapis\.com\/css\?family=Raleway:900,400/, file + ' Raleway font');
    assert.match(text, /class="punwrap"/, file + ' punwrap');
    assert.match(text, /background-color:#151514/, file + ' body background');
    assert.match(text, /\.pun \.box\{[^}]*background-color:#272726/, file + ' box surface');
    assert.match(text, /#brdmenu\{[^}]*background-color:#353534/, file + ' brdmenu');
    assert.match(text, /\.pun h2\{[^}]*background-color:#353534/, file + ' h2 bar');
    assert.match(text, /#brdtitle h1\{[^}]*font-family:Raleway,Verdana/, file + ' title font');
    assert.match(text, /id="brdfooter"/, file + ' footer');
    assert.doesNotMatch(text, /class="gs-navbar"/, file + ' no extra gs-navbar');
  }
  assert.match(html, /border-bottom:2px solid #95b806/, 'table header 2px lime accent');
  assert.match(html, /class="usergroup-1"/, 'admin usergroup color');
});
