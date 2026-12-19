'use strict';
// Offline checks only: no browser, live server, credentials or upstream calls.
const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');
const {test} = require('node:test');
const html = fs.readFileSync(path.join(__dirname, 'admin.html'), 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];
const helpers = script.slice(script.indexOf('function setSelectOptions('), script.indexOf('function fillTestKeys('));
function context(config = {}) {
  const elements = new Map();
  function select() {
    return {value: '', options: [], disabled: false, textContent: '', replaceChildren() { this.options = []; this.value = ''; }, add(o) { this.options.push(o); if (this.options.length === 1) this.value = o.value; }};
  }
  const ctx = vm.createContext({
    Option: function(label, value) { this.label = label; this.value = value; },
    $: id => { if (!elements.has(id)) elements.set(id, select()); return elements.get(id); },
    api: async route => route === '/config' ? config : {data: []},
    fetch: () => { throw new Error('Network forbidden in catalog tests'); },
    keys: [], upscaleBusy: false, upscaleConfig: null, fillTestKeys() {},
  });
  vm.runInContext(helpers, ctx);
  return ctx;
}
function models(config) { return JSON.parse(JSON.stringify(context(config).configuredModels(config))); }
const legacy = {default_model: 'z-image-turbo', async_edit_models: ['Qwen-Image-Edit-2511'], upscale_models: ['Real-ESRGAN'], model_map: {draw: 'z-image-turbo', edit: 'Qwen-Image-Edit-2511', enlarge: 'Real-ESRGAN'}};
const catalog = [
  {id: 'arbitrary-draw', upstream_model: 'unknown-vendor', enabled: true, capabilities: ['generation'], max_output_side: 2048},
  {id: 'arbitrary-scale', upstream_model: 'unknown-scaler', enabled: true, capabilities: ['edits', 'upscaling'], max_output_side: 4096},
  {id: 'Qwen-edit', enabled: true, capabilities: ['edits']},
  {id: 'disabled', enabled: false, capabilities: ['generation', 'upscaling']},
];
test('all embedded JavaScript and inline handlers parse', () => {
  new vm.Script(script, {filename: 'admin.html'});
  for (const match of html.slice(0, html.indexOf('<script>')).matchAll(/\son(?:click|change|keydown)="([^"]*)"/g)) {
    new vm.Script('(function(event){' + match[1].replaceAll('&amp;', '&').replaceAll('&lt;', '<').replaceAll('&gt;', '>').replaceAll('&quot;', '"') + '})');
  }
});
test('catalog is authoritative over legacy names and accepts new model names', () => {
  assert.deepEqual(models({...legacy, model_catalog: catalog}), {generation: ['arbitrary-draw'], edits: ['arbitrary-scale', 'Qwen-edit'], upscaling: ['arbitrary-scale']});
});
test('an empty catalog never falls back to configured legacy names', () => {
  assert.deepEqual(models({...legacy, model_catalog: []}), {generation: [], edits: [], upscaling: []});
});
test('capability names, not model names, determine each menu', () => {
  assert.deepEqual(models({model_catalog: [{id: 'Real-ESRGAN', enabled: true, capabilities: ['generation']}, {id: 'z-image-turbo', enabled: true, capabilities: ['upscaling']}]}), {generation: ['Real-ESRGAN'], edits: [], upscaling: ['z-image-turbo']});
});
test('disabled, malformed and unadvertised capability entries stay out', () => {
  assert.deepEqual(models({model_catalog: [null, {}, {id: 'no-caps', enabled: true}, {id: '', enabled: true, capabilities: ['generation']}, {id: 'truthy-not-bool', enabled: 1, capabilities: ['generation']}, {id: 'edits-only', enabled: true, capabilities: ['edits']}]}), {generation: [], edits: ['edits-only'], upscaling: []});
});
test('catalog preserves order and deduplicates selected ids', () => {
  assert.deepEqual(models({model_catalog: [catalog[0], catalog[0], {...catalog[0], id: 'second'}]}).generation, ['arbitrary-draw', 'second']);
});
test('model labels use authoritative catalog targets without following map chains', () => {
  const c = {...legacy, model_catalog: catalog};
  assert.equal(context(c).modelTarget(c, 'arbitrary-scale'), 'unknown-scaler');
  assert.equal(context(c).modelTarget(c, 'enlarge'), 'enlarge');
});
test('older backends retain legacy generation and upscale selection', () => {
  assert.deepEqual(models(legacy), {generation: ['z-image-turbo', 'draw'], edits: ['Qwen-Image-Edit-2511', 'edit'], upscaling: ['Real-ESRGAN', 'enlarge']});
  assert.deepEqual(models({...legacy, upscale_models: []}).upscaling, []);
  assert.equal(context().modelTarget({model_map: {a: 'b', b: 'c'}}, 'a'), 'b');
});
test('menu selection survives refresh only while still advertised', () => {
  const ctx = context(), el = ctx.$('#test');
  ctx.setSelectOptions(el, [{value: 'one'}, {value: 'two'}], 'empty'); el.value = 'two';
  ctx.setSelectOptions(el, [{value: 'two'}, {value: 'three'}], 'empty'); assert.equal(el.value, 'two');
  ctx.setSelectOptions(el, [], 'empty'); assert.equal(el.value, ''); assert.equal(el.options[0].label, 'empty');
});
test('generation and upscale loaders populate independent catalog menus offline', async () => {
  const c = {...legacy, model_catalog: catalog, upscale_max_side: 4096};
  const ctx = context(c);
  vm.runInContext(script.slice(script.indexOf('async function loadPlay('), script.indexOf('async function editTest(')), ctx);
  vm.runInContext(script.slice(script.indexOf('async function loadEditTest('), script.indexOf('async function editTest(')), ctx);
  vm.runInContext(script.slice(script.indexOf('function upscaleBounds('), script.indexOf('function resetUpscaleInput(')), ctx);
  await ctx.loadPlay(); await ctx.loadEditTest(); await ctx.loadUpscale();
  assert.equal(ctx.$('#pModel').options[0].value, 'arbitrary-draw');
  assert.equal(ctx.$('#eModel').options[0].value, 'arbitrary-scale');
  assert.equal(ctx.$('#eModel').options.length, 2);
  assert.equal(ctx.$('#uModel').options[0].value, 'arbitrary-scale');
  assert.equal(ctx.$('#uModel').options[0].label, 'arbitrary-scale → unknown-scaler');
  assert.equal(ctx.$('#uBtn').disabled, false);
});
test('legacy config populates edit tester models without a catalog', async () => {
  const ctx = context(legacy);
  vm.runInContext(script.slice(script.indexOf('async function loadEditTest('), script.indexOf('async function editTest(')), ctx);
  await ctx.loadEditTest();
  assert.deepEqual(Array.from(ctx.$('#eModel').options, o => o.value), ['Qwen-Image-Edit-2511', 'edit']);
  assert.equal(ctx.$('#eBtn').disabled, false);
});
test('empty catalog disables upscale submission without restoring fallback models', async () => {
  const ctx = context({...legacy, model_catalog: []});
  vm.runInContext(script.slice(script.indexOf('function upscaleBounds('), script.indexOf('function resetUpscaleInput(')), ctx);
  await ctx.loadUpscale();
  assert.equal(ctx.$('#uModel').value, ''); assert.equal(ctx.$('#uBtn').disabled, true);
});