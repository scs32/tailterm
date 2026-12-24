// Acceptance for wi_72084e89ad88fd3f revision 2, work order #1294, and
// (memory=1) for bug wi_faa1b0c32280253c, work order #56816: the list in
// memory across tab switches, hidden changes reads, and paged changes.
// Uses only an in-memory client and disposable browser contexts.
import { chromium, webkit } from "@playwright/test";
import { createServer } from "vite";
import { viteCacheDir } from "./vite-cache.mjs";
import assert from "node:assert/strict";

const expectReplacementBaseline =
  process.env.WORK_ITEMS_SCROLL_REPLACEMENT_BASELINE === "1";

const html = `<!doctype html><html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<link rel="stylesheet" href="/client/style.css">
<link rel="stylesheet" href="/client/work-items.css">
<style>
html,body{height:100%;margin:0} body{padding:20px;box-sizing:border-box}
#mode-view{display:flex;height:640px;overflow:hidden}
</style></head><body><main id="mode-view"></main><dialog id="dialog"></dialog>
<p id="notice"></p><script type="module">
import {createWorkItemsView} from '/client/work-items-view.js';
const kind=new URLSearchParams(location.search).get('kind')||'bug';
// cursor=1: pages carry a change cursor and listWorkItemChanges answers from
// a change log (bug wi_c83e8ef138265cf9).
const params=new URLSearchParams(location.search);
// memory=1: cursor mode with a paged changes read as the hub answers it
// (limit, more), a short hidden follow interval, and count items per kind.
const memoryMode=params.get('memory')==='1';
const cursorMode=params.get('cursor')==='1'||memoryMode;
const count=Number(params.get('count')||0);
const tasks=[
  {id:'tsk_alpha',name:'Alpha project',goal:'Primary scroll fixture',status:'open',orchestrator:'lead'},
  {id:'tsk_beta',name:'Beta project',goal:'Secondary scroll fixture',status:'open',orchestrator:'lead'},
];
const item=(index,status='open',prefix='Current')=>({
  id:'wi_'+kind+'_'+String(index).padStart(3,'0'),
  taskId:index%2?'tsk_alpha':'tsk_beta',kind,
  title:prefix+' '+kind+' '+index+' '+'reading anchor '.repeat((index%3)+1),
  description:'Isolated fixture record',status,priority:index%4===0?'high':'normal',revision:2,
});
const state={items:(count?Array.from({length:count},(_,index)=>item(index+1)):[...Array.from({length:52},(_,index)=>item(index+1)),...Array.from({length:8},(_,index)=>item(index+101,'done'))]).map((entry,index)=>({...entry,seq:index+1})),listCalls:[],changeCalls:[],changeSeq:0,changeLog:[],
  // Memory-mode switches: reset answers reset; stuck names more without
  // moving; legacy ignores limit (an older hub); gate holds the next changes
  // read until released. noCursor names no cursor (an older hub still);
  // pageGate holds every list page after the first.
  reset:false,stuck:false,legacy:false,gate:null,noCursor:false,pageGate:null,subscribes:0,stops:0};
let notify=()=>{};
const pagedChanges=({since,limit})=>{
  const after=Number(String(since).split('.')[0]);
  if(state.reset||after>state.changeSeq)return {items:[],next:0,cursor:state.changeSeq+'.0',reset:true};
  if(state.stuck)return {items:[],next:0,cursor:since,changes:true,more:true};
  const room=state.legacy||!limit?Infinity:Math.min(200,limit),ids=new Set();
  let upto=state.changeSeq;
  for(const entry of state.changeLog){
    if(entry.seq<=after||ids.has(entry.id))continue;
    if(ids.size===room){upto=entry.seq-1;break}
    ids.add(entry.id);
  }
  if(state.legacy&&ids.size>200)return {items:[],next:0,cursor:state.changeSeq+'.0',reset:true};
  return {items:state.items.filter(entry=>ids.has(entry.id)).map(entry=>({...entry})),next:0,cursor:upto+'.0',changes:true,...(!state.legacy&&upto<state.changeSeq?{more:true}:{})};
};
const client={
  async listTasks(){return tasks.map(task=>({...task}))},
  async listWorkItems(query){
    state.listCalls.push({...query});
    const filtered=state.items.filter(entry=>entry.kind===query.kind&&(!query.taskId||entry.taskId===query.taskId)&&(!query.status||entry.status===query.status));
    if(state.pageGate&&query.after)await state.pageGate;
    const start=Number(query.after)||0,end=Math.min(start+14,filtered.length);
    return {items:filtered.slice(start,end).map(entry=>({...entry})),next:end<filtered.length?end:0,...(cursorMode&&!state.noCursor?{cursor:state.changeSeq+'.0'}:{})};
  },
  ...(memoryMode?{async listWorkItemChanges(query){
    state.changeCalls.push({since:query.since,limit:query.limit,at:performance.now()});
    if(state.gate)await state.gate;
    return pagedChanges(query);
  }}:cursorMode?{async listWorkItemChanges({since}){
    state.changeCalls.push(since);
    const after=Number(String(since).split('.')[0]),ids=new Set(state.changeLog.filter(entry=>entry.seq>after).map(entry=>entry.id));
    return {items:state.items.filter(entry=>ids.has(entry.id)).map(entry=>({...entry})),next:0,cursor:state.changeSeq+'.0',changes:true};
  }}:{}),
  async listWorkItemRevisions(_taskId,itemId){const entry=state.items.find(candidate=>candidate.id===itemId);return {revisions:[{...entry,changeKind:'created',updatedAt:'2026-09-09T12:00:00Z',provenance:'native'}],nextAfter:0}},
  async listWorkItemHistoryGaps(){return {gaps:[],nextAfter:0}},
  async listWorkItemMessages(){return {links:[],nextAfter:0}},
  subscribe(_scope,callback){state.subscribes++;notify=callback;return {stop(){state.stops++;notify=()=>{}}}},cacheStatus(){return {label:'Fixture current'}},
};
let currentClient=client;
const dialogNode=document.querySelector('#dialog');
const closeDialog=()=>{dialogNode.close();dialogNode.replaceChildren()};
const dialog=(title,body)=>{if(dialogNode.open)dialogNode.close();dialogNode.innerHTML='<h2>'+title+'</h2>'+body;dialogNode.showModal()};
const root=document.querySelector('#mode-view');
const view=createWorkItemsView({kind,client:()=>currentClient,dialog,closeDialog,notice:text=>document.querySelector('#notice').textContent=text,configure(){},openBoard(){},hiddenFollowMs:Number(params.get('hidden')||300)});
view.mount(root);await view.show();
const main=()=>document.querySelector('.work-items-main');
const rows=()=>[...document.querySelectorAll('[data-work-item]')];
const filteredCount=()=>state.items.filter(entry=>entry.kind===kind&&(!document.querySelector('[data-items-project]')?.value||entry.taskId===document.querySelector('[data-items-project]').value)&&(!document.querySelector('[data-items-status]')?.value||entry.status===document.querySelector('[data-items-status]').value)).length;
const viewport=()=>{const container=main(),bounds=container.getBoundingClientRect(),visible=rows().find(row=>row.getBoundingClientRect().bottom>bounds.top),rect=visible?.getBoundingClientRect();return {id:visible?.dataset.workItem||'',top:rect?rect.top-bounds.top:0,scrollTop:container.scrollTop,scrollHeight:container.scrollHeight,clientHeight:container.clientHeight,rowCount:rows().length,stateCount:filteredCount(),status:document.querySelector('[data-items-status]')?.value||'',project:document.querySelector('[data-items-project]')?.value||'',focused:document.activeElement?.dataset?.viewControl||document.activeElement?.dataset?.itemEdit||document.activeElement?.tagName||''}};
const place=(id,top=-10)=>{const container=main(),row=document.querySelector('[data-work-item="'+id+'"]'),bounds=container.getBoundingClientRect(),rect=row.getBoundingClientRect();container.scrollTop+=rect.top-bounds.top-top;return viewport()};
let watchedMain=null,watchedFocus=null;
const watchScroll=()=>{watchedMain=main();watchedFocus=document.activeElement;return scrollWatch()};
const scrollWatch=()=>({sameMain:watchedMain===main(),mainConnected:Boolean(watchedMain?.isConnected),watchedScrollTop:watchedMain?.scrollTop||0,sameFocus:watchedFocus===document.activeElement,focusConnected:Boolean(watchedFocus?.isConnected),...viewport()});
window.qa={state,view,viewport,place,watchScroll,scrollWatch,
  focusVisible(){const row=document.querySelector('[data-work-item="'+viewport().id+'"]'),control=row?.querySelector('[data-item-edit]');control?.focus();return viewport()},
  async prepend(){state.items.unshift(item(900+state.items.length,'open','Newest incoming with extra height'));await view.reload()},
  smoothScroll(distance=560){const watched=watchScroll();watchedMain.scrollBy({top:distance,behavior:'smooth'});return watched},
  moveWatched(distance=120){watchedMain.scrollTop+=distance;return viewport()},
  resetCalls(){state.listCalls=[]},
  // Lengthens the title of a row above the reading anchor and announces it.
  // A tab switch as main.js makes it: hide, then another view owns the root.
  hide(){view.hide();root.replaceChildren();root.innerHTML='<p id="other-view">Another tab</p>';window.mutations=0;window.watch?.disconnect();window.watch=new MutationObserver(list=>window.mutations+=list.length);window.watch.observe(root,{childList:true,subtree:true,attributes:true,characterData:true})},
  // Returns what the first frame shows, before the view's first await ends.
  async show(){window.watch?.disconnect();root.replaceChildren();view.mount(root);const listCalls=state.listCalls.length,changeCalls=state.changeCalls.length;const shown=view.show();const first={rows:rows().length,shell:Boolean(document.querySelector('[data-view-shell]')),loading:/Loading/.test(document.querySelector('[data-items-search-status]')?.textContent||''),titles:Object.fromEntries(rows().map(row=>[row.dataset.workItem,row.querySelector('[data-item-edit]').textContent]))};await shown;return {...first,listCalls:state.listCalls.length-listCalls,changeCalls:state.changeCalls.length-changeCalls}},
  // Changes n items (from the first) and sends one work_item_updated notice.
  change(n,prefix='Changed'){for(const entry of state.items.slice(0,n)){entry.title=prefix+' '+entry.id;entry.revision++;state.changeLog.push({seq:++state.changeSeq,id:entry.id})}notify([{kind:'work_item_updated',taskId:'tsk_alpha',data:{}}],0)},
  notifyNeutral(){notify([{kind:'message',taskId:'tsk_alpha'}],0)},
  titles(){return Object.fromEntries(rows().map(row=>[row.dataset.workItem,row.querySelector('[data-item-edit]').textContent]))},
  swapClient(){currentClient={...client}},
  hold(){let release;state.gate=new Promise(resolve=>release=resolve);window.release=()=>{state.gate=null;release()}},
  holdPages(){let release;state.pageGate=new Promise(resolve=>release=resolve);window.releasePages=()=>{state.pageGate=null;release()}},
  changeAbove(id){const entry=state.items.find(candidate=>candidate.id===id);entry.title='Changed above the anchor with a much longer title '+'that wraps onto more lines '.repeat(4);entry.revision++;state.changeLog.push({seq:++state.changeSeq,id});notify([{kind:'work_item_updated',taskId:entry.taskId,data:{itemId:id,revision:entry.revision}}],0)},
};
</script></body></html>`;

const server = await createServer({
  configFile: false,
  cacheDir: viteCacheDir(import.meta.url),
  root: process.cwd(),
  server: { host: "127.0.0.1", port: 0 },
  plugins: [{
    name: "work-items-scroll-fixture",
    configureServer(vite) {
      vite.middlewares.use("/work-items-scroll-test", (_request, response) => {
        response.setHeader("Content-Type", "text/html");
        response.end(html);
      });
    },
  }],
});
await server.listen();
const origin = `http://127.0.0.1:${server.httpServer.address().port}`;
const near = (actual, expected, label) =>
  assert.ok(Math.abs(actual - expected) <= 1, `${label}: expected ${expected}, received ${actual}`);
const sameAnchor = (before, after, label) => {
  assert.equal(
    after.id,
    before.id,
    `${label}: visible item changed: ${JSON.stringify({ before, after })}`,
  );
  near(after.top, before.top, `${label}: visible item offset`);
};

// Bug wi_faa1b0c32280253c: the list stays in memory across tab switches,
// hidden notices apply changes to memory at a bounded rate without touching
// the DOM, a return paints from memory with no page reads, backlogs are read
// in pages, and only an unrecoverable cursor or a new client reloads.
const HIDDEN_MS = 300;
async function memoryChecks(page, label, errors) {
  const calls = () => page.evaluate(() => ({ list: qa.state.listCalls.length, changes: qa.state.changeCalls.length }));
  const waitCalls = (count) => page.waitForFunction((n) => qa.state.changeCalls.length >= n, count);
  const idle = async () => {
    // Settled: no changes read for two hidden intervals.
    for (let last = -1; ; ) {
      await page.waitForTimeout(2 * HIDDEN_MS);
      const now = (await calls()).changes;
      if (now === last) return;
      last = now;
    }
  };
  await page.goto(`${origin}/work-items-scroll-test?kind=bug&memory=1&count=500&hidden=${HIDDEN_MS}`);
  await page.waitForFunction(() => Boolean(window.qa) && qa.viewport().rowCount === 500);
  await idle();

  // (i) Hidden: notices change memory, at most once per interval, and the
  // root (now another tab's) is never touched.
  let before = await calls();
  const hiddenAt = await page.evaluate(() => (qa.hide(), performance.now()));
  await page.evaluate(() => qa.change(5, "Hidden A"));
  await page.evaluate(() => qa.notifyNeutral());
  await page.evaluate(() => qa.change(3, "Hidden B"));
  await waitCalls(before.changes + 1);
  await page.waitForTimeout(HIDDEN_MS / 2);
  await page.evaluate(() => qa.change(2, "Hidden C"));
  await waitCalls(before.changes + 2);
  await idle();
  const hidden = await page.evaluate((n) => qa.state.changeCalls.slice(n), before.changes);
  assert.ok(hidden[0].at - hiddenAt >= HIDDEN_MS - 20, `${label}: first hidden read ${hidden[0].at - hiddenAt} ms after hiding`);
  for (let i = 1; i < hidden.length; i++)
    assert.ok(hidden[i].at - hidden[i - 1].at >= HIDDEN_MS - 20, `${label}: hidden reads ${hidden[i].at - hidden[i - 1].at} ms apart`);
  assert.equal(hidden.length, 2, `${label}: two notice bursts make two hidden reads: ${JSON.stringify(hidden)}`);
  assert.ok(hidden.every((call) => call.limit === 200), `${label}: hidden reads ask for pages`);
  assert.equal(await page.evaluate(() => window.mutations), 0, `${label}: a hidden read touched the DOM`);
  assert.equal(await page.locator("#other-view").count(), 1);
  assert.equal((await calls()).list, before.list, `${label}: a hidden read made page reads`);

  // (ii) Return: the first frame is the current list from memory, with no
  // loading shell and no page read; one changes read follows it.
  const shown = await page.evaluate(() => qa.show());
  assert.equal(shown.listCalls, 0, `${label}: return made page reads`);
  assert.equal(shown.shell, false, `${label}: return painted the loading shell`);
  assert.equal(shown.loading, false, `${label}: return showed loading text`);
  assert.equal(shown.rows, 500, `${label}: first frame rows`);
  assert.equal(shown.titles.wi_bug_001, "Hidden C wi_bug_001");
  assert.equal(shown.titles.wi_bug_003, "Hidden B wi_bug_003");
  assert.equal(shown.titles.wi_bug_005, "Hidden A wi_bug_005");
  assert.equal(shown.changeCalls, 1, `${label}: return made ${shown.changeCalls} changes reads`);
  console.log(`${label}: hidden notices applied to memory (${hidden.length} reads, no DOM work); return painted it at once with no page reads`);

  // (iii) A backlog past one page, hidden and visible, is read in pages.
  before = await calls();
  await page.evaluate(() => qa.hide());
  await page.evaluate(() => qa.change(450, "Paged"));
  await waitCalls(before.changes + 3);
  await idle();
  const paged = await page.evaluate((n) => qa.state.changeCalls.slice(n), before.changes);
  assert.equal(paged.length, 3, `${label}: 450 hidden changes in ${paged.length} reads`);
  assert.equal(await page.evaluate(() => window.mutations), 0);
  const pagedShow = await page.evaluate(() => qa.show());
  assert.equal(pagedShow.listCalls, 0, `${label}: paged return made page reads`);
  assert.ok(Object.values(pagedShow.titles).filter((title) => title.startsWith("Paged ")).length === 450, `${label}: paged changes not in the first frame`);
  before = await calls();
  await page.evaluate(() => qa.change(450, "Visible"));
  await page.waitForFunction(() => Object.values(qa.titles()).filter((title) => title.startsWith("Visible ")).length === 450);
  await idle();
  {
    const now = await calls();
    assert.equal(now.list, before.list, `${label}: a visible backlog made page reads`);
    assert.equal(now.changes - before.changes, 3, `${label}: a visible backlog of 450 took ${now.changes - before.changes} reads`);
  }
  console.log(`${label}: a 450-item backlog was read in 3 pages, hidden and visible, with no page reads`);

  // R1: a return while a hidden read is in flight applies it once.
  before = await calls();
  await page.evaluate(() => qa.hide());
  await page.evaluate(() => qa.hold());
  await page.evaluate(() => qa.change(2, "Held"));
  await waitCalls(before.changes + 1);
  const heldShow = await page.evaluate(() => qa.show());
  assert.equal(heldShow.listCalls, 0);
  await page.evaluate(() => window.release());
  await page.waitForFunction(() => qa.titles().wi_bug_002 === "Held wi_bug_002");
  await idle();
  const ids = await page.evaluate(() => Object.keys(qa.titles()).length);
  assert.equal(ids, 500, `${label}: rows after a held read`);
  assert.equal((await calls()).list, before.list, `${label}: a held read made page reads`);

  // D1: every tab switch hides every view, so a hidden view is hidden again
  // while its background read waits or runs. The read still happens once,
  // with no further notice, and the first frame on return shows it.
  before = await calls();
  await page.evaluate(() => { qa.hide(); qa.change(1, "Switched"); });
  await page.waitForTimeout(HIDDEN_MS / 2);
  await page.evaluate(() => qa.view.hide());
  await waitCalls(before.changes + 1);
  await idle();
  assert.equal((await calls()).changes, before.changes + 1, `${label}: a second hide while a read waited`);
  const switched = await page.evaluate(() => qa.show());
  assert.equal(switched.titles.wi_bug_001, "Switched wi_bug_001", `${label}: first frame after a second hide while a read waited`);
  await idle();
  before = await calls();
  await page.evaluate(() => { qa.hide(); qa.hold(); qa.change(2, "Switched twice"); });
  await waitCalls(before.changes + 1);
  await page.evaluate(() => { qa.view.hide(); window.release(); });
  await idle();
  assert.equal((await calls()).changes, before.changes + 1, `${label}: a second hide during a read`);
  const twice = await page.evaluate(() => qa.show());
  assert.equal(twice.titles.wi_bug_002, "Switched twice wi_bug_002", `${label}: first frame after a second hide during a read`);
  assert.equal((await calls()).list, before.list, `${label}: a second hide made page reads`);
  await idle();
  console.log(`${label}: switching between other tabs kept a waiting and a running background read`);

  // Leaving during a changes read: the read is dropped, and one background
  // read, with no further notice, brings its change into memory.
  before = await calls();
  await page.evaluate(() => { qa.hold(); qa.change(1, "Left mid-read"); });
  await waitCalls(before.changes + 1);
  await page.evaluate(() => { qa.hide(); window.release(); });
  await idle();
  assert.equal((await calls()).changes, before.changes + 2, `${label}: hidden reads after leaving mid-read`);
  assert.equal(await page.evaluate(() => window.mutations), 0);
  const left = await page.evaluate(() => qa.show());
  assert.equal(left.titles.wi_bug_001, "Left mid-read wi_bug_001", `${label}: first frame after leaving mid-read`);
  assert.equal((await calls()).list, before.list, `${label}: leaving mid-read made page reads`);
  await idle();

  // R3: an older hub ignores limit and names no more; its answer is complete,
  // and past 200 it still resets to a reload.
  await page.evaluate(() => (qa.state.legacy = true));
  before = await calls();
  await page.evaluate(() => qa.change(10, "Legacy"));
  await page.waitForFunction(() => qa.titles().wi_bug_010 === "Legacy wi_bug_010");
  await idle();
  assert.equal((await calls()).list, before.list, `${label}: an older hub's complete answer reloaded`);
  await page.evaluate(() => qa.change(250, "Legacy reset"));
  await page.waitForFunction((n) => qa.state.listCalls.length > n, before.list);
  await page.waitForFunction(() => qa.titles().wi_bug_250 === "Legacy reset wi_bug_250");
  await page.evaluate(() => (qa.state.legacy = false));
  await idle();

  // R4: more without an advancing cursor falls back to one reload, no loop.
  await page.evaluate(() => (qa.state.stuck = true));
  before = await calls();
  await page.evaluate(() => qa.change(1, "Stuck"));
  await page.waitForFunction((n) => qa.state.listCalls.length > n, before.list);
  await idle();
  const stuck = await calls();
  assert.equal(stuck.changes - before.changes, 1, `${label}: a stuck cursor was read ${stuck.changes - before.changes} times`);
  await page.waitForTimeout(4 * HIDDEN_MS);
  assert.deepEqual(await calls(), stuck, `${label}: a stuck cursor looped`);
  await page.evaluate(() => (qa.state.stuck = false));

  // (iv) An ahead cursor (a reset) reloads: visible at once, hidden on return.
  await page.evaluate(() => (qa.state.reset = true));
  before = await calls();
  await page.evaluate(() => qa.change(1, "Reset"));
  await page.waitForFunction((n) => qa.state.listCalls.length > n, before.list);
  await idle();
  await page.evaluate(() => qa.hide());
  before = await calls();
  await page.evaluate(() => qa.change(1, "Hidden reset"));
  await waitCalls(before.changes + 1);
  await idle();
  assert.equal((await calls()).list, before.list, `${label}: a hidden reset reloaded while hidden`);
  await page.evaluate(() => (qa.state.reset = false));
  const resetShow = await page.evaluate(() => qa.show());
  assert.ok(resetShow.listCalls > 0, `${label}: return after a hidden reset did not reload`);
  assert.equal(resetShow.shell, true, `${label}: return after a hidden reset did not show loading`);
  await page.waitForFunction(() => qa.titles().wi_bug_001 === "Hidden reset wi_bug_001");
  await idle();

  // (v) A different client (vault lock, hub change) means the data is gone.
  const subscriptions = await page.evaluate(() => ({ subscribes: qa.state.subscribes, stops: qa.state.stops }));
  await page.evaluate(() => qa.hide());
  await page.evaluate(() => qa.swapClient());
  const swapped = await page.evaluate(() => qa.show());
  assert.ok(swapped.listCalls > 0, `${label}: a new client reused the old client's list`);
  const resubscribed = await page.evaluate(() => ({ subscribes: qa.state.subscribes, stops: qa.state.stops }));
  assert.equal(resubscribed.subscribes, subscriptions.subscribes + 1);
  assert.equal(resubscribed.stops, subscriptions.stops + 1);
  await page.waitForFunction(() => qa.viewport().rowCount === 500);
  await idle();

  // A return without usable memory shows rows after the first page: with a
  // hub that names no cursor, and with a new client while a background read
  // on the old one is still held.
  const firstPage = async (what) => {
    await page.evaluate(() => { qa.holdPages(); window.returned = qa.show(); });
    await page.waitForFunction(() => document.querySelectorAll("[data-work-item]").length > 0, null, { timeout: 5000 });
    assert.equal(await page.evaluate(() => qa.viewport().rowCount), 14, `${label}: ${what}: rows after the first page`);
    await page.evaluate(() => window.releasePages());
    await page.waitForFunction(() => qa.viewport().rowCount === 500);
  };
  await page.evaluate(async () => { qa.state.noCursor = true; await qa.view.reload(); });
  await page.evaluate(() => qa.hide());
  await firstPage("no cursor");
  await page.evaluate(async () => { await window.returned; qa.state.noCursor = false; await qa.view.reload(); });
  await idle();
  before = await calls();
  await page.evaluate(() => { qa.hide(); qa.hold(); qa.change(1, "Old client"); });
  await waitCalls(before.changes + 1);
  await page.evaluate(() => qa.swapClient());
  await firstPage("new client during a held read");
  await page.evaluate(() => window.release());
  await page.waitForFunction(() => qa.titles().wi_bug_001 === "Old client wi_bug_001");
  await idle();
  assert.deepEqual(errors, [], `${label}: browser errors in memory checks`);
  console.log(`${label}: older hub, stuck cursor, ahead-cursor reset and a new client each behaved; only the last two reload`);
}

// k4 of the same bug: past 500 rows only the rows near the viewport are in the
// DOM. Scrolling reaches every row with none missing on screen, a refresh keeps
// the reading anchor, search filters the whole list, and a return from memory
// renders a window too.
async function windowChecks(page, label, errors) {
  await page.goto(`${origin}/work-items-scroll-test?kind=bug&memory=1&count=1200&hidden=${HIDDEN_MS}`);
  await page.waitForFunction(() => Boolean(window.qa) && document.querySelector(".count-badge")?.textContent === "1200" && !/Loading/.test(document.querySelector("[data-items-search-status]")?.textContent || ""));
  const dom = () => page.evaluate(() => ({ rows: document.querySelectorAll("[data-work-item]").length, spacers: document.querySelectorAll(".work-items-spacer").length, badge: document.querySelector(".count-badge")?.textContent }));
  const first = await dom();
  assert.ok(first.rows >= 5 && first.rows < 200, `${label}: ${first.rows} rows rendered for 1200`);
  assert.equal(first.spacers, 1, `${label}: one spacer below the first window`);
  // Walk the whole list: every step shows rows in the viewport, and every
  // row is rendered at some step.
  const walk = await page.evaluate(async () => {
    const frames = () => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    const main = document.querySelector(".work-items-main"), seen = new Set();
    let blank = 0, steps = 0;
    for (;;) {
      await frames();
      const bounds = main.getBoundingClientRect();
      const rows = [...document.querySelectorAll("[data-work-item]")];
      rows.forEach((row) => seen.add(row.dataset.workItem));
      if (!rows.some((row) => { const r = row.getBoundingClientRect(); return r.bottom > bounds.top && r.top < bounds.bottom; })) blank++;
      if (main.scrollTop + main.clientHeight >= main.scrollHeight - 1) break;
      main.scrollTop += Math.round(main.clientHeight * 0.8);
      if (++steps > 2000) break;
    }
    return { seen: seen.size, blank, steps, last: Boolean(document.querySelector('[data-work-item="wi_bug_1200"]')) };
  });
  assert.equal(walk.blank, 0, `${label}: ${walk.blank} scroll steps showed no row`);
  assert.equal(walk.seen, 1200, `${label}: scrolling rendered ${walk.seen} of 1200 rows`);
  assert.ok(walk.last, `${label}: the last row is reachable`);
  // D2: a focused row control keeps focus when the window moves and its row
  // is still rendered.
  const focus = await page.evaluate(async () => {
    const frames = () => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    const main = document.querySelector(".work-items-main");
    main.scrollTop = 0;
    for (let i = 0; i < 5; i++) await frames();
    const bounds = main.getBoundingClientRect();
    const row = [...document.querySelectorAll("[data-work-item]")].filter((entry) => entry.getBoundingClientRect().bottom <= bounds.bottom).at(-1);
    const id = row.dataset.workItem, button = row.querySelector("[data-item-history]");
    button.focus({ preventScroll: true });
    const began = document.activeElement === button;
    for (let step = 0; button.isConnected && step < 40; step++) {
      main.scrollTop += 80;
      await frames();
    }
    const active = document.activeElement;
    return { id, began, moved: !button.isConnected, rendered: Boolean(document.querySelector('[data-work-item="' + id + '"]')), row: active?.closest?.("[data-work-item]")?.dataset.workItem, history: Boolean(active?.hasAttribute?.("data-item-history")) };
  });
  assert.ok(focus.began && focus.moved && focus.rendered, `${label}: focus fixture ${JSON.stringify(focus)}`);
  assert.deepEqual([focus.row, focus.history], [focus.id, true], `${label}: focus after the window moved ${JSON.stringify(focus)}`);
  // A touch that began on a row the window has since replaced still ends:
  // repaints wait for it, then go on. The events are synthetic, sent to the
  // element a real touch would report to.
  const touch = await page.evaluate(async () => {
    const frames = () => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
    const main = document.querySelector(".work-items-main");
    main.scrollTop = 0;
    for (let i = 0; i < 5; i++) await frames();
    const row = document.querySelector('[data-work-item="' + qa.viewport().id + '"]');
    row.dispatchEvent(new Event("touchstart", { bubbles: true }));
    for (let step = 0; row.isConnected && step < 60; step++) {
      main.scrollTop += 80;
      await frames();
    }
    window.touched = row;
    return { replaced: !row.isConnected, id: qa.viewport().id };
  });
  assert.ok(touch.replaced, `${label}: the touched row was never replaced`);
  const titleOf = (id) => page.evaluate((id) => qa.titles()[id] || "", id);
  const touchCalls = await page.evaluate(() => qa.state.changeCalls.length);
  await page.evaluate((id) => qa.changeAbove(id), touch.id);
  await page.waitForFunction((n) => qa.state.changeCalls.length > n, touchCalls);
  await page.waitForTimeout(300);
  assert.ok(!(await titleOf(touch.id)).startsWith("Changed above"), `${label}: a held touch was repainted under`);
  await page.evaluate(() => window.touched.dispatchEvent(new Event("touchend", { bubbles: true })));
  await page.waitForFunction((id) => qa.titles()[id]?.startsWith("Changed above"), touch.id, { timeout: 5000 });
  // A width change reflows every row: the first visible row stays, and no
  // scroll step after it is blank.
  const size = page.viewportSize();
  await page.evaluate(() => { const main = document.querySelector(".work-items-main"); main.scrollTop = Math.round(main.scrollHeight / 2); });
  await page.waitForTimeout(300);
  const rowHeight = (id) => page.evaluate((id) => document.querySelector('[data-work-item="' + id + '"]')?.getBoundingClientRect().height || 0, id);
  for (const width of [390, size.width]) {
    const kept = await page.evaluate(() => qa.viewport());
    const height = await rowHeight(kept.id);
    await page.setViewportSize({ width, height: size.height });
    await page.waitForTimeout(300);
    const now = await page.evaluate(() => qa.viewport());
    assert.notEqual(await rowHeight(kept.id), height, `${label}: width ${width} did not change the row height`);
    assert.equal(now.id, kept.id, `${label}: first visible row at width ${width}`);
    const blank = await page.evaluate(async () => {
      const frames = () => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve)));
      const main = document.querySelector(".work-items-main"), from = main.scrollTop;
      let blank = 0;
      for (const direction of [1, -1]) {
        main.scrollTop = from;
        for (let step = 0; step < 30; step++) {
          await frames();
          const bounds = main.getBoundingClientRect();
          if (!qa.state.items.length || ![...document.querySelectorAll("[data-work-item]")].some((row) => { const r = row.getBoundingClientRect(); return r.bottom > bounds.top && r.top < bounds.bottom; })) blank++;
          main.scrollTop += direction * Math.round(main.clientHeight * 0.4);
        }
      }
      return blank;
    });
    assert.equal(blank, 0, `${label}: ${blank} blank scroll steps at width ${width}`);
    await page.waitForTimeout(200);
  }
  // A refresh in the middle keeps the reading anchor, whether the change is
  // far away or a longer title just above it.
  await page.evaluate(() => { const main = document.querySelector(".work-items-main"); main.scrollTop = Math.round(main.scrollHeight / 2); });
  await page.waitForTimeout(300);
  for (const change of ["far", "above"]) {
    const before = await page.evaluate(() => qa.viewport());
    const calls = await page.evaluate(() => qa.state.changeCalls.length);
    if (change === "far") await page.evaluate(() => qa.change(1, "Far change"));
    else {
      const above = await page.evaluate((id) => { const row = document.querySelector('[data-work-item="' + id + '"]'); return row.previousElementSibling?.dataset.workItem; }, before.id);
      assert.ok(above, `${label}: no rendered row above the anchor`);
      await page.evaluate((id) => qa.changeAbove(id), above);
    }
    await page.waitForFunction((n) => qa.state.changeCalls.length > n, calls);
    await page.waitForTimeout(400);
    sameAnchor(before, await page.evaluate(() => qa.viewport()), `${label} windowed ${change} refresh`);
  }
  // Search covers the whole list in memory, then renders its own window.
  const search = page.locator("[data-items-search]");
  await search.fill("bug 1150 reading");
  await page.waitForFunction(() => document.querySelectorAll("[data-work-item]").length === 1 && document.querySelector('[data-work-item="wi_bug_1150"]'));
  await search.fill("reading");
  const matching = await page.evaluate(() => qa.state.items.filter((entry) => entry.title.includes("reading")).length);
  assert.ok(matching > 500, `${label}: the broad search matches ${matching}`);
  await page.waitForFunction((n) => document.querySelector(".count-badge")?.textContent === String(n) && /\d+ matches/.test(document.querySelector("[data-items-search-status]")?.textContent || ""), matching);
  const searched = await dom();
  assert.ok(searched.rows < 200, `${label}: a broad search rendered ${searched.rows} rows`);
  await search.fill("");
  await page.waitForFunction(() => document.querySelector(".count-badge")?.textContent === "1200");
  // A return from memory paints a window on its first frame.
  await page.evaluate(() => qa.hide());
  const shown = await page.evaluate(() => qa.show());
  assert.equal(shown.listCalls, 0);
  assert.ok(shown.rows >= 5 && shown.rows < 200, `${label}: return rendered ${shown.rows} rows`);
  assert.deepEqual(errors, [], `${label}: browser errors in window checks`);
  console.log(`${label}: 1200 rows windowed (${first.rows} in the DOM); a ${walk.steps}-step walk rendered all of them with no blank viewport; a focused control, a touch on a replaced row, width changes and the anchors held; search and return stayed windowed`);
}

try {
  for (const engine of [chromium, webkit]) {
    const browser = await engine.launch();
    const context = await browser.newContext({viewport:{width:1000,height:760}});
    const page = await context.newPage();
    const errors=[];
    page.on('pageerror',error=>errors.push(error.message));
    try {
      for (const kind of ['bug','feature']) {
        const label=`${engine.name()} ${kind}`;
        await page.goto(`${origin}/work-items-scroll-test?kind=${kind}`);
        await page.waitForFunction(()=>Boolean(window.qa));
        await page.locator('[data-items-status]').selectOption('open');
        await page.waitForFunction(()=>qa.viewport().rowCount===qa.viewport().stateCount);
        const calls=await page.evaluate(()=>qa.state.listCalls.map(call=>({...call})));
        assert.ok(calls.some(call=>call.status==='open'&&call.after===42),`${label}: filtered pagination did not reach the fourth page`);

        await page.evaluate(id=>qa.place(id),`wi_${kind}_025`);
        await page.waitForTimeout(180);
        await page.locator('[data-items-status]').focus();
        const focusedBeforeWheel=await page.evaluate(()=>qa.viewport());
        const watched=await page.evaluate(()=>qa.watchScroll());
        const box=await page.locator('.work-items-main').boundingBox();
        assert.ok(box,`${label}: missing scrolling viewport`);
        await page.mouse.move(box.x+box.width/2,box.y+box.height/2);
        await page.mouse.wheel(0,180);
        await page.waitForFunction(scrollTop=>qa.scrollWatch().watchedScrollTop>scrollTop,watched.watchedScrollTop);
        const beforeActiveRefresh=await page.evaluate(()=>qa.scrollWatch());
        await page.evaluate(()=>qa.prepend());
        const duringActiveRefresh=await page.evaluate(()=>qa.scrollWatch());
        if(expectReplacementBaseline){
          assert.equal(duringActiveRefresh.sameMain,false,`${label}: baseline refresh unexpectedly retained the scrolling element`);
          assert.equal(duringActiveRefresh.mainConnected,false);
          assert.equal(duringActiveRefresh.sameFocus,false);
          assert.equal(duringActiveRefresh.focusConnected,false);
          console.log(`${label}: baseline active refresh replaced the scrolling element and focused filter`);
          continue;
        }
        assert.equal(duringActiveRefresh.sameMain,true,`${label}: active refresh replaced the scrolling element`);
        assert.equal(duringActiveRefresh.mainConnected,true);
        assert.equal(duringActiveRefresh.sameFocus,true);
        assert.equal(duringActiveRefresh.focusConnected,true);
        assert.equal(duringActiveRefresh.rowCount,duringActiveRefresh.stateCount-1,`${label}: active refresh was not held`);
        await page.mouse.wheel(0,180);
        await page.waitForFunction(scrollTop=>qa.scrollWatch().watchedScrollTop>scrollTop,beforeActiveRefresh.watchedScrollTop);
        const beforeIdleRefresh=await page.evaluate(()=>qa.viewport());
        await page.waitForFunction(()=>qa.viewport().rowCount===qa.viewport().stateCount);
        const afterIdleRefresh=await page.evaluate(()=>qa.viewport());
        sameAnchor(beforeIdleRefresh,afterIdleRefresh,`${label} active-scroll idle refresh`);
        assert.equal(afterIdleRefresh.status,'open');
        assert.equal(afterIdleRefresh.focused,focusedBeforeWheel.focused);
        console.log(`${label}: wheel sequence retained DOM/focus, continued scrolling, then repainted latest state at idle`);

        await page.evaluate(id=>qa.place(id),`wi_${kind}_021`);
        await page.waitForTimeout(180);
        const beforeOrdinary=await page.evaluate(()=>qa.viewport());
        await page.evaluate(()=>qa.prepend());
        sameAnchor(beforeOrdinary,await page.evaluate(()=>qa.viewport()),`${label} ordinary refresh`);

        await page.evaluate(id=>qa.place(id),`wi_${kind}_019`);
        await page.waitForTimeout(180);
        const focusedBeforeSmooth=await page.evaluate(()=>qa.focusVisible());
        const smoothStart=await page.evaluate(()=>qa.smoothScroll());
        await page.waitForFunction(scrollTop=>qa.scrollWatch().watchedScrollTop>scrollTop+10,smoothStart.watchedScrollTop);
        const beforeSmoothRefresh=await page.evaluate(()=>qa.scrollWatch());
        await page.evaluate(()=>qa.prepend());
        const duringSmoothRefresh=await page.evaluate(()=>qa.scrollWatch());
        assert.equal(duringSmoothRefresh.sameMain,true,`${label}: smooth motion refresh replaced the scrolling element`);
        assert.equal(duringSmoothRefresh.rowCount,duringSmoothRefresh.stateCount-1);
        await page.waitForFunction(scrollTop=>qa.scrollWatch().watchedScrollTop>scrollTop+20,beforeSmoothRefresh.watchedScrollTop);
        await page.waitForFunction(()=>qa.viewport().rowCount===qa.viewport().stateCount);
        assert.equal((await page.evaluate(()=>qa.viewport())).focused,focusedBeforeSmooth.focused);
        console.log(`${label}: browser-managed smooth-motion surrogate continued through refresh and repainted at idle`);

        await page.evaluate(id=>qa.place(id),`wi_${kind}_023`);
        await page.waitForTimeout(180);
        const focusedBeforeTouch=await page.evaluate(()=>qa.focusVisible());
        const touchWatch=await page.evaluate(()=>qa.watchScroll());
        await page.locator('.work-items-main').dispatchEvent('touchstart');
        await page.evaluate(()=>qa.prepend());
        const duringTouchRefresh=await page.evaluate(()=>qa.scrollWatch());
        assert.equal(duringTouchRefresh.sameMain,true,`${label}: synthetic touch hold replaced the scrolling element`);
        assert.equal(duringTouchRefresh.rowCount,duringTouchRefresh.stateCount-1);
        const beforeTouchIdle=await page.evaluate(()=>qa.moveWatched());
        assert.ok(beforeTouchIdle.scrollTop>touchWatch.scrollTop);
        await page.locator('.work-items-main').dispatchEvent('touchend');
        await page.waitForFunction(()=>qa.viewport().rowCount===qa.viewport().stateCount);
        sameAnchor(beforeTouchIdle,await page.evaluate(()=>qa.viewport()),`${label} synthetic touch idle refresh`);
        assert.equal((await page.evaluate(()=>qa.viewport())).focused,focusedBeforeTouch.focused);

        await page.locator('[data-item-history]').first().click();
        await page.waitForSelector('.work-item-history [data-history-detail-revision]');
        await page.evaluate(()=>{document.querySelector('#dialog').close();document.querySelector('#dialog').replaceChildren()});
        await page.locator('[data-item-send]').first().click();
        await page.waitForSelector('#work-item-dispatch');
        assert.equal(await page.locator('#work-item-target').inputValue(),'tsk_alpha');
        assert.deepEqual(errors,[],`${label}: browser errors`);
        console.log(`${label}: filter pagination, stable anchors, synthetic touch lifecycle, history, and dispatch remain wired`);

        if(expectReplacementBaseline)continue;
        // A changes read during a held scroll keeps the DOM, needs no page
        // read, and repaints at idle with the anchored row in place.
        await page.goto(`${origin}/work-items-scroll-test?kind=${kind}&cursor=1`);
        await page.waitForFunction(()=>Boolean(window.qa));
        await page.locator('[data-items-status]').selectOption('open');
        await page.waitForFunction(()=>qa.viewport().rowCount===qa.viewport().stateCount);
        await page.waitForFunction(()=>qa.state.changeCalls.length>=1);
        await page.evaluate(id=>qa.place(id),`wi_${kind}_025`);
        await page.waitForTimeout(180);
        const cursorWatch=await page.evaluate(()=>qa.watchScroll());
        const cursorBox=await page.locator('.work-items-main').boundingBox();
        await page.mouse.move(cursorBox.x+cursorBox.width/2,cursorBox.y+cursorBox.height/2);
        await page.mouse.wheel(0,180);
        await page.waitForFunction(scrollTop=>qa.scrollWatch().watchedScrollTop>scrollTop,cursorWatch.watchedScrollTop);
        const pageCalls=await page.evaluate(()=>qa.state.listCalls.length);
        const changeCalls=await page.evaluate(()=>qa.state.changeCalls.length);
        await page.evaluate(id=>qa.changeAbove(id),`wi_${kind}_003`);
        await page.waitForFunction(count=>qa.state.changeCalls.length>count,changeCalls);
        const duringHeldChanges=await page.evaluate(()=>qa.scrollWatch());
        assert.equal(duringHeldChanges.sameMain,true,`${label}: a held changes read replaced the scrolling element`);
        const beforeChangesIdle=await page.evaluate(()=>qa.viewport());
        await page.waitForFunction(id=>document.querySelector('[data-item-edit="'+id+'"]')?.textContent.includes('Changed above'),`wi_${kind}_003`);
        const afterChangesIdle=await page.evaluate(()=>qa.viewport());
        sameAnchor(beforeChangesIdle,afterChangesIdle,`${label} held changes read`);
        assert.equal(await page.evaluate(()=>qa.state.listCalls.length),pageCalls,`${label}: a changes read made page reads`);
        assert.deepEqual(errors,[],`${label}: browser errors after the changes read`);
        console.log(`${label}: a changes read during a held scroll kept the anchor without page reads`);
      }
      if(!expectReplacementBaseline) await memoryChecks(page, `${engine.name()} memory`, errors);
      if(!expectReplacementBaseline) await windowChecks(page, `${engine.name()} window`, errors);
    } finally {
      await context.close();
      await browser.close();
    }
  }
} finally {
  await server.close();
}
