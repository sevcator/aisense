const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const path = require('node:path');
const html = fs.readFileSync(path.join(__dirname, 'index.html'), 'utf8');
function load(name, ctx) {
  const start = html.indexOf(`function ${name}(`);
  assert.notEqual(start, -1, name);
  const end = html.indexOf('\n}', start) + 2;
  vm.runInNewContext(html.slice(start, end), ctx);
}
function context(ignored = []) {
  const els = new Proxy({}, {get(target, id) {
    return target[id] ||= {value:'', checked:false, textContent:'', reportValidity:()=>true};
  }});
  const ctx = {
    $:id=>els[id], STATE:{server:{admin:{}}, usage:{}, models:{tier_ignored_models:ignored}},
    fillRouting:()=>{}, toggleProxySettings:()=>{},
    setProxyMode:()=>{}, proxyTab:'private', renderProxies:()=>{}, toast:()=>{},
    readProxySettings:()=>({}), readRoutingConfig:()=>({}), refreshState:async()=>{},
  };
  for (const name of ['fillSettings', 'readTierIgnoredModels', 'normalizeAdminBasePath']) load(name, ctx);
  return {ctx, els};
}

test('tier ignore settings load existing wildcard patterns', () => {
  const {ctx, els} = context(['gpt-oss-*', 'glm-5.3']);
  assert.ok(html.includes('id="tier-ignored-models"'));
  ctx.fillSettings();
  assert.equal(els['tier-ignored-models'].value, 'gpt-oss-*\nglm-5.3');
  delete ctx.STATE.models;
  ctx.fillSettings();
  assert.equal(els['tier-ignored-models'].value, '');
  assert.equal(els['tier-agent-filter'].checked, true, 'strict filter defaults on');
});

test('tier ignore settings trim lines and allow clearing', () => {
  const {ctx, els} = context();
  els['tier-ignored-models'].value = '  gpt-oss-* \r\n\r\n openai/glm-5.3 \n ';
  assert.deepEqual(Array.from(ctx.readTierIgnoredModels()), ['gpt-oss-*', 'openai/glm-5.3']);
  els['tier-ignored-models'].value = ' \r\n';
  assert.deepEqual(Array.from(ctx.readTierIgnoredModels()), []);
});

test('settings submits tier exclusions alongside variant settings', async () => {
  const {ctx, els} = context(['gpt-oss-*']);
  ctx.fillSettings();
  let sent;
  ctx.api = async (route, opts) => {
    assert.equal(route, 'settings');
    sent = JSON.parse(opts.body);
    return {ok:'saved'};
  };
  const start = html.indexOf("$('save-settings').onclick = async () => {");
  const end = html.indexOf('\n};', start) + 3;
  vm.runInNewContext(html.slice(start, end), ctx);
  await els['save-settings'].onclick();
  assert.deepEqual(sent.models.tier_ignored_models, ['gpt-oss-*']);
  assert.equal(sent.models.automatic_variants, false);
  assert.equal(sent.models.tier_agent_filter, true);
  assert.deepEqual(sent.models.tier_agent_allow_models, []);
  els['tier-ignored-models'].value = '';
  await els['save-settings'].onclick();
  assert.deepEqual(sent.models.tier_ignored_models, []);
});

test('agent filter toggle and manual admissions load and save', async () => {
  const {ctx, els} = context();
  ctx.STATE.models.tier_agent_filter = false;
  ctx.STATE.models.tier_agent_allow_models = ['my-coder*'];
  ctx.fillSettings();
  assert.equal(els['tier-agent-filter'].checked, false);
  assert.equal(els['tier-agent-allow-models'].value, 'my-coder*');
  let sent;
  ctx.api = async (route, opts) => { sent=JSON.parse(opts.body); return {ok:'saved'}; };
  const start = html.indexOf("$('save-settings').onclick = async () => {");
  const end = html.indexOf('\n};', start) + 3;
  vm.runInNewContext(html.slice(start, end), ctx);
  els['tier-agent-allow-models'].value = ' my-coder* \r\n\r\n other-coder ';
  await els['save-settings'].onclick();
  assert.equal(sent.models.tier_agent_filter, false);
  assert.deepEqual(sent.models.tier_agent_allow_models, ['my-coder*', 'other-coder']);
});

test('automatic variants toggle is rendered as the only option in Model variants, loads and saves cleanly', async () => {
  assert.ok(html.includes('id="automatic-variants"'));
  assert.ok(html.includes('Automatically switch to another model variants'));
  assert.doesNotMatch(html, /id="variant-text-match"|id="variant-list"|id="variant-count"|Minimum text match \(%\)/);
  const {ctx, els} = context();
  els['automatic-variants'] = {checked: false};
  ctx.STATE.models.automatic_variants = true;
  ctx.fillSettings();
  assert.equal(els['automatic-variants'].checked, true);
  let sent;
  ctx.api = async (route, opts) => { sent = JSON.parse(opts.body); return {ok: 'saved'}; };
  const start = html.indexOf("$('save-settings').onclick = async () => {");
  const end = html.indexOf('\n};', start) + 3;
  vm.runInNewContext(html.slice(start, end), ctx);
  await els['save-settings'].onclick();
  assert.equal(sent.models.automatic_variants, true);
  els['automatic-variants'].checked = false;
  await els['save-settings'].onclick();
  assert.equal(sent.models.automatic_variants, false);
});
