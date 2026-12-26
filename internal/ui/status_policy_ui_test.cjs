const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const path = require('node:path');
const html = fs.readFileSync(path.join(__dirname, 'index.html'), 'utf8');
function load(name, ctx) {
  let start = html.indexOf(`function ${name}(`);
  assert.notEqual(start, -1, name);
  if (html.slice(start - 6, start) === 'async ') start -= 6;
  const end = html.indexOf('\n}', start) + 2;
  vm.runInNewContext(html.slice(start, end), ctx);
}
function elements() {
  return new Proxy({}, {get(target, id) {
    assert.ok(!String(id).startsWith('fo-'), 'obsolete Failover control read: ' + String(id));
    return target[id] ||= {value:'', checked:false, textContent:'', reportValidity:()=>true};
  }});
}
test('settings saves response-routing time limits', async () => {
  assert.doesNotMatch(html, /id="fo-|STATE\.failover|onFoModeChange|<legend>Failover<\/legend>/);
  const els = elements();
  const routing = {response_start_timeout_seconds:35, request_start_timeout_seconds:90, upstream_cache_ttl_hours:12, sticky_upstream_ttl_hours:8, parallel_upstreams:3, parallel_delay_ms:600, remove_invalid_keys:true};
  const ctx = {$:id=>els[id], STATE:{server:{admin:{}}, usage:{}, routing, model_discovery:{enabled:false}, auto_models_discovery:true}, renderProxies:()=>{}, renderVariantList:()=>{}, getVariantSettings:()=>({}), readTierIgnoredModels:()=>[], refreshState:async()=>{}, toast:()=>{}, toggleProxySettings:()=>{}, setProxyMode:()=>{}, proxyTab:'private', readProxySettings:()=>({})};
  for(const name of ['routingNumberFields', 'fillRouting', 'readRoutingConfig', 'fillSettings', 'normalizeAdminBasePath']) load(name, ctx);
  ctx.fillSettings();
  let sent;
  ctx.api = async (route, opts) => { assert.equal(route, 'settings'); sent=JSON.parse(opts.body); return {ok:'saved'}; };
  const start = html.indexOf("$('save-settings').onclick = async () => {");
  const end = html.indexOf('\n};', start) + 3;
  vm.runInNewContext(html.slice(start, end), ctx);
  await els['save-settings'].onclick();
  assert.ok(sent, 'settings handler submitted');
  assert.equal('failover' in sent, false);
  assert.deepEqual(sent.routing, routing);
  els['routing-remove-invalid-keys'].checked = false;
  assert.equal(ctx.readRoutingConfig().remove_invalid_keys, false, 'cleanup can be disabled');
  // The old auto-discovery switch is folded into the one "refresh model lists" option.
  assert.equal(els['md-enabled'].checked, true);
  assert.equal(sent.model_discovery.enabled, true);
  assert.equal('auto_models_discovery' in sent, false, 'legacy discovery field is omitted');
});

function upstreamsContext(els) {
  const states = {a:'available', b:'ready', c:'degraded', d:'unavailable', e:'disabled'};
  const ctx = {
    $:id=>els[id], STATE:{upstreams:Object.keys(states).map(id=>({id, enabled:id!=='e', base_url:'https://example.invalid', models:['model'], api_keys:['sk-first-key', 'sk-second-key']}))},
    UPSTREAM_HEALTH:Object.fromEntries(Object.entries(states).map(([id,status])=>[id,{id,status,status_reason:'<img src=x onerror=alert(1)>'}])),
    UPSTREAM_HEALTH_ERROR:false, UPSTREAM_HEALTH_LOADING:false, selectedUpstreams:new Set(), UP_OPEN_KEYS:new Set(), UP_OPEN_MODELS:new Set(),
    getProxyTag:()=>'', maskKeyShort:k=>String(k).slice(0, 9), fmtTime:x=>x, updateUpSelectionUI:()=>{}, initUpstreamDrag:()=>{},
    esc:s=>String(s??'').replace(/[&<>"']/g,c=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]))
  };
  for(const name of ['upProto', 'protoIcon', 'upstreamHealthView', 'fmtTimeLeft', 'upstreamTimingLines', 'upKeysDetail', 'upModelsDetail', 'renderUps']) load(name, ctx);
  return ctx;
}

test('upstream status labels distinguish eligibility from verified health and escape details', () => {
  const els = elements();
  const ctx = upstreamsContext(els);
  ctx.renderUps();
  const output=els['ups-body'].innerHTML;
  for(const label of ['Available','Ready','Degraded','Unavailable','Disabled']) assert.ok(output.includes(label),label);
  assert.ok(output.includes('no model response has been confirmed yet'));
  assert.doesNotMatch(output, /[\u0400-\u04FF]/, 'panel is English only');
  assert.equal(output.includes('<img'),false,'escaped server detail');
  assert.ok(output.includes('&lt;img'));
  assert.equal(ctx.upstreamHealthView(ctx.STATE.upstreams[1]).className,'warn','ready is not proven green');
  ctx.UPSTREAM_HEALTH_ERROR=true;
  assert.equal(ctx.upstreamHealthView(ctx.STATE.upstreams[0]).label,'No data','poll failure is not a health result');
  assert.equal(ctx.upstreamHealthView(ctx.STATE.upstreams[4]).label,'Disabled');
});

test('response timing is shown for each model and provider text is escaped', () => {
  const els = elements(), ctx = upstreamsContext(els);
  ctx.UPSTREAM_HEALTH.a = {id:'a', status:'available', keys:[{index:0},{index:1,blocked_models:2}],
    model_timings:{'<model>':{start_ms:321, action_ms:1000, reasoning_ms:679, samples:3}}};
  ctx.renderUps();
  let output=els['ups-body'].innerHTML;
  assert.match(output,/Model &lt;model&gt;/);
  assert.match(output,/first output 321ms; reasoning wait 679ms; 3 samples/);
  assert.match(output,/API key 2/);
  assert.doesNotMatch(output,/<model>/);
  ctx.UP_OPEN_KEYS.add('a');
  ctx.renderUps();
  output=els['ups-body'].innerHTML;
  assert.match(output,/class="up-scope">API key 1/);
  assert.match(output,/class="health-on">Ready/);
});

test('routing rejects invalid or blank numeric fields and preserves zero total timeout', () => {
  const els=elements(),ctx={$:id=>els[id],STATE:{routing:{request_start_timeout_seconds:0}}};
  for(const name of ['routingNumberFields','fillRouting','readRoutingConfig']) load(name,ctx);
  ctx.fillRouting();
  assert.equal(ctx.readRoutingConfig().request_start_timeout_seconds,0);
  for(const value of ['',-1,1.5,601]){
    els['routing-search-timeout'].value=value;
    assert.throws(()=>ctx.readRoutingConfig(),/whole number/);
  }
});

test('health polling exposes API failures without erasing the last snapshot and recovers', async () => {
  const ctx={UPSTREAM_HEALTH:{a:{id:'a',status:'available'}}, UPSTREAM_HEALTH_ERROR:false, UPSTREAM_HEALTH_LOADING:false,
    UPSTREAM_HEALTH_RECEIVED:false, UPSTREAM_HEALTH_SIGNATURE:'', currentView:'upstreams', renderUps:()=>{}, AbortSignal, api:async()=>({error:'HTTP 500'})};
  load('refreshUpstreamHealth',ctx);
  await ctx.refreshUpstreamHealth();
  assert.equal(ctx.UPSTREAM_HEALTH_ERROR,true);
  assert.equal(ctx.UPSTREAM_HEALTH.a.status,'available');
  assert.equal(ctx.UPSTREAM_HEALTH_LOADING,false);
  ctx.api=async()=>({upstreams:[{id:'a',status:'ready'}]});
  await ctx.refreshUpstreamHealth();
  assert.equal(ctx.UPSTREAM_HEALTH_ERROR,false);
  assert.equal(ctx.UPSTREAM_HEALTH_RECEIVED,true);
  assert.equal(ctx.UPSTREAM_HEALTH.a.status,'ready');
  ctx.api=async()=>{throw Error('offline');};
  await ctx.refreshUpstreamHealth();
  assert.equal(ctx.UPSTREAM_HEALTH_ERROR,true);
  assert.equal(ctx.UPSTREAM_HEALTH.a.status,'ready');
});

test('health polling does not overlap requests', async () => {
  let resolve, calls=0;
  const response=new Promise(r=>{resolve=r;});
  const ctx={UPSTREAM_HEALTH:{}, UPSTREAM_HEALTH_ERROR:false, UPSTREAM_HEALTH_LOADING:false, UPSTREAM_HEALTH_RECEIVED:false,
    UPSTREAM_HEALTH_SIGNATURE:'', currentView:'upstreams', renderUps:()=>{}, AbortSignal, api:()=>{calls++; return response;}};
  load('refreshUpstreamHealth',ctx);
  const first=ctx.refreshUpstreamHealth();
  const second=ctx.refreshUpstreamHealth();
  assert.equal(calls,1);
  resolve({upstreams:[]});
  await Promise.all([first,second]);
  assert.equal(ctx.UPSTREAM_HEALTH_LOADING,false);
});

test('health polling re-renders only on a change or while a countdown runs', async () => {
  let renders = 0;
  const ctx={UPSTREAM_HEALTH:{}, UPSTREAM_HEALTH_ERROR:false, UPSTREAM_HEALTH_LOADING:false, UPSTREAM_HEALTH_RECEIVED:false,
    UPSTREAM_HEALTH_SIGNATURE:'', currentView:'upstreams', renderUps:()=>{renders++;}, AbortSignal, api:async()=>({upstreams:[{id:'a',status:'ready'}]})};
  load('refreshUpstreamHealth',ctx);
  await ctx.refreshUpstreamHealth();
  await ctx.refreshUpstreamHealth();
  assert.equal(renders,1,'unchanged health does not rebuild the table');
  ctx.api=async()=>({upstreams:[{id:'a',status:'degraded',cooldown_until:'2999-01-01T00:00:00Z'}]});
  await ctx.refreshUpstreamHealth();
  await ctx.refreshUpstreamHealth();
  assert.equal(renders,3,'a running cooldown keeps its countdown fresh');
});
