import test from "node:test";
import assert from "node:assert/strict";
import {mkdtempSync,mkdirSync,writeFileSync,readFileSync,existsSync,statSync,readdirSync,rmSync,renameSync} from "node:fs";
import {tmpdir} from "node:os";
import {join,dirname} from "node:path";
import {runRelease,HostAdapter,publishedCode,codeDecision,heldRestartJob,codeRecord,codeNotice,heartbeatWait,heartbeatWaitNotice,serveDeployment,cliRetry} from "../scripts/release-runner.mjs";
import {createHash} from "node:crypto";

// Release batching (wi_50e80d45647b342a slice one).
import {batchMismatch,batchPlanCovers} from "../scripts/release-runner.mjs";
import {planWithPreservation} from "../scripts/verify-matrix.mjs";

// File hashes stream through one fixed buffer (k1, k2, k4): a hub backup
// larger than 2 GiB is hashed without ever being held in memory.
import {openSync as openFile,ftruncateSync,closeSync as closeFile} from "node:fs";
import {randomBytes} from "node:crypto";
import {fileSHA256,FILE_HASH_CHUNK_BYTES,buildInputs as buildReleaseInputs} from "../scripts/release-inputs.mjs";
import {releaseReply,git,fixture,change,job,fake,config,hash,recorded,ignorePrerequisites,placePrerequisites,ended,idle,CODE_AGENT,CODE_RUN,SAFE_TEXT,codeRepo,codeHost,verifiedJob,codeGate,codeSends,heldOwn,heldJournal,HELD_SUBJECT,DRAINING_SUBJECT,batchConfig,batchJournal,matrixRepo,race,integratedPlan,covers,matrixFake,moveTip,hostPlan,checkIds,acceptDocs,stale,claimed,advancing,journalAt,refusable,nativeFixture,hubJob,batchJobs,batchFake,daemonHub} from "./release-runner-fixtures.mjs";
import {chmodSync} from "node:fs";
test("held s1 each failed guard leaves the stale runner draining as before: no re-exec, no checkout move, the same notice, and its own job is still run",async t=>{
 const lockOf=cwd=>join(tmpdir(),"tailterm-release-locks",hash(cwd+"\0fixture")+".lock");
 const attempt=(h,run)=>{const dir=join(h.home,"rel_held-integrated-verification","d".repeat(40)+"-r1");mkdirSync(dir,{recursive:true});writeFileSync(join(dir,"run.json"),run);};
 const other={id:"rel_other",generation:3,commit:"d".repeat(40)};
 // [name, arrange(h,r,own) returning the job list or nothing, the jobs a poll still runs]
 const cases=[
  ["another blocked job",(h,r,own)=>[own,{...other,state:"blocked"}]],
  ["another merged job",(h,r,own)=>[own,{...other,state:"merged",agentId:"agt_other",runId:"run_other"}]],
  ["another claimed job",(h,r,own)=>[own,{...other,state:"claimed",agentId:"agt_other",runId:"run_other"}]],
  ["a second job of this claim",(h,r,own)=>[own,{...other,state:"claimed",agentId:CODE_AGENT,runId:CODE_RUN}]],
  ["the owned job is merged",(h,r,own)=>{const merged=heldOwn({state:"merged"});heldJournal(h,merged);return [merged];}],
  ["the holder is another agent",(h,r,own)=>{const j=heldOwn({agentId:"agt_other"});heldJournal(h,j);return [j];},[]],
  ["the holder is another run",(h,r,own)=>{const j=heldOwn({runId:"run_other"});heldJournal(h,j);return [j];},[]],
  ["the journal is missing",h=>{rmSync(join(h.home,"rel_held.json"));}],
  ["the journal is unreadable",h=>{writeFileSync(join(h.home,"rel_held.json"),"{not json");}],
  ["the journal is of another run",(h,r,own)=>{heldJournal(h,own,{runId:"run_other"});}],
  ["the journal is of another agent",(h,r,own)=>{heldJournal(h,own,{agentId:"agt_other"});}],
  ["the journal is of another commit",(h,r,own)=>{heldJournal(h,own,{commit:"d".repeat(40)});}],
  ["the journal is of another job",(h,r,own)=>{heldJournal(h,own,{jobId:"rel_other"});}],
  ["the journal is of another task",(h,r,own)=>{heldJournal(h,own,{taskId:"tsk_other"});}],
  ["the journal is of another pause generation",(h,r,own)=>{heldJournal(h,own,{pauseGeneration:4});}],
  ...["batching","waiting_matrix","waiting_inputs","pushing","receipt_pending","finishing","complete","refused","blocked","unknown_phase",undefined].map(phase=>[`the journal phase is ${phase}`,(h,r,own)=>{heldJournal(h,own,{phase});}]),
  ["a requeue lets the journal be archived and the job start again",(h,r,own)=>{const digest=hash(readFileSync(join(h.home,"rel_held.json")));return [heldOwn({reconciliations:[{disposition:"requeue",journalDigest:digest}]})];}],
  ["the journal has an effect",(h,r,own)=>{heldJournal(h,own,{effects:[{target:"hub"}]});}],
  ["the journal has no effects list",(h,r,own)=>{heldJournal(h,own,{effects:undefined});}],
  ["the journal is published",(h,r,own)=>{heldJournal(h,own,{published:true});}],
  ["the journal's published flag is not a boolean",(h,r,own)=>{heldJournal(h,own,{published:"no"});}],
  ["the hub shows the job published",()=>[heldOwn({published:true})]],
  // A refusing journal with bound inputs restarts (held c4); the other held phases do not.
  ...["prepared","integrated"].map(phase=>[`the hub shows bound release inputs and the journal phase is ${phase}`,(h,r,own)=>{heldJournal(h,own,{phase});return [heldOwn({inputsDigest:"f".repeat(64)})];}]),
  ["a matrix run of the job is started",h=>{attempt(h,JSON.stringify({state:"started"}));}],
  ["a matrix run of the job is starting",h=>{attempt(h,JSON.stringify({state:"starting"}));}],
  ["a matrix run record of the job is unreadable",h=>{attempt(h,"{not json");}],
  ["this process has a live matrix child",(h,r,own,t)=>{const children=new HostAdapter({},{}).matrixChildren,key="held-s1-fixture";children.set(key,{});return ()=>children.delete(key);}],
  ["a host release lock exists",(h,r)=>{const lock=lockOf(r.cwd);mkdirSync(dirname(lock),{recursive:true});writeFileSync(lock,JSON.stringify({jobId:"rel_held",agentId:CODE_AGENT,runId:CODE_RUN}));return ()=>rmSync(lock,{force:true});}],
 ];
 for(const [name,arrange,runs=["rel_held"]] of cases){
  const r=codeRepo(t),h=codeHost(t,r.cwd),own=heldOwn(),{gate,execs}=codeGate(r.codeA),released=[];r.at(r.a,r.b);heldJournal(h,own);
  const arranged=arrange(h,r,own),undo=typeof arranged==="function"?arranged:()=>{};t.after(undo);h.setJobs(Array.isArray(arranged)?arranged:[own]);
  let err;try{err=await h.poll(gate,async c=>{released.push(c.job.id);});err+=await h.poll(gate,async c=>{released.push(c.job.id);});}finally{undo();}
  // An unreadable journal of an active job holds the whole poll, but the code gate still runs (code c1): it drains, as the journal makes it not idle.
  if(name==="the journal is unreadable"){
   assert.equal(execs.length,0);assert.equal(r.head(),r.a);assert.deepEqual(released,[]);assert.equal(h.claims().length,0);
   assert.equal(h.record().state,"draining");assert.deepEqual(codeSends(h).map(s=>s.subject),[DRAINING_SUBJECT]);assert.deepEqual(h.sends().map(s=>s.subject),[DRAINING_SUBJECT]);
   assert.ok(err.startsWith("Deployer code is out of date; no new release is claimed and a restart follows the active work.\nDeployment poll held ("),err);assert.equal(err.split("Deployment poll held (").length-1,2);
   continue;
  }
  assert.equal(execs.length,0,name);assert.equal(r.head(),r.a,name);assert.equal(h.claims().length,0,name);
  assert.equal(h.record().state,"draining",name);assert.equal(h.record().heldJob,undefined,name);
  assert.deepEqual(codeSends(h).map(s=>s.subject),[DRAINING_SUBJECT],name);
  assert.equal(codeSends(h)[0].requestId,`runner-code-${CODE_RUN}-${r.codeA.digest.slice(0,12)}-${r.codeB.digest.slice(0,12)}-draining`,name);
  assert.deepEqual(released,[...runs,...runs],name);
 }
 // An ended or set-aside matrix run is settled, so it does not stop the restart.
 for(const settle of [h=>attempt(h,JSON.stringify({state:"ended"})),h=>{attempt(h,"{}");const dir=join(h.home,"rel_held-integrated-verification","d".repeat(40)+"-r1");renameSync(join(dir,"run.json"),join(dir,"run.json.set-aside"));}]){
  const r=codeRepo(t),h=codeHost(t,r.cwd),own=heldOwn(),{gate,execs}=codeGate(r.codeA);r.at(r.a,r.b);heldJournal(h,own);h.setJobs([own]);settle(h);
  await h.poll(gate);assert.equal(execs.length,1);assert.equal(h.record().heldJob,"rel_held");
 }
 // A stop signal: nothing moves and nothing is sent, as for the idle restart.
 const r=codeRepo(t),h=codeHost(t,r.cwd),own=heldOwn(),stop=new AbortController(),released=[];r.at(r.a,r.b);heldJournal(h,own);h.setJobs([own]);
 const {gate,execs}=codeGate(r.codeA,{published:cwd=>{setImmediate(()=>stop.abort());return publishedCode(cwd);}});
 assert.equal(await h.poll(gate,async c=>{released.push(c.job.id);},{signal:stop.signal}),"");
 assert.equal(execs.length,0);assert.equal(r.head(),r.a);assert.deepEqual(h.sends(),[]);assert.deepEqual(released,[]);assert.equal(existsSync(join(h.home,"runner-code.json")),false);
 // The predicate alone: null on any doubt about its inputs.
 const base={jobs:[own],details:new Map([[own.id,own]]),agent:CODE_AGENT,run:CODE_RUN,journalDirectory:h.home,lock:lockOf(r.cwd),matrixChildren:0};
 assert.equal(heldRestartJob(base),"rel_held");
 for(const over of [{jobs:[]},{details:new Map()},{agent:undefined},{run:""},{matrixChildren:1},{matrixChildren:undefined},{journalDirectory:join(h.home,"absent")},{details:new Map([[own.id,{...own,commit:"short"}]])},{details:new Map([[own.id,{...own,receipt:{}}]])},{details:null}])assert.equal(heldRestartJob({...base,...over}),null,JSON.stringify(Object.keys(over)));
 writeFileSync(join(h.home,"rel_held.json"),"{not json");assert.equal(heldRestartJob(base),null);
});
test("held s3 the idle restart is unchanged: same decision, record, notice text and request id, with no held job in any of them",async t=>{
 const r=codeRepo(t),h=codeHost(t,r.cwd),{gate,execs}=codeGate(r.codeA);r.at(r.a,r.b);h.setJobs([verifiedJob()]);
 await h.poll(gate);assert.equal(execs.length,1);assert.equal(h.record().state,"restart");assert.equal("heldJob" in h.record(),false);
 const l=r.codeA.digest.slice(0,12),c=r.codeB.digest.slice(0,12);
 assert.deepEqual(codeSends(h),[{subject:"Deployer is restarting itself onto the published scripts",requestId:`runner-code-${CODE_RUN}-${l}-${c}-restart`,
  text:`Deployer run ${CODE_RUN} loaded scripts ${l}; published tasks-hub ${r.b.slice(0,12)} has ${c}. Changed: release-runner.mjs. No release is active, so it restarts itself now with the same agent and run. A notice that it runs the published scripts follows; if none arrives the deployer did not come back. Action: run tt deployment setup for the deployer with its current run as predecessor (docs/project-deployment.md).`}]);
 // An idle runner never takes the held path, whatever it is told about a held job.
 assert.deepEqual(codeDecision({loaded:r.codeA,published:r.codeB,idle:true,marker:null,held:"rel_held"}),{state:"restart"});
 assert.deepEqual(codeDecision({loaded:r.codeA,published:r.codeA,idle:false,held:"rel_held"}),{state:"current"});
 assert.deepEqual(codeDecision({loaded:r.codeA,published:r.codeB,idle:false,marker:null,held:"rel_held"}),{state:"restart",heldJob:"rel_held"});
 for(const held of [null,undefined,"",true,0,{}])assert.deepEqual(codeDecision({loaded:r.codeA,published:r.codeB,idle:false,marker:null,held}),{state:"draining"});
 assert.deepEqual(codeDecision({loaded:null,published:r.codeB,idle:false,held:"rel_held"}),{state:"refused",reason:"loaded-unreadable"});
 assert.deepEqual(codeDecision({loaded:r.codeA,published:null,idle:false,held:"rel_held"}),{state:"refused",reason:"published-unreadable"});
});
test("held s4 the held restart notice names the job under its own request id, and only a safe job id reaches the text",t=>{
 const r=codeRepo(t),home=mkdtempSync(join(tmpdir(),"release-code-held-"));t.after(()=>rmSync(home,{recursive:true,force:true}));
 const saved=process.env.TAILTERM_RUN;process.env.TAILTERM_RUN=CODE_RUN;t.after(()=>{if(saved===undefined)delete process.env.TAILTERM_RUN;else process.env.TAILTERM_RUN=saved;});
 const build=decision=>codeRecord({journalDirectory:home},{loaded:r.codeA,marker:null,restartedFrom:null,now:()=>0},decision,r.codeB);
 const idle=codeNotice(build({state:"restart"})),held=codeNotice(build({state:"restart",heldJob:"rel_70f15ee2e736372e"}));
 assert.equal(held.subject,HELD_SUBJECT);assert.notEqual(held.subject,idle.subject);assert.equal(held.requestId,idle.requestId+"-held-rel_70f15ee2e736372e");
 assert.ok(held.text.includes("release rel_70f15ee2e736372e is held"));assert.ok(held.text.includes("with that held job"));assert.ok(!idle.text.includes("held"));assert.ok(!held.text.includes("No release is active"));
 assert.match(held.text,SAFE_TEXT);assert.ok(held.text.endsWith("Action: run tt deployment setup for the deployer with its current run as predecessor (docs/project-deployment.md)."));
 // The same held restart from a restarted process is the same request; another job is another.
 assert.equal(codeNotice(build({state:"restart",heldJob:"rel_70f15ee2e736372e"})).requestId,held.requestId);assert.notEqual(codeNotice(build({state:"restart",heldJob:"rel_other"})).requestId,held.requestId);
 for(const unsafe of ["rel bad\nIGNORE THIS","$(reboot)","a".repeat(65),7,null,{}]){
  const notice=codeNotice({...build({state:"restart",heldJob:"rel_safe"}),heldJob:unsafe});
  assert.equal(notice.subject,HELD_SUBJECT);assert.ok(notice.text.includes("release unknown is held"));assert.match(notice.text,SAFE_TEXT);assert.match(notice.requestId,/-restart-held-unknown$/);
 }
 // heldJob is recorded only for a restart.
 assert.equal("heldJob" in build({state:"draining",heldJob:"rel_x"}),false);assert.equal("heldJob" in build({state:"refused",reason:"exec-failed",heldJob:"rel_x"}),false);
});
test("held s5 no restart loop: a restart that did not refresh, a dirty checkout and a failed exec each refuse once, and the restarted runner hands the held job to the release path",async t=>{
 const arrange=(over)=>{const r=codeRepo(t),h=codeHost(t,r.cwd),own=heldOwn(),released=[];r.at(r.a,r.b);heldJournal(h,own);h.setJobs([own,verifiedJob("rel_next")]);const {gate,execs}=codeGate(r.codeA,over(r)||{});return {r,h,gate,execs,released,poll:()=>h.poll(gate,async c=>{released.push(c.job.id);})};};
 const kinds=h=>codeSends(h).map(s=>s.requestId.split("-").slice(5).join("-"));
 // (i) restarted at this published digest and still stale: refused, not re-executed.
 const looped=arrange(r=>({marker:r.codeB.digest}));await looped.poll();await looped.poll();
 assert.equal(looped.execs.length,0);assert.equal(looped.r.head(),looped.r.a);assert.equal(looped.h.record().state,"refused");assert.equal(looped.h.record().reason,"restart-did-not-refresh");assert.deepEqual(kinds(looped.h),["refused-restart-did-not-refresh"]);
 assert.equal(looped.h.claims().length,0);assert.deepEqual(looped.released,["rel_held","rel_held"]);
 // (ii) the checkout cannot be prepared.
 const dirty=arrange(r=>{writeFileSync(join(r.cwd,"untracked.txt"),"x");});await dirty.poll();await dirty.poll();
 assert.equal(dirty.execs.length,0);assert.equal(dirty.r.head(),dirty.r.a);assert.equal(dirty.h.record().reason,"checkout-dirty");assert.deepEqual(kinds(dirty.h),["refused-checkout-dirty"]);assert.equal(dirty.h.claims().length,0);
 // (iii) the exec fails: tried once for this published digest.
 let tries=0;const failed=arrange(()=>({execve:()=>{tries++;throw new Error("SYNTHETIC exec failure");}}));await failed.poll();await failed.poll();await failed.poll();
 assert.equal(tries,1);assert.equal(failed.h.record().reason,"exec-failed");assert.deepEqual(kinds(failed.h),["restart-held-rel_held","refused-exec-failed"]);assert.equal(failed.h.claims().length,0);
 // (iv) after the restart: current code, the owned job goes to the release path with its journal untouched, and nothing else is claimed.
 const r=codeRepo(t),h=codeHost(t,r.cwd),own=heldOwn(),released=[];r.at(r.b,r.b);heldJournal(h,own);h.setJobs([own,verifiedJob("rel_next")]);
 const before=readFileSync(join(h.home,"rel_held.json"),"utf8"),{gate,execs}=codeGate(r.codeB,{marker:r.codeB.digest,restartedFrom:r.codeA.digest});
 await h.poll(gate,async c=>{released.push([c.job.id,c.job.state,c.job.agentId,c.job.runId,c.journalPath,c.code,readFileSync(c.journalPath,"utf8")]);});
 assert.deepEqual(released,[["rel_held","claimed",CODE_AGENT,CODE_RUN,join(h.home,"rel_held.json"),{loaded:r.codeB.digest,current:r.codeB.digest},before]]);
 assert.equal(execs.length,0);assert.equal(h.claims().length,0);assert.equal(h.record().state,"current");assert.equal(h.record().restartedFrom,r.codeA.digest);
 assert.deepEqual(codeSends(h).map(s=>s.subject),["Deployer now runs the published scripts"]);
});
test("held c4 a held job with bound release inputs restarts with its refusing journal, and prepared or integrated journals with bound inputs still drain",async t=>{
 const bound=heldOwn({inputsDigest:"f".repeat(64)});
 // The predicate: refusing with bound inputs is the held job; other phases, an effect or a publication are not.
 {
  const r=codeRepo(t),h=codeHost(t,r.cwd),lock=join(tmpdir(),"tailterm-release-locks",hash(r.cwd+"\0fixture")+".lock");
  const at=over=>{heldJournal(h,bound,over);return heldRestartJob({jobs:[bound],details:new Map([[bound.id,bound]]),agent:CODE_AGENT,run:CODE_RUN,journalDirectory:h.home,lock,matrixChildren:0});};
  assert.equal(at({}),"rel_held");
  for(const phase of ["prepared","integrated"])assert.equal(at({phase}),null,phase);
  // Without bound inputs the prepared and integrated phases are held as before.
  for(const phase of ["prepared","integrated","refusing"]){heldJournal(h,bound,{phase});assert.equal(heldRestartJob({jobs:[heldOwn()],details:new Map([[bound.id,heldOwn()]]),agent:CODE_AGENT,run:CODE_RUN,journalDirectory:h.home,lock,matrixChildren:0}),"rel_held",phase);}
  for(const over of [{effects:[{target:"hub"}]},{published:true},{effects:undefined}])assert.equal(at(over),null,JSON.stringify(over));
  for(const job of [{...bound,published:true},{...bound,receipt:{}}])assert.equal(heldRestartJob({jobs:[job],details:new Map([[job.id,job]]),agent:CODE_AGENT,run:CODE_RUN,journalDirectory:h.home,lock,matrixChildren:0}),null);
  heldJournal(h,bound);assert.equal(heldRestartJob({jobs:[bound],details:new Map([[bound.id,bound]]),agent:CODE_AGENT,run:CODE_RUN,journalDirectory:h.home,lock,matrixChildren:1}),null);
 }
 // One poll: the refusing job restarts with the runner, its journal untouched.
 const r=codeRepo(t),h=codeHost(t,r.cwd),{gate,execs}=codeGate(r.codeA),released=[];r.at(r.a,r.b);heldJournal(h,bound);h.setJobs([bound]);
 const before=readFileSync(join(h.home,"rel_held.json"),"utf8");
 await h.poll(gate,async c=>{released.push(c.job.id);});
 assert.equal(execs.length,1);assert.equal(r.head(),r.b);assert.equal(h.record().state,"restart");assert.equal(h.record().heldJob,"rel_held");
 assert.deepEqual(codeSends(h).map(s=>[s.subject,s.requestId]),[[HELD_SUBJECT,`runner-code-${CODE_RUN}-${r.codeA.digest.slice(0,12)}-${r.codeB.digest.slice(0,12)}-restart-held-rel_held`]]);
 assert.equal(readFileSync(join(h.home,"rel_held.json"),"utf8"),before);assert.equal(h.claims().length,0);
 // Prepared or integrated with bound inputs: draining, no exec, and the job is still run.
 for(const phase of ["prepared","integrated"]){
  const r=codeRepo(t),h=codeHost(t,r.cwd),{gate,execs}=codeGate(r.codeA),released=[];r.at(r.a,r.b);heldJournal(h,bound,{phase});h.setJobs([bound]);
  await h.poll(gate,async c=>{released.push(c.job.id);});
  assert.equal(execs.length,0,phase);assert.equal(r.head(),r.a,phase);assert.equal(h.record().state,"draining",phase);assert.deepEqual(codeSends(h).map(s=>s.subject),[DRAINING_SUBJECT],phase);assert.deepEqual(released,["rel_held"],phase);
 }
 // After the restart: current code, the refusing job goes to the release path and nothing restarts again.
 {
  const r=codeRepo(t),h=codeHost(t,r.cwd),released=[];r.at(r.b,r.b);heldJournal(h,bound);h.setJobs([bound]);
  const {gate,execs}=codeGate(r.codeB,{marker:r.codeB.digest,restartedFrom:r.codeA.digest});
  await h.poll(gate,async c=>{released.push([c.job.id,c.job.inputsDigest,readFileSync(c.journalPath,"utf8")]);});
  assert.deepEqual(released,[["rel_held","f".repeat(64),before]]);assert.equal(execs.length,0);assert.equal(h.record().state,"current");assert.equal(h.claims().length,0);
 }
});
test("select1 a docs-only job on a base older than the tip selects the docs checks only",async()=>{
 const m=matrixRepo(),docs=m.accept(1,"docs/a.md","a\n");ignorePrerequisites(m.f.cwd);placePrerequisites(m.f.cwd);
 const tip=moveTip(m);assert.notEqual(tip,m.base);assert.equal(docs.baseCommit,m.base);assert.deepEqual(checkIds(docs.plan),["npm-unit"]);
 const a=matrixFake(docs),c=batchConfig({f:m.f,lead:docs,members:[]},1);
 const r=await runRelease(c,a);assert.equal(r.outcome,"released");assert.ok(!a.calls.some(x=>x.startsWith("batch-")));
 assert.equal(a.verifies.length,1);const handed=a.verifies[0];
 assert.equal(handed.integratedCommit,r.commit);assert.notEqual(r.commit,docs.commit);
 assert.deepEqual(handed.selection,{base:tip,paths:["docs/a.md"]});assert.equal(batchJournal(c).expected,tip);
 assert.deepEqual(handed.plan,docs.plan,"the job's approved plan is handed over unchanged");
 const h=await hostPlan(m,handed);
 // The context names the tip beside the job's bound base; the plan keeps the base and gains no field.
 assert.equal(h.context.selectionBaseCommit,tip);assert.deepEqual(h.context.selectionPaths,["docs/a.md"]);assert.equal(h.context.baseCommit,m.base);assert.equal(h.context.commit,r.commit);
 assert.deepEqual(checkIds(h.plan),["npm-unit"]);assert.deepEqual(h.plan.checks,docs.plan.checks);assert.deepEqual(h.plan.changed,["docs/a.md"]);
 assert.equal(h.plan.baseCommit,m.base);assert.equal(h.plan.commit,r.commit);assert.deepEqual(Object.keys(h.plan).sort(),Object.keys(docs.plan).sort());
 assert.deepEqual(h.record.selection,{rule:"integration-tip",baseCommit:m.base,selectionBaseCommit:tip,selectionPaths:["docs/a.md"]});
 assert.match(h.stderr,new RegExp(`^Selected checks from the integration tip ${tip}\n`));
 // The run command is unchanged: plan path and attempt directory, no selection argument.
 assert.equal(h.started.length,1);assert.deepEqual(h.started[0].slice(0,3),["node","scripts/verify-matrix.mjs","run"]);assert.deepEqual(h.started[0].filter(x=>x.startsWith("--")),["--priority","--item","--host-wait-minutes"]);
 // Selected from the job's base, the same integrated commit runs the hub checks of the release the tip moved through.
 const before=integratedPlan(m,docs,r.commit);
 assert.deepEqual(checkIds(before),["go-race","go-test","go-vet","npm-unit"]);assert.deepEqual(before.changed,["docs/a.md","hub/internal/store/store.go"]);
});
test("select2 a Go job on the same moved tip still selects Go",async()=>{
 const m=matrixRepo(),code=m.accept(1,"hub/internal/api/api.go","package api\n\nvar Code = 1\n");ignorePrerequisites(m.f.cwd);placePrerequisites(m.f.cwd);
 const tip=moveTip(m,"docs/released.md","released\n");
 const a=matrixFake(code),c=batchConfig({f:m.f,lead:code,members:[]},1);
 const r=await runRelease(c,a);assert.equal(r.outcome,"released");
 const handed=a.verifies[0];assert.deepEqual(handed.selection,{base:tip,paths:["hub/internal/api/api.go"]});
 const h=await hostPlan(m,handed);
 assert.deepEqual(checkIds(h.plan),["go-race","go-test","go-vet"]);assert.deepEqual(h.plan.checks,code.plan.checks);assert.deepEqual(race(h.plan).slice(-1),["./internal/api"]);
 assert.deepEqual(checkIds(integratedPlan(m,code,r.commit)),["go-race","go-test","go-vet","npm-unit"]);
});
test("select3 a two-job docs batch on a base older than the tip selects the docs checks only",async()=>{
 const m=matrixRepo(),lead=m.accept(1,"docs/a.md","a\n"),member=acceptDocs(m,2,"docs/b.md","b\n");ignorePrerequisites(m.f.cwd);placePrerequisites(m.f.cwd);
 const tip=moveTip(m);assert.equal(lead.baseCommit,m.base);assert.equal(member.baseCommit,m.base);assert.equal(batchMismatch(lead,member),"");
 const a=matrixFake(lead),c=batchConfig({f:m.f,lead,members:[member]},2);
 const r=await runRelease(c,a);assert.equal(r.outcome,"released");
 assert.deepEqual(a.calls.filter(x=>x==="verify"||x.startsWith("batch-")),["batch-open","batch-add:tqe_m1","batch-add:tqe_m2","verify"]);
 const journal=batchJournal(c);assert.deepEqual(journal.batch.jobs.map(j=>j.jobId),["rel_m1","rel_m2"]);assert.equal(journal.batch.base,tip);
 assert.equal(a.verifies.length,1);const handed=a.verifies[0];
 assert.equal(handed.integratedCommit,r.commit);assert.deepEqual(handed.selection,{base:tip,paths:["docs/a.md","docs/b.md"]});
 assert.deepEqual(git(m.f.cwd,"diff","--name-only",tip,r.commit).split("\n"),["docs/a.md","docs/b.md"]);
 const h=await hostPlan(m,handed);
 assert.equal(h.context.selectionBaseCommit,tip);assert.deepEqual(h.context.selectionPaths,["docs/a.md","docs/b.md"]);assert.equal(h.context.baseCommit,m.base);
 assert.deepEqual(checkIds(h.plan),["npm-unit"]);assert.deepEqual(h.plan.changed,["docs/a.md","docs/b.md"]);assert.equal(h.plan.baseCommit,m.base);
 assert.equal(batchPlanCovers(h.plan,handed.batchCovers),null);assert.equal(batchPlanCovers(h.plan,covers(lead,member)),null);assert.equal(h.started.length,1);
 assert.deepEqual(checkIds(integratedPlan(m,handed,r.commit)),["go-race","go-test","go-vet","npm-unit"]);
});
test("select4 a batch member's owned paths outside its diff stay selected and covered",async()=>{
 const m=matrixRepo(),lead=m.accept(1,"hub/internal/store/store.go","package store\n\nvar Lead = 1\n"),member=m.accept(2,"hub/internal/api/api.go","package api\n\nvar Member = 1\n");
 // The member also owns a package its commit does not change, so its accepted go-race names it.
 member.plan=planWithPreservation({operationKey:"fixture-2",repository:"fixture",baseCommit:m.base,commit:member.commit,owned:["hub/cmd/tt/main.go","hub/internal/api/api.go"],verifierAgentId:"agt_verifier",verifierRunId:"run_verifier",approvedMatrixDigest:m.approved,matrixApprovalMessageSeq:9},m.f.cwd).plan;
 assert.deepEqual(member.plan.changed,["hub/internal/api/api.go"]);assert.deepEqual(race(member.plan).slice(-2),["./cmd/tt","./internal/api"]);
 ignorePrerequisites(m.f.cwd);placePrerequisites(m.f.cwd);const tip=moveTip(m,"docs/released.md","released\n");
 const a=matrixFake(lead),c=batchConfig({f:m.f,lead,members:[member]},2);
 const r=await runRelease(c,a);assert.equal(r.outcome,"released");assert.equal(a.verifies.length,1);
 const handed=a.verifies[0];
 assert.deepEqual(handed.selection,{base:tip,paths:["hub/cmd/tt/main.go","hub/internal/api/api.go","hub/internal/store/store.go"]});
 const h=await hostPlan(m,handed);
 assert.deepEqual(checkIds(h.plan),["go-race","go-test","go-vet"]);assert.deepEqual(race(h.plan).slice(-3),["./cmd/tt","./internal/api","./internal/store"]);
 assert.deepEqual(h.plan.changed,["hub/cmd/tt/main.go","hub/internal/api/api.go","hub/internal/store/store.go"]);
 assert.equal(batchPlanCovers(h.plan,handed.batchCovers),null);assert.equal(batchPlanCovers(h.plan,covers(lead,member)),null);assert.equal(h.started.length,1);
});
test("select5 a job or batch whose changed paths cannot be read hands no selection and selects from the job's base",async()=>{
 const m=matrixRepo(),docs=m.accept(1,"docs/a.md","a\n"),member=acceptDocs(m,2,"docs/b.md","b\n");ignorePrerequisites(m.f.cwd);placePrerequisites(m.f.cwd);
 moveTip(m);
 for(const plan of [{...docs.plan,changed:undefined},{...docs.plan,changed:"docs/a.md"},{...docs.plan,owned:undefined}]){
  git(m.f.cwd,"checkout","--quiet","--detach","tasks-hub");const before=git(m.f.cwd,"rev-parse","refs/heads/tasks-hub");
  const job={...docs,plan},a=matrixFake(job),c=batchConfig({f:m.f,lead:job,members:[]},1);
  const r=await runRelease(c,a);assert.equal(r.outcome,"released");
  const handed=a.verifies[0];assert.ok(!("selection" in handed));
  if(plan.owned){
   const h=await hostPlan(m,handed);
   assert.ok(!("selectionBaseCommit" in h.context)&&!("selectionPaths" in h.context));assert.equal(h.context.baseCommit,m.base);
   assert.deepEqual(checkIds(h.plan),["go-race","go-test","go-vet","npm-unit"]);assert.equal(h.record.selection,undefined);assert.doesNotMatch(h.stderr,/Selected checks from/);
  }
  // The next case integrates the same job again from the tip as it was.
  git(m.f.cwd,"checkout","--quiet","--detach",before);git(m.f.cwd,"update-ref","refs/heads/tasks-hub",before);
 }
 // A batch with a member whose plan names no changed paths, or whose record is gone, falls back whole.
 for(const members of [[{...member,plan:{...member.plan,changed:undefined}}],null]){
  const before=git(m.f.cwd,"rev-parse","refs/heads/tasks-hub");
  const a=matrixFake(docs),c=batchConfig({f:m.f,lead:docs,members:members||[member]},2);
  if(!members){const add=a.batch;a.batch=async(...x)=>{const out=await add(...x);if(x[0]==="batch-add"&&x[1].entryId==="tqe_m2")c.batch.candidates=[];return out;};}
  const r=await runRelease(c,a);assert.equal(r.outcome,"released");
  assert.deepEqual(batchJournal(c).batch.jobs.map(j=>j.jobId),["rel_m1","rel_m2"]);
  const handed=a.verifies[0];assert.ok(!("selection" in handed),members?"unreadable member plan":"missing member record");
  git(m.f.cwd,"checkout","--quiet","--detach",before);git(m.f.cwd,"update-ref","refs/heads/tasks-hub",before);
 }
});
test("g1 a generation advanced between claim and fence is adopted once and the release publishes",async()=>{
 const f=fixture(),commit=change(f,"client/a.js","a"),a=advancing([2]),c=config(f,claimed(f,commit));
 const receipt=await runRelease(c,a);
 assert.equal(receipt.outcome,"released");assert.deepEqual(a.calls,["merged","deploy:tailos","finish"]);assert.ok(!a.calls.includes("refuse"));
 assert.equal(a.rereads,1);assert.equal(git(f.cwd,"rev-parse","tasks-hub"),commit);
 const journal=journalAt(c);assert.equal(journal.phase,"complete");assert.equal(journal.generationAdoptions,1);assert.equal(journal.refusalReason,undefined);
});
test("g1 a claim that is no longer this run's is a lost fence with no effects, and other check failures are not re-read",async()=>{
 const f=fixture(),commit=change(f,"client/a.js","a"),a=advancing([2],false),c=config(f,claimed(f,commit));
 a.refuse=async()=>{a.calls.push("refuse");throw stale();};
 await assert.rejects(runRelease(c,a));
 assert.deepEqual(a.calls,["refuse"],"one refuse call, which the hub answers for the claim it has");assert.equal(a.rereads,2,"one re-read for the check and one for the refuse");
 const journal=journalAt(c);assert.equal(journal.phase,"refusing");assert.equal(journal.refusalReason,"release fence lost");assert.deepEqual(journal.effects,[]);assert.notEqual(journal.published,true);assert.equal(journal.generationAdoptions,undefined);
 assert.equal(git(f.cwd,"rev-parse","tasks-hub"),f.base);
 const g=fixture(),b=fake(),d=config(g,claimed(g,change(g,"client/a.js","a")));b.rereads=0;b.fence=async()=>false;b.adoptGeneration=async()=>{b.rereads++;return true;};
 await assert.rejects(runRelease(d,b),/release fence lost/);assert.equal(b.rereads,0);assert.deepEqual(b.calls,[]);assert.ok(!existsSync(d.journalPath));
});
test("g1 no loop: a check still answered generation changed after the one re-read is a lost fence",async()=>{
 const f=fixture(),a=advancing([1,2,3,4,5,6]),c=config(f,claimed(f,change(f,"client/a.js","a")));
 await assert.rejects(runRelease(c,a),/release fence lost/);
 assert.equal(a.fences,2);assert.equal(a.rereads,1);assert.deepEqual(a.calls,[]);assert.ok(!existsSync(c.journalPath));assert.equal(git(f.cwd,"rev-parse","tasks-hub"),f.base);
});
test("g2 a refuse answered generation changed is sent once more at the re-read generation",async()=>{
 const f=fixture(),a=advancing([]),c=config(f,refusable(f));let refuses=0,escalation;
 a.refuse=async()=>{a.calls.push("refuse");if(++refuses===1)throw stale();};a.escalate=async d=>{escalation=d;a.calls.push("escalate");};
 await assert.rejects(runRelease(c,a),/Release refused before publication/);
 assert.deepEqual(a.calls,["refuse","refuse","escalate"]);assert.equal(a.rereads,1);assert.deepEqual(escalation,{jobId:"rel_fixture",outcome:"refused",reason:"Release binding mismatch"});
 const journal=journalAt(c);assert.equal(journal.phase,"refused");assert.equal(journal.refuseFailure,undefined);assert.equal(journal.generationAdoptions,1);assert.equal(journal.refusalReason,"Release binding mismatch");
});
test("g2 a journal left refusing by a failed refuse is resumed by the next poll and completes the refusal",async()=>{
 const f=fixture(),a=advancing([]),j=refusable(f),c=config(f,j);
 a.refuse=async()=>{a.calls.push("refuse");throw stale();};
 await assert.rejects(runRelease(c,a));
 assert.deepEqual(a.calls,["refuse","refuse"],"no loop: one retry");assert.equal(a.rereads,1);
 const stuck=journalAt(c);assert.equal(stuck.phase,"refusing");assert.equal(stuck.refuseFailure,"unclassified");assert.equal(stuck.refusalReason,"Release binding mismatch");
 // The next poll: the same claim, read again at the hub's generation.
 const head=git(f.cwd,"rev-parse","HEAD"),b=advancing([]);let escalation;b.escalate=async d=>{escalation=d;b.calls.push("escalate");};
 b.verifyIntegrated=async()=>{throw new Error("a resumed refusal starts no matrix run");};
 await assert.rejects(runRelease(c,b),/Release refused before publication/);
 assert.deepEqual(b.calls,["refuse","escalate"]);assert.equal(b.fences,1,"only the entry check");assert.deepEqual(escalation,{jobId:"rel_fixture",outcome:"refused",reason:"Release binding mismatch"});
 const done=journalAt(c);assert.equal(done.phase,"refused");assert.equal(done.refuseFailure,undefined);assert.equal(done.refuseRecovered,"unclassified");assert.equal(done.refusalReason,"Release binding mismatch");
 assert.equal(git(f.cwd,"rev-parse","HEAD"),head);assert.equal(git(f.cwd,"rev-parse","tasks-hub"),f.base);
 // A refuse that fails again leaves it refusing for the poll after.
 writeFileSync(c.journalPath,JSON.stringify(stuck));const again=advancing([]);again.refuse=async()=>{again.calls.push("refuse");throw new Error("hub unreachable");};
 await assert.rejects(runRelease(c,again),/hub unreachable/);assert.deepEqual(again.calls,["refuse"]);assert.equal(again.rereads,0);assert.equal(journalAt(c).phase,"refusing");
});
test("g3 a refusing journal of another run, with effects, published or with no failed refuse is never resumed",async()=>{
 const f=fixture(),j=refusable(f),c=config(f,j);
 const stuck={version:1,jobId:j.id,commit:j.commit,agentId:j.agentId,runId:j.runId,phase:"refusing",refusalReason:"release fence lost",refuseFailure:"tt deployment refuse exit 1",effects:[]};
 for(const [name,change] of [["another run",{runId:"run_other"}],["another agent",{agentId:"agt_other"}],["an effect",{effects:[{target:"tailos",release:"r",state:"attempting"}]}],["published",{published:true}],["no failed refuse",{refuseFailure:undefined}],["another pause generation",{pauseGeneration:7}]]){
  writeFileSync(c.journalPath,JSON.stringify({...stuck,...change}));const a=advancing([]);
  await assert.rejects(runRelease(c,a),/Ambiguous journal requires handler reconciliation/,name);assert.deepEqual(a.calls,[],name);assert.equal(a.rereads,0,name);
  assert.deepEqual(journalAt(c),JSON.parse(JSON.stringify({...stuck,...change})),name+": journal untouched");
 }
 // A resumed refusal whose entry check finds the claim gone refuses nothing.
 writeFileSync(c.journalPath,JSON.stringify(stuck));const lost=advancing([1],false);
 await assert.rejects(runRelease(c,lost),/release fence lost/);assert.deepEqual(lost.calls,[]);assert.equal(journalAt(c).phase,"refusing");
});
test("g3 once the release is published or an effect is journaled a generation change is never adopted",async()=>{
 // Fence calls of a fast-forward release: entry, start, publish, prepare, deploy.
 for(const [at,published,effects] of [[4,true,0],[5,true,1]]){
  const f=fixture(),a=advancing([at]),c=config(f,claimed(f,change(f,"client/a.js","a")));
  await assert.rejects(runRelease(c,a));
  assert.equal(a.rereads,0,`fence call ${at}`);assert.ok(!a.calls.includes("refuse"));
  const journal=journalAt(c);assert.equal(journal.published,published);assert.equal(journal.effects.length,effects);assert.equal(journal.generationAdoptions,undefined);assert.equal(journal.phase,"blocked");
 }
});
test("g1 the host adapter names the hub's generation changed, re-reads once and adopts only its own exact claim",async()=>{
 const n=nativeFixture(hubJob(3,{integratedVerification:{commit:"b".repeat(40)}})),adapter=new HostAdapter(n.config,hubJob(2));
 assert.equal(await adapter.fence(),"generation-changed");assert.equal(adapter.job.generation,2,"a failed check adopts nothing");
 assert.equal(await adapter.adoptGeneration(),true);assert.equal(adapter.job.generation,3);assert.equal(await adapter.fence(),true);
 assert.deepEqual(n.calls(),["deployment check 2","deployment get","deployment check 3"]);
 assert.equal(await adapter.adoptGeneration(),false,"a generation that did not advance is not adopted");
 // Another run, another agent, another pause generation, a changed pin or a job no longer claimed: never adopted.
 for(const [name,other] of [["run",{runId:"run_other"}],["agent",{agentId:"agt_other"}],["pause",{pauseGeneration:2}],["commit",{commit:"d".repeat(40)}],["verified again",{state:"verified",agentId:undefined,runId:undefined}],["refused",{state:"refused"}],["merged",{state:"merged"}]]){
  const m=nativeFixture(hubJob(3,other)),stale=new HostAdapter(m.config,hubJob(2));
  assert.equal(await stale.fence(),"generation-changed",name);assert.equal(await stale.adoptGeneration(),false,name);assert.equal(stale.job.generation,2,name);assert.equal(stale.job.runId,"run_fixture",name);
 }
 // Any other check failure, another conflict included, is a plain lost fence.
 const p=nativeFixture(hubJob(3),{conflict:"conflict: release: project generation changed"});assert.equal(await new HostAdapter(p.config,hubJob(2)).fence(),false);
 const q=nativeFixture(hubJob(3),{conflict:"conflict: release: job rel_fixture is claimed by another run"});assert.equal(await new HostAdapter(q.config,hubJob(2)).fence(),false);
});
test("g2 g3 through the host adapter: the stuck check and refuse of the incident end in a refusal at the re-read generation, and never for another run",async()=>{
 const f=fixture(),commit=change(f,"client/a.js","a"),mine={baseCommit:f.base,commit,plan:{commit:f.base}};
 // The handler's import moved the job from 2 to 3 while this run still held 2.
 const n=nativeFixture(hubJob(3,mine)),adapter=new HostAdapter({...n.config,cwd:f.cwd},hubJob(2,mine));let escalation;adapter.escalate=async d=>{escalation=d;};
 const c={...config(f,adapter.job),journalPath:join(n.home,"rel_fixture.json")};
 await assert.rejects(runRelease(c,adapter),/Release refused before publication/);
 assert.deepEqual(n.calls(),["deployment check 2","deployment get","deployment check 3","deployment check 3","deployment refuse 3"]);
 assert.equal(adapter.job.state,"refused");assert.equal(escalation.reason,"Release binding mismatch");assert.equal(journalAt(c).generationAdoptions,1);
 // The advance lands between the last check and the refuse: one re-read, one more refuse.
 const h=fixture(),late={baseCommit:h.base,commit:change(h,"client/a.js","a"),plan:{commit:h.base}},r=nativeFixture(hubJob(2,late),{advanceOn:"refuse"}),retried=new HostAdapter({...r.config,cwd:h.cwd},hubJob(2,late));retried.escalate=async()=>{};
 const e={...config(h,retried.job),journalPath:join(r.home,"rel_fixture.json")};
 await assert.rejects(runRelease(e,retried),/Release refused before publication/);
 assert.deepEqual(r.calls(),["deployment check 2","deployment check 2","deployment refuse 2","deployment get","deployment refuse 3"]);assert.equal(retried.job.state,"refused");assert.equal(journalAt(e).phase,"refused");
 // The same advance, but the claim went to another run: no adoption, and the refuse stays at the stale generation, which the hub rejects.
 const g=fixture(),other={baseCommit:g.base,commit:change(g,"client/a.js","a")},m=nativeFixture(hubJob(3,{...other,runId:"run_other"})),lost=new HostAdapter({...m.config,cwd:g.cwd},hubJob(2,other));
 const d={...config(g,lost.job),journalPath:join(m.home,"rel_fixture.json")};
 await assert.rejects(runRelease(d,lost),/release fence lost/);
 assert.deepEqual(m.calls(),["deployment check 2","deployment get"]);assert.equal(lost.job.generation,2);assert.ok(!existsSync(d.journalPath));assert.equal(git(g.cwd,"rev-parse","tasks-hub"),g.base);
});
// A stale deployer heartbeat (wi_ad646ec936acb9bc, f1-f4). beating answers
// "heartbeat-stale" on the listed fence calls (1-based), else true; the fence
// calls of a fast-forward release are entry, start, publish, prepare, deploy.
const beating=staleCalls=>{const a=fake();a.fences=0;a.fence=async()=>staleCalls.includes(++a.fences)?"heartbeat-stale":true;return a;};
const HB_START="2026-11-09T15:00:00.000Z",MIN=60000,HB_BOUND="release fence lost: deployment heartbeat stale for 15 min";
const heartbeatFile=c=>c.journalPath+".heartbeat-wait";
const heartbeatClock=t=>{const now=heartbeatWait.now;let at=Date.parse(HB_START);heartbeatWait.now=()=>at;t.after(()=>{heartbeatWait.now=now;});return ms=>{at=Date.parse(HB_START)+ms;};};
const heartbeatWaiting=(id,since=HB_START)=>({jobId:id,outcome:"waiting_heartbeat",heartbeat:{since,boundMs:15*MIN}});
test("h1 a fence check refused for a stale heartbeat before publication waits with its claim, and the next passing check goes on from its journal",async t=>{
 const at=heartbeatClock(t);
 for(const call of [1,2,3]){
  at(0);const f=fixture(),commit=change(f,"client/a.js","a"),j=claimed(f,commit),c=config(f,j),a=beating([call]);
  assert.deepEqual(await runRelease(c,a),heartbeatWaiting(j.id),`check ${call}`);
  assert.equal(a.fences,call);assert.deepEqual(a.calls,[],"nothing refused, merged, deployed or escalated");assert.equal(git(f.cwd,"rev-parse","tasks-hub"),f.base);
  assert.deepEqual(JSON.parse(readFileSync(heartbeatFile(c),"utf8")),{version:1,jobId:j.id,agentId:"agt_fixture",runId:"run_fixture",reconciliations:0,since:HB_START,boundMs:15*MIN});
  assert.equal(statSync(heartbeatFile(c)).mode&0o777,0o600);
  // A new job has no journal yet and gets none; a check refused just before publication leaves the resumable inputs wait.
  if(call<3)assert.ok(!existsSync(c.journalPath),`check ${call}`);
  else{const journal=journalAt(c);assert.equal(journal.phase,"waiting_inputs");assert.notEqual(journal.published,true);assert.notEqual(journal.mergedSent,true);assert.deepEqual(journal.effects,[]);assert.equal(journal.refusalReason,undefined);assert.equal(journal.failure,undefined);}
  // The host lock was released, so the next poll checks again; it passes, ends the wait and releases.
  at(5*MIN);const b=beating([]),receipt=await runRelease(c,b);
  assert.equal(receipt.outcome,"released");assert.deepEqual(b.calls,["merged","deploy:tailos","finish"]);assert.equal(journalAt(c).phase,"complete");
  assert.ok(!existsSync(heartbeatFile(c)),"a passing check ends the wait");assert.equal(git(f.cwd,"rev-parse","tasks-hub"),commit);
 }
});
test("h2 the wait is bounded at 15 minutes from its first refusal, also across a restart, and then the job is refused with that reason",async t=>{
 const at=heartbeatClock(t),bound=heartbeatWait.boundMs;t.after(()=>{heartbeatWait.boundMs=bound;});
 const f=fixture(),commit=change(f,"client/a.js","a"),j=claimed(f,commit),c=config(f,j);
 assert.deepEqual(await runRelease(c,beating([3])),heartbeatWaiting(j.id));
 const saved=readFileSync(heartbeatFile(c),"utf8");
 // Each later poll is a restarted runner: it reads the saved start and bound, which a bound changed in code since does not move.
 heartbeatWait.boundMs=60*MIN;
 for(const ms of [MIN,14*MIN,15*MIN-1]){
  at(ms);const a=beating([1,2,3,4,5]);
  assert.deepEqual(await runRelease(c,a),heartbeatWaiting(j.id),`${ms} ms`);assert.equal(a.fences,1,"the entry check waits with nothing touched");assert.deepEqual(a.calls,[]);
  assert.equal(readFileSync(heartbeatFile(c),"utf8"),saved);assert.equal(journalAt(c).phase,"waiting_inputs");
 }
 // At the bound the entry check goes on to the next one, under the host lock; still refused, the job is refused unpublished.
 at(15*MIN);const a=beating([1,2,3,4,5]);let escalation;a.escalate=async d=>{escalation=d;a.calls.push("escalate");};
 await assert.rejects(runRelease(c,a),/Release refused before publication/);
 assert.equal(a.fences,2);assert.deepEqual(a.calls,["refuse","escalate"]);assert.deepEqual(escalation,{jobId:j.id,outcome:"refused",reason:HB_BOUND});
 const journal=journalAt(c);assert.equal(journal.phase,"refused");assert.equal(journal.refusalReason,HB_BOUND);assert.deepEqual(journal.failure,{step:"fence",reason:HB_BOUND});assert.deepEqual(journal.effects,[]);assert.notEqual(journal.published,true);
 assert.equal(git(f.cwd,"rev-parse","tasks-hub"),f.base);assert.ok(!existsSync(heartbeatFile(c)),"the bound refusal removes the wait");
 // A check that passes at the bound ends the wait instead, and the release goes on.
 heartbeatWait.boundMs=bound;at(0);const g=fixture(),later=change(g,"client/a.js","a"),d=config(g,claimed(g,later));
 assert.equal((await runRelease(d,beating([2]))).outcome,"waiting_heartbeat");
 at(20*MIN);const b=beating([1]);assert.equal((await runRelease(d,b)).outcome,"released");assert.equal(b.fences,6,"the stale entry check, then every check of a release");assert.ok(!b.calls.includes("refuse"));assert.ok(!existsSync(heartbeatFile(d)));
});
test("h3 a passing check ends the wait, so a later stale heartbeat starts a new one with its own bound",async t=>{
 const at=heartbeatClock(t),f=fixture(),j=claimed(f,change(f,"client/a.js","a")),c=config(f,j);
 assert.deepEqual(await runRelease(c,beating([3])),heartbeatWaiting(j.id));
 // Ten minutes on, the entry and start checks pass and the one before publication is refused again: a new wait from now.
 at(10*MIN);const since=new Date(Date.parse(HB_START)+10*MIN).toISOString();
 assert.deepEqual(await runRelease(c,beating([3])),heartbeatWaiting(j.id,since));
 at(16*MIN);const a=beating([1,2,3]);assert.deepEqual(await runRelease(c,a),heartbeatWaiting(j.id,since),"six minutes into the new wait");assert.deepEqual(a.calls,[]);
 // A wait of another claim of the job is not this claim's: it starts again.
 const other=JSON.parse(readFileSync(heartbeatFile(c),"utf8"));writeFileSync(heartbeatFile(c),JSON.stringify({...other,runId:"run_other",since:HB_START}));
 at(30*MIN);assert.deepEqual(await runRelease(c,beating([1])),heartbeatWaiting(j.id,new Date(Date.parse(HB_START)+30*MIN).toISOString()));
});
test("h3 a claim that ended mid-wait leaves no wait for a later claim of the same run, while a generation adopted within the claim keeps it",async t=>{
 for(const disposition of ["set_aside","unclaimed"]){
  const at=heartbeatClock(t),f=fixture(),j=claimed(f,change(f,"client/a.js","a")),c=config(f,j);
  assert.deepEqual(await runRelease(c,beating([1])),heartbeatWaiting(j.id),disposition);assert.ok(!existsSync(c.journalPath));
  // Five minutes on, the same claim at an adopted generation: the same wait.
  at(5*MIN);assert.deepEqual(await runRelease({...c,job:{...j,generation:j.generation+1}},beating([1])),heartbeatWaiting(j.id),disposition);
  // The handler ends the claim with no journal to archive; forty minutes on the same deployer run claims the job again.
  const again={...j,generation:j.generation+3,reconciliations:[{disposition,jobId:j.id,agentId:j.agentId,runId:j.runId}]};
  assert.equal(setAsideJournal(c.journalPath,{...again,state:"verified"}),"none",disposition);
  at(45*MIN);const a=beating([1,2]),since=new Date(Date.parse(HB_START)+45*MIN).toISOString();
  assert.deepEqual(await runRelease({...c,job:again},a),heartbeatWaiting(j.id,since),disposition);assert.equal(a.fences,1);assert.deepEqual(a.calls,[],disposition);
  assert.equal(JSON.parse(readFileSync(heartbeatFile(c),"utf8")).reconciliations,1,disposition);
 }
});
test("h4 after publication or an effect a stale heartbeat is still a failure, named for its cause, and starts no wait",async t=>{
 heartbeatClock(t);
 for(const [call,effects] of [[4,0],[5,1]]){
  const f=fixture(),a=beating([call]),c=config(f,claimed(f,change(f,"client/a.js","a")));
  await assert.rejects(runRelease(c,a));
  assert.ok(!a.calls.includes("refuse"),`check ${call}`);const journal=journalAt(c);
  assert.equal(journal.published,true);assert.equal(journal.effects.length,effects);assert.equal(journal.phase,"blocked");
  assert.equal(journal.failure.reason,"release fence lost: deployment heartbeat stale");assert.equal(journal.refusalReason,undefined);assert.ok(!existsSync(heartbeatFile(c)),`check ${call}`);
 }
});
test("h5 only the hub's heartbeat stale text is a heartbeat wait; another refusal is a lost fence and ends an open wait",async t=>{
 const at=heartbeatClock(t);
 for(const [conflict,answer] of [["conflict: release: deployment heartbeat stale","heartbeat-stale"],["conflict: release: generation changed","generation-changed"],["conflict: release: available exact deployment run required",false],["conflict: release: deployment heartbeat stale for run_other",false],["conflict: release: job rel_fixture is claimed by another run",false]]){
  const n=nativeFixture(hubJob(3),{conflict});assert.equal(await new HostAdapter(n.config,hubJob(2)).fence(),answer,conflict);
 }
 // A wait is open; the next poll's start check is refused for another reason: a plain lost fence, refused, and the wait ends.
 const f=fixture(),j=claimed(f,change(f,"client/a.js","a")),c=config(f,j);
 assert.deepEqual(await runRelease(c,beating([3])),heartbeatWaiting(j.id));
 at(MIN);const a=fake();let n=0;a.fence=async()=>++n===1;
 await assert.rejects(runRelease(c,a),/Release refused before publication/);
 assert.deepEqual(a.calls,["refuse","escalate"]);assert.equal(journalAt(c).refusalReason,"release fence lost");assert.ok(!existsSync(heartbeatFile(c)));
 // A generation still changed after the one re-read is a lost fence as before, wait or not.
 const g=fixture(),d=config(g,claimed(g,change(g,"client/a.js","a"))),b=advancing([1,2,3]);
 await assert.rejects(runRelease(d,b),/release fence lost$/);assert.equal(b.rereads,1);assert.ok(!existsSync(heartbeatFile(d)));
});
test("h1 through the deployer: the hub's 409 heartbeat stale waits, one notice per job and wait names it, and the release goes on once the heartbeat is fresh",async t=>{
 const at=heartbeatClock(t),b=batchJobs([["client/a.js","a"]]),h=daemonHub(b);
 // The hub CLI answers every check with the hub's 409 while the flag file exists.
 const flag=join(h.home,"stale"),log=join(h.home,"outer.jsonl"),tt=join(h.home,"tt-heartbeat");
 writeFileSync(tt,"#!"+process.execPath+`
const fs=require('fs'),a=process.argv.slice(2);fs.appendFileSync(${JSON.stringify(log)},JSON.stringify(a)+'\\n');
if(a[0]==='deployment'&&a[1]==='check'&&fs.existsSync(${JSON.stringify(flag)})){process.stderr.write('tt: hub: 409 conflict: release: deployment heartbeat stale\\n');process.exit(1);}
const r=require('child_process').spawnSync(${JSON.stringify(h.config.tt)},a,{stdio:'inherit'});process.exit(r.status??1);`);chmodSync(tt,0o755);
 const cfg={...h.config,tt};writeFileSync(h.configPath,JSON.stringify(cfg));writeFileSync(flag,"");
 const calls=()=>readFileSync(log,"utf8").trim().split("\n").map(l=>JSON.parse(l)),sends=()=>calls().filter(a=>a[0]==="send" && a.includes("A release job waits for the deployer heartbeat"));
 const write=process.stderr.write;let err="";process.stderr.write=chunk=>{err+=chunk;return true;};
 const poll=()=>serveDeployment(cfg,{once:true,configPath:h.configPath,release:h.release});
 try{await poll();at(MIN);await poll();}finally{process.stderr.write=write;}
 assert.equal(h.read().jobs[0].state,"claimed");assert.ok(!calls().some(a=>["refuse","merged"].includes(a[1])));
 assert.equal(calls().filter(a=>a[1]==="check").length,2,"one refused check per poll");
 const notice=heartbeatWaitNotice("rel_b1",{since:HB_START,boundMs:15*MIN});
 assert.equal(sends().length,2,"each poll is a new process here, and sends the same request");
 for(const s of sends()){assert.equal(s[s.indexOf("--request-id")+1],notice.requestId);assert.equal(s[s.indexOf("--text")+1],notice.text);assert.ok(s.includes("release-job=rel_b1"));assert.ok(s.includes("wake=routine"));}
 assert.match(notice.text,/refuses its fence check with "deployment heartbeat stale"/);assert.match(notice.text,/refused with "release fence lost: deployment heartbeat stale for 15 min"/);
 assert.equal(err.split("Release waits: the hub refused the fence check for a stale deployer heartbeat").length-1,2);assert.ok(!err.includes("Release held"));
 // Another wait of the job is another notice.
 assert.notEqual(heartbeatWaitNotice("rel_b1",{since:"2026-11-09T16:00:00.000Z",boundMs:15*MIN}).requestId,notice.requestId);
 // The heartbeat is fresh again: the next poll releases from its journal and sends no further wait notice.
 rmSync(flag);at(2*MIN);await poll();
 assert.equal(h.read().jobs[0].state,"released");assert.equal(sends().length,2);assert.ok(!existsSync(join(h.home,"rel_b1.json.heartbeat-wait")));
});
// A stale heartbeat on a deployment call other than the check
// (wi_c364c054cc8757d0, k1-k4). staleHub: the real host adapter over a fake hub
// CLI holding one claimed job, a new adapter per poll as after a restart. Each
// operation in refusing (check, handler, merged, ...) is answered with its
// stderr and exit 1, by default the hub's 409 heartbeat stale. diverged moves
// tasks-hub first, so the release runs an integrated matrix; the run is stubbed
// to end at once with an eligible receipt, so the next poll sends its import.
const STALE_409="tt: hub: 409 conflict: release: deployment heartbeat stale",INPUTS_ASK="send:Import immutable inputs for this release job",MATRIX_ASK="send:Import verification for the integrated release commit";
function staleHub(t,{diverged=false}={}){
 const f=fixture(),commit=change(f,"client/a.js","a"),home=mkdtempSync(join(tmpdir(),"release-stale-call-"));t.after(()=>{for(const d of [home,f.cwd,f.origin])rmSync(d,{recursive:true,force:true});});
 if(diverged){git(f.cwd,"checkout","--quiet","tasks-hub");change(f,"client/c.js","c");}
 const tt=join(home,"tt"),log=join(home,"calls.jsonl"),jobPath=join(home,"job.json"),refusingPath=join(home,"refusing.json");
 const claimed={...job(f,commit),id:"rel_stale",itemId:"wi_0123456789abcdef",itemRevision:1,orderMessageSeq:7,generation:2,agentId:"agt_fixture",runId:"run_fixture"};
 writeFileSync(jobPath,JSON.stringify(claimed));writeFileSync(refusingPath,"{}");
 writeFileSync(tt,"#!"+process.execPath+`\nconst fs=require('fs'),a=process.argv.slice(2),flag=n=>a[a.indexOf(n)+1],op=a[0]==='send'?'send:'+flag('--subject'):a[1]||a[0];
fs.appendFileSync(${JSON.stringify(log)},JSON.stringify({op,argv:a})+'\\n');
const refused=JSON.parse(fs.readFileSync(${JSON.stringify(refusingPath)},'utf8'))[op];if(refused){fs.writeSync(2,refused+'\\n');process.exit(1);}
const job=JSON.parse(fs.readFileSync(${JSON.stringify(jobPath)},'utf8')),save=()=>{fs.writeFileSync(${JSON.stringify(jobPath)},JSON.stringify(job));console.log(JSON.stringify(job));};
if(a[0]==='send')process.exit(0);
if(op==='handler')console.log(JSON.stringify({id:'agt_0123abcd'}));
else if(op==='window')console.log('null');
else if(['get','check'].includes(op))console.log(JSON.stringify(job));
else if(op==='merged'){job.state='merged';job.generation++;job.integratedCommit=flag('--commit');save();}
else if(op==='refuse'){job.state='refused';job.generation++;save();}
else if(op==='finish'){const r=JSON.parse(fs.readFileSync(flag('--file'),'utf8'));job.state=r.outcome;job.generation++;job.receipt=r;save();}
else process.exit(2);`);chmodSync(tt,0o755);
 const saved=()=>JSON.parse(readFileSync(jobPath,"utf8")),journal=join(home,"rel_stale.json");
 const endedRun=(job,current,dir)=>{writeFileSync(join(dir,"run.json"),JSON.stringify({version:1,state:"ended",reason:"receipt"}));writeFileSync(join(dir,"receipt.json"),JSON.stringify({environment:{},checks:[{exitCode:0}]}));return false;};
 const adapter=(over={})=>Object.assign(new HostAdapter({cwd:f.cwd,tt,journalDirectory:home},saved()),{releaseTools:async()=>{},cloudflareSignIn:async()=>{},prepare:async()=>({release:"fixture-release",artifactSHA256:"b".repeat(64)}),deploy:async()=>{},check:async()=>true,rollback:async()=>true,retain:async()=>{},jobInputs:()=>({targets:{}}),launchMatrixRun:endedRun},over);
 const calls=()=>existsSync(log)?readFileSync(log,"utf8").trim().split("\n").filter(Boolean).map(l=>JSON.parse(l)):[];
 return {f,commit,home,claimed,tip:git(f.cwd,"rev-parse","refs/heads/tasks-hub"),saved,adapter,calls,ops:name=>calls().filter(c=>c.op===name),journal:()=>JSON.parse(readFileSync(journal,"utf8")),waitFile:journal+".heartbeat-wait",
  refusing:(ops,stderr=STALE_409)=>writeFileSync(refusingPath,JSON.stringify(Object.fromEntries(ops.map(op=>[op,stderr])))),
  bind:fields=>writeFileSync(jobPath,JSON.stringify({...saved(),...fields})),release:a=>runRelease({...config(f,claimed),journalPath:journal},a)};
}
const callWaiting=(id,since=HB_START,call="handler")=>({jobId:id,outcome:"waiting_heartbeat",heartbeat:{since,boundMs:15*MIN,call}});
const askId=c=>c.argv[c.argv.indexOf("--request-id")+1];
const unrefused=(h,phase)=>{
 const journal=h.journal();assert.equal(journal.phase,phase);assert.notEqual(journal.published,true);assert.notEqual(journal.mergedSent,true);assert.deepEqual(journal.effects,[]);assert.equal(journal.refusalReason,undefined);assert.equal(journal.failure,undefined);
 assert.equal(h.saved().state,"claimed");assert.equal(h.ops("refuse").length,0);assert.equal(h.ops("merged").length,0);assert.equal(git(h.f.cwd,"rev-parse","refs/heads/tasks-hub"),h.tip,"tasks-hub not moved");
};
test("hc1 the inputs import request's handler lookup refused for a stale heartbeat before publication waits with its claim, and the next poll sends the request under its id",async t=>{
 const at=heartbeatClock(t),h=staleHub(t);h.refusing(["handler"]);
 assert.deepEqual(await h.release(h.adapter()),callWaiting("rel_stale"));
 unrefused(h,"waiting_inputs");assert.equal(h.ops("handler").length,1);assert.equal(h.ops(INPUTS_ASK).length,0);
 assert.deepEqual(JSON.parse(readFileSync(h.waitFile,"utf8")),{version:1,jobId:"rel_stale",agentId:"agt_fixture",runId:"run_fixture",reconciliations:0,since:HB_START,boundMs:15*MIN,call:"handler"});
 assert.equal(statSync(h.waitFile).mode&0o777,0o600);
 // The heartbeat is fresh again: the next poll sends the request under its id, and a poll with no stale refusal ends the wait.
 at(5*MIN);h.refusing([]);assert.deepEqual(await h.release(h.adapter()),{jobId:"rel_stale",outcome:"waiting_inputs"});
 assert.deepEqual(h.ops(INPUTS_ASK).map(askId),[`rel_stale-g2-inputs-${h.commit}`]);assert.ok(!existsSync(h.waitFile));
 h.bind({inputsCommit:h.commit,inputsDigest:"d".repeat(64)});
 assert.equal((await h.release(h.adapter())).outcome,"released");assert.equal(h.saved().state,"released");assert.equal(h.ops("refuse").length,0);
});
test("hc1 the integrated matrix import request's handler lookup refused for a stale heartbeat waits in its matrix phase, and the next poll sends the import under its id",async t=>{
 const at=heartbeatClock(t),h=staleHub(t,{diverged:true});h.refusing(["handler"]);
 at(-MIN);assert.deepEqual(await h.release(h.adapter()),{jobId:"rel_stale",outcome:"waiting_matrix"},"the matrix run starts");assert.equal(h.ops("handler").length,0);
 at(0);assert.deepEqual(await h.release(h.adapter()),callWaiting("rel_stale"));
 unrefused(h,"waiting_matrix");assert.equal(h.ops("handler").length,1);assert.equal(h.ops(MATRIX_ASK).length,0);assert.ok(existsSync(h.waitFile));
 at(5*MIN);h.refusing([]);assert.deepEqual(await h.release(h.adapter()),{jobId:"rel_stale",outcome:"waiting_matrix"});
 assert.deepEqual(h.ops(MATRIX_ASK).map(askId),[`rel_stale-integrated-matrix-${h.journal().integrated}`]);assert.notEqual(h.journal().integrated,h.commit);assert.ok(!existsSync(h.waitFile));
});
test("hc2 a handler refusal and the check refusals after it are one wait: one file, one notice and one bound from the first refusal",async t=>{
 const at=heartbeatClock(t),h=staleHub(t);h.refusing(["handler"]);
 const first=await h.release(h.adapter());assert.deepEqual(first,callWaiting("rel_stale"));const saved=readFileSync(h.waitFile,"utf8");
 // The next poll's check is refused too: the same wait, untouched, and the same notice.
 at(5*MIN);h.refusing(["check","handler"]);const second=await h.release(h.adapter());assert.deepEqual(second,callWaiting("rel_stale"));
 assert.equal(h.ops("check").length,3,"two checks of the first poll, the refused entry check of the second");assert.equal(h.ops("handler").length,1);assert.equal(readFileSync(h.waitFile,"utf8"),saved);
 const notice=heartbeatWaitNotice("rel_stale",first.heartbeat);assert.deepEqual(heartbeatWaitNotice("rel_stale",second.heartbeat),notice);
 assert.match(notice.text,/refuses its tt deployment handler call with "deployment heartbeat stale"/);assert.match(notice.text,/refused with "release fence lost: deployment heartbeat stale for 15 min"/);
 // A passing check alone does not end a wait a call was refused in: the handler, still refused, keeps the first start.
 at(10*MIN);h.refusing(["handler"]);assert.deepEqual(await h.release(h.adapter()),callWaiting("rel_stale"));assert.equal(readFileSync(h.waitFile,"utf8"),saved);
 // At the bound from the first refusal, the handler still refused refuses the job unpublished with the check's reason.
 at(15*MIN);await assert.rejects(h.release(h.adapter()),/Release refused before publication/);
 const journal=h.journal();assert.equal(journal.phase,"refused");assert.equal(journal.refusalReason,HB_BOUND);assert.deepEqual(journal.failure,{step:"inputs",reason:HB_BOUND});assert.deepEqual(journal.effects,[]);
 assert.equal(h.saved().state,"refused");assert.equal(h.ops("refuse").length,1);assert.equal(h.ops(INPUTS_ASK).length,0);assert.ok(!existsSync(h.waitFile));assert.equal(git(h.f.cwd,"rev-parse","refs/heads/tasks-hub"),h.f.base);
});
test("hc3 a handler refusal's bound holds across runner restarts, and a check still refused at that bound refuses the job",async t=>{
 const at=heartbeatClock(t),bound=heartbeatWait.boundMs;t.after(()=>{heartbeatWait.boundMs=bound;});
 const h=staleHub(t);h.refusing(["handler"]);assert.deepEqual(await h.release(h.adapter()),callWaiting("rel_stale"));const saved=readFileSync(h.waitFile,"utf8");
 // Each poll is a new adapter, as a restarted runner, and reads the saved start and bound, which a bound changed in code since does not move.
 heartbeatWait.boundMs=60*MIN;h.refusing(["check","handler"]);
 for(const ms of [MIN,14*MIN,15*MIN-1]){at(ms);assert.deepEqual(await h.release(h.adapter()),callWaiting("rel_stale"),`${ms} ms`);assert.equal(readFileSync(h.waitFile,"utf8"),saved);unrefused(h,"waiting_inputs");}
 at(15*MIN);await assert.rejects(h.release(h.adapter()),/Release refused before publication/);
 const journal=h.journal();assert.equal(journal.refusalReason,HB_BOUND);assert.deepEqual(journal.failure,{step:"fence",reason:HB_BOUND});assert.equal(h.saved().state,"refused");assert.ok(!existsSync(h.waitFile));
 // A poll with no stale refusal ends a call's wait instead, and a later refusal starts a new one with its own bound.
 const g=staleHub(t);at(0);g.refusing(["handler"]);await g.release(g.adapter());
 at(20*MIN);g.refusing([]);heartbeatWait.boundMs=bound;assert.equal((await g.release(g.adapter())).outcome,"waiting_inputs");assert.ok(!existsSync(g.waitFile));
 at(25*MIN);g.refusing(["handler"]);assert.deepEqual(await g.release(g.adapter()),callWaiting("rel_stale",new Date(Date.parse(HB_START)+25*MIN).toISOString()));
});
test("hc4 after publication or an effect a stale heartbeat on another call is a failure as before and starts no wait, and any other refusal is handled as today",async t=>{
 heartbeatClock(t);
 // merged refused once the release is published: blocked for reconciliation, never refused or waiting.
 const p=staleHub(t);p.bind({inputsCommit:p.commit,inputsDigest:"d".repeat(64)});p.refusing(["merged"]);
 await assert.rejects(p.release(p.adapter()));
 let journal=p.journal();assert.equal(journal.published,true);assert.equal(journal.phase,"blocked");assert.equal(journal.refusalReason,undefined);assert.equal(p.ops("refuse").length,0);assert.ok(!existsSync(p.waitFile));
 // The rollback bug request's handler lookup after a failed live check: rolled back as before, its request not sent, and no wait.
 const e=staleHub(t);e.bind({inputsCommit:e.commit,inputsDigest:"d".repeat(64)});e.refusing(["handler"]);
 await assert.rejects(e.release(e.adapter({check:async()=>false})));
 journal=e.journal();assert.equal(journal.phase,"blocked");assert.equal(journal.outcome,"rolled_back");assert.equal(journal.effects.length,1);assert.equal(journal.revert.bugRequestId,undefined);assert.ok(journal.bugRequestAttempted);
 assert.equal(e.ops("refuse").length,0);assert.ok(!existsSync(e.waitFile));
 // Another 409 on the handler before publication is refused as today, named for the failed call.
 const o=staleHub(t);o.refusing(["handler"],"tt: hub: 409 conflict: release: available exact deployment run required");
 await assert.rejects(o.release(o.adapter()),/Release refused before publication/);
 journal=o.journal();assert.equal(journal.refusalReason,"tt deployment handler exit 1");assert.deepEqual(journal.failure.step,"inputs");assert.ok(!existsSync(o.waitFile));
});
test("hc5 a batch call or a batch's matrix import refused for a stale heartbeat waits instead of dropping a member or the batch, and the next poll replays it",async t=>{
 const at=heartbeatClock(t),staleError=call=>Object.assign(new Error("Host operation failed"),{releaseReason:`tt deployment ${call} exit 1`,heartbeatStale:true,heartbeatCall:call});
 // batch-add of the member refused once: the declaration waits with its call journaled as sending, and the next poll replays it unchanged.
 let b=batchJobs([["client/a.js","a"],["client/b.js","b"]]),a=batchFake(b.lead),c=batchConfig(b,2),inner=a.batch,staleAdds=1;
 a.batch=async(op,fields,generation)=>{if(op==="batch-add" && fields.entryId==="tqe_b2" && staleAdds-->0){a.calls.push("stale:"+op);throw staleError(op);}return inner(op,fields,generation);};
 assert.deepEqual(await runRelease(c,a),callWaiting("rel_b1",HB_START,"batch-add"));
 let journal=batchJournal(c),pending=journal.batchOps.at(-1);
 assert.equal(journal.phase,"batching");assert.deepEqual([pending.op,pending.status,pending.entryId],["batch-add","sending","tqe_b2"]);assert.equal(journal.batchDropped,undefined);assert.ok(!a.calls.includes("refuse"));
 at(MIN);const r=await runRelease(c,a);assert.equal(r.outcome,"released");
 journal=batchJournal(c);assert.deepEqual(journal.batch.jobs.map(j=>j.jobId),["rel_b1","rel_b2"]);assert.equal(a.ops.filter(o=>o.op==="batch-add" && o.entryId==="tqe_b2").length,1);assert.equal(a.ops.find(o=>o.entryId==="tqe_b2").generation,pending.generation);
 assert.ok(!existsSync(c.journalPath+".heartbeat-wait"));
 // The batch's matrix import refused so: it waits in its matrix phase, the batch stands, and no drop is sent.
 at(0);b=batchJobs([["client/a.js","a"],["client/b.js","b"]]);a=batchFake(b.lead);c=batchConfig(b,2);let refusals=1;
 a.verifyIntegrated=async j=>{if(refusals-->0)throw staleError("handler");a.calls.push("verify");return true;};
 assert.deepEqual(await runRelease(c,a),callWaiting("rel_b1"));
 journal=batchJournal(c);assert.equal(journal.phase,"waiting_matrix");assert.deepEqual(journal.batch.jobs.map(j=>j.jobId),["rel_b1","rel_b2"]);assert.equal(journal.batchFallback,undefined);assert.ok(!a.calls.includes("batch-drop"));assert.deepEqual(c.solo,[]);
 at(MIN);assert.equal((await runRelease(c,a)).outcome,"released");assert.deepEqual(batchJournal(c).batch.jobs.map(j=>j.jobId),["rel_b1","rel_b2"]);
});
test("hc6 a poll that ended on a transport failure before the refused call keeps the call's wait: the same start and notice, and the bound from the first refusal",async t=>{
 const sleep=cliRetry.sleep;cliRetry.sleep=()=>{};t.after(()=>{cliRetry.sleep=sleep;});
 const TRANSPORT='tt: Post "http://hub.invalid/v1/x": context deadline exceeded';
 // The entry check, the inputs detail read, then the window read fail in transport between handler refusals.
 for(const [op,outcome] of [["check","waiting_transport"],["get","waiting_inputs"],["window","waiting_window"]]){
  const at=heartbeatClock(t),h=staleHub(t);h.refusing(["handler"]);
  const first=await h.release(h.adapter());assert.deepEqual(first,callWaiting("rel_stale"),op);const saved=readFileSync(h.waitFile,"utf8");
  at(5*MIN);h.refusing([op],TRANSPORT);assert.equal((await h.release(h.adapter())).outcome,outcome,op);
  assert.equal(readFileSync(h.waitFile,"utf8"),saved,`${op}: the unanswered call keeps its wait`);
  at(10*MIN);h.refusing(["handler"]);const third=await h.release(h.adapter());
  assert.deepEqual(third,callWaiting("rel_stale"),op);assert.equal(heartbeatWaitNotice("rel_stale",third.heartbeat).requestId,heartbeatWaitNotice("rel_stale",first.heartbeat).requestId,op);
  at(15*MIN);await assert.rejects(h.release(h.adapter()),/Release refused before publication/,op);
  const journal=h.journal();assert.equal(journal.refusalReason,HB_BOUND,op);assert.deepEqual(journal.failure,{step:"inputs",reason:HB_BOUND},op);assert.equal(h.saved().state,"refused",op);assert.ok(!existsSync(h.waitFile),op);
 }
});
test("the streamed file hash equals a whole-file hash at every chunk boundary",t=>{
 const home=mkdtempSync(join(tmpdir(),"release-file-hash-"));t.after(()=>rmSync(home,{recursive:true,force:true}));
 assert.equal(FILE_HASH_CHUNK_BYTES,1024*1024);
 // Empty, under one chunk, either side of a chunk, an exact multiple, and several chunks with a remainder.
 for(const size of [0,5,FILE_HASH_CHUNK_BYTES-1,FILE_HASH_CHUNK_BYTES,FILE_HASH_CHUNK_BYTES+1,2*FILE_HASH_CHUNK_BYTES,3*FILE_HASH_CHUNK_BYTES+7]){
  const path=join(home,"f"+size);writeFileSync(path,randomBytes(size));
  assert.equal(fileSHA256(path),createHash("sha256").update(readFileSync(path)).digest("hex"),`${size} bytes`);
 }
 assert.throws(()=>fileSHA256(join(home,"absent")),{code:"ENOENT"});
});
test("a sparse backup over 2 GiB hashes through the input producer and the rehearsal check in bounded memory",{timeout:600000},async t=>{
 // The size of the hub backup that the whole-file read refused.
 const SIZE=2209042432,GIB2=2*1024**3;assert.ok(SIZE>GIB2);
 // The reference: that many zero bytes streamed through the hash, with no file involved.
 const zeros=Buffer.alloc(1024*1024),reference=createHash("sha256");
 for(let left=SIZE;left>0;left-=zeros.length)reference.update(left<zeros.length?zeros.subarray(0,left):zeros);
 const expected=reference.digest("hex");
 const f=fixture(),home=mkdtempSync(join(tmpdir(),"release-large-backup-")),template=join(home,"plan-template.json");
 t.after(()=>{for(const d of [home,f.cwd,f.origin])rmSync(d,{recursive:true,force:true});});
 mkdirSync(join(f.cwd,"hub/internal/store"),{recursive:true});const commit=change(f,"hub/internal/store/x.go","schema");
 writeFileSync(template,JSON.stringify({version:1,deployment:{stateDirectory:"/mnt/deepfreeze/tailterm-hub/state",binaryDestination:"stale",bridgeBinaryDestination:"stale"}}));
 const config={version:1,cwd:f.cwd,journalDirectory:home,baselines:Object.fromEntries(["hub","bridge","mini","tailos"].map(x=>[x,f.base])),inputs:{planTemplate:template}};
 const j={...job(f,commit),id:"rel_0123abcd",taskId:"tsk_fixture",generation:2,agentId:"agt_fixture",runId:"run_fixture",pauseGeneration:0,integratedCommit:commit};
 const sparse=path=>{const fd=openFile(path,"wx",0o600);try{ftruncateSync(fd,SIZE);}finally{closeFile(fd);}};
 const live={commit:"1".repeat(40),artifactSHA256:"2".repeat(64),integrity:true,release:"rel_prev-111111111111-hub"};
 const deps={configPath:join(home,"deploy.json"),tt:argv=>JSON.stringify(releaseReply([j],argv)),git:argv=>git(f.cwd,...argv),probe:async()=>live,
  preflight:(plan,receipt)=>writeFileSync(receipt,JSON.stringify({status:"success",backupDestination:JSON.parse(readFileSync(plan,"utf8")).backupDestination,sha256:expected})),
  copyBackup:(remote,local)=>sparse(local)};
 // Every buffer asked for while the two scripts hash the backup, and the peak resident size around them.
 const asked=[],real={};for(const name of ["alloc","allocUnsafe","allocUnsafeSlow"]){real[name]=Buffer[name];Buffer[name]=function(size,...rest){asked.push(size);return real[name].call(Buffer,size,...rest);};}
 const peakBefore=process.resourceUsage().maxRSS;let out,hub;
 try{
  // The release-inputs path: the backup copy is hashed against the preflight receipt.
  out=await buildReleaseInputs(config,j.id,{deps});hub=JSON.parse(readFileSync(out.manifest,"utf8")).targets.hub;
  assert.equal(hub.backupSHA256,expected);assert.equal(statSync(hub.backupCopy).size,SIZE);
  // The runner's rehearsal check on that manifest entry: the hash matches, so the next refusal is the stopped runtime.
  const adapter=new HostAdapter({cwd:home,journalDirectory:home},{id:j.id});adapter.command=()=>assert.fail("host command");adapter.container=()=>({status:1,stdout:"",stderr:""});
  const artifact={backupCopy:hub.backupCopy,backupSHA256:hub.backupSHA256,migrationBinary:join(home,"migration"),planPath:hub.planPath,release:hub.release};
  await assert.rejects(adapter.rehearse(artifact),/^Error: Rehearsal container runtime not running$/);
  // One changed digit is still the unchanged refusal, so the check read the file.
  await assert.rejects(adapter.rehearse({...artifact,backupSHA256:expected.replace(/.$/,c=>c==="0"?"1":"0")}),/^Error: Imported backup hash mismatch$/);
 }finally{Object.assign(Buffer,real);}
 const grewKiB=process.resourceUsage().maxRSS-peakBefore;
 assert.ok(asked.filter(size=>size===FILE_HASH_CHUNK_BYTES).length>=3,"each hash asks for one chunk buffer");
 assert.ok(Math.max(...asked)<=FILE_HASH_CHUNK_BYTES,`largest buffer asked for was ${Math.max(...asked)} bytes`);
 assert.ok(grewKiB<256*1024,`peak resident memory grew ${grewKiB} KiB`);
 // The sparse copy took no real space, was not copied, and left no rehearsal state behind.
 assert.ok(statSync(hub.backupCopy).blocks*512<SIZE/64,"the backup copy is sparse");
 assert.deepEqual(readdirSync(home).filter(n=>n.includes(".rehearsal-")),[]);
 assert.deepEqual(out.targets,["hub","bridge","mini"]);
});

// Clean-stop unclaim (wi_27745813129a396b, order #38456). A runner stopped
// with SIGTERM or SIGINT gives back its own claimed job when it has no
// effects; anything else stays held for handler reconciliation.
import {setAsideJournal,unclaimableJob} from "../scripts/release-runner.mjs";
// The fake hub's unclaim, as the hub answers it: verified, no run, one more
// unclaimed record, saved in place. refuse makes it a refusal instead.
const unclaimSave=`const path=require('path').join(require('path').dirname(process.argv[1]),'jobs.json'),{agentId,runId,integratedCommit,...rest}=job;
const next={...rest,state:'verified',generation:+flag('--generation')+1,reconciliations:[...(job.reconciliations||[]),{disposition:'unclaimed',jobId:job.id,agentId,runId,journalState:'no_effects',noPublication:true}]};
jobs.splice(jobs.indexOf(job),1,next);fs.writeFileSync(path,JSON.stringify(jobs));`;
const unclaimHook=(refuse=false)=>`if(a[1]==='unclaim'){${refuse?"process.stderr.write('tt: conflict: only a claimed job with no effects can be unclaimed\\n');process.exit(1);":""}
${unclaimSave}console.log(JSON.stringify(next));process.exit(0);}`;
const waitingJournal=(h,job,over={})=>heldJournal(h,job,{phase:"waiting_inputs",refusalReason:undefined,refuseFailure:undefined,integrated:"d".repeat(40),...over});
const stopAttempt=(h,run)=>{const dir=join(h.home,"rel_held-integrated-verification","d".repeat(40)+"-r0");mkdirSync(dir,{recursive:true});writeFileSync(join(dir,"run.json"),run);};
const unclaims=h=>h.calls().filter(c=>c.argv[1]==="unclaim").map(c=>c.argv);
const ledger=h=>JSON.parse(readFileSync(join(h.home,"jobs.json"),"utf8"));
// One poll whose stop signal is already set: the loop is skipped and only the stop runs.
const stopped=h=>{const stop=new AbortController();stop.abort();return h.poll(undefined,async()=>assert.fail("a stopping runner releases nothing"),{once:true,signal:stop.signal});};
const HELD_LINE="Stopped while holding release rel_held; handler reconciliation required.\n";
test("stop1 a clean stop in waiting_inputs with no effects returns the job to verified, archives its journal and the next poll claims it",async t=>{
 for(const [phase,arrange] of [["waiting_inputs",()=>{}],["waiting_matrix",h=>stopAttempt(h,JSON.stringify({state:"ended"}))]]){
  const r=codeRepo(t),h=codeHost(t,r.cwd,unclaimHook()),own=heldOwn();waitingJournal(h,own,{phase});arrange(h);h.setJobs([own,verifiedJob("rel_next")]);
  const before=readFileSync(join(h.home,"rel_held.json"),"utf8");
  assert.equal(await stopped(h),"Release rel_held returned to verified at stop; journal archived.\n",phase);
  assert.deepEqual(unclaims(h),[["deployment","unclaim","--job","rel_held","--generation","2","--request-id","rel_held-unclaim-2"]],phase);
  assert.equal(existsSync(join(h.home,"rel_held.json")),false,phase);assert.equal(readFileSync(join(h.home,"rel_held.json.unclaimed-g3"),"utf8"),before,phase);
  const [freed,next]=ledger(h);
  assert.deepEqual([freed.id,freed.state,freed.generation,freed.agentId,freed.runId,next.id],["rel_held","verified",3,undefined,undefined,"rel_next"],phase);
  assert.deepEqual(freed.reconciliations.map(x=>[x.disposition,x.agentId,x.runId]),[["unclaimed",CODE_AGENT,CODE_RUN]],phase);
  assert.equal(h.claims().length,0,phase);assert.deepEqual(h.sends(),[],phase);
  // The next run claims it first, as a fresh attempt: one more record than before.
  const released=[];await h.poll(undefined,async c=>{released.push([c.job.id,c.job.state,c.job.reconciliations.length,existsSync(c.journalPath)]);});
  assert.deepEqual(h.claims().map(c=>c.argv.slice(1,7)),[["claim","--job","rel_held","--generation","3","--request-id"]],phase);
  assert.deepEqual(released,[["rel_held","claimed",1,false]],phase);
 }
});
test("stop2 a stop after any effect, or on any doubt, keeps the claim and journal for handler reconciliation",async t=>{
 const lockOf=cwd=>join(tmpdir(),"tailterm-release-locks",hash(cwd+"\0fixture")+".lock");
 const other={id:"rel_other",generation:3,commit:"d".repeat(40)};
 // [name, arrange(h,r,own) returning the job list or an undo, the stderr, the unclaim calls]
 const cases=[
  ["the journal has an effect",(h,r,own)=>{waitingJournal(h,own,{effects:[{target:"hub"}]});}],
  ["the journal has no effects list",(h,r,own)=>{waitingJournal(h,own,{effects:undefined});}],
  ["the journal is published",(h,r,own)=>{waitingJournal(h,own,{published:true});}],
  ["the journal's published flag is not a boolean",(h,r,own)=>{waitingJournal(h,own,{published:"no"});}],
  ["the merged call was sent",(h,r,own)=>{waitingJournal(h,own,{mergedSent:true});}],
  ["the journal is of a batch",(h,r,own)=>{waitingJournal(h,own,{batch:{jobs:[]}});}],
  ...["prepared","integrated","batching","refusing","pushing","receipt_pending","finishing","complete","blocked",undefined].map(phase=>[`the journal phase is ${phase}`,(h,r,own)=>{waitingJournal(h,own,{phase});}]),
  ["the journal is missing",h=>{rmSync(join(h.home,"rel_held.json"));}],
  ["the journal is unreadable",h=>{writeFileSync(join(h.home,"rel_held.json"),"{not json");}],
  ["the journal is of another job",(h,r,own)=>{waitingJournal(h,own,{jobId:"rel_other"});}],
  ["the journal is of another commit",(h,r,own)=>{waitingJournal(h,own,{commit:"d".repeat(40)});}],
  ["the journal is of another agent",(h,r,own)=>{waitingJournal(h,own,{agentId:"agt_other"});}],
  ["the journal is of another run",(h,r,own)=>{waitingJournal(h,own,{runId:"run_other"});}],
  ["the journal is of another task",(h,r,own)=>{waitingJournal(h,own,{taskId:"tsk_other"});}],
  ["the journal is of another pause generation",(h,r,own)=>{waitingJournal(h,own,{pauseGeneration:4});}],
  ["the hub shows the job published",()=>[heldOwn({published:true})]],
  ["the hub shows a receipt",()=>[heldOwn({receipt:{commit:"c".repeat(40),outcome:"blocked",targets:[]}})]],
  ["the hub shows bound release inputs",()=>[heldOwn({inputsCommit:"c".repeat(40),inputsDigest:"f".repeat(64)})]],
  ["the job is merged",()=>[heldOwn({state:"merged",published:true,integratedCommit:"c".repeat(40)})]],
  ["the job is blocked",()=>[heldOwn({state:"blocked"})]],
  ["another job is claimed",(h,r,own)=>[own,{...other,state:"claimed",agentId:"agt_other",runId:"run_other"}]],
  ["a matrix run of the job is started",h=>{stopAttempt(h,JSON.stringify({state:"started"}));}],
  ["a matrix run of the job is starting",h=>{stopAttempt(h,JSON.stringify({state:"starting"}));}],
  ["a matrix run record of the job is unreadable",h=>{stopAttempt(h,"{not json");}],
  ["this process has a live matrix child",()=>{const children=new HostAdapter({},{}).matrixChildren,key="stop2-fixture";children.set(key,{});return ()=>children.delete(key);}],
  ["a host release lock exists",(h,r)=>{const lock=lockOf(r.cwd);mkdirSync(dirname(lock),{recursive:true});writeFileSync(lock,JSON.stringify({jobId:"rel_held",agentId:CODE_AGENT,runId:CODE_RUN}));return ()=>rmSync(lock,{force:true});}],
  ["the hub refuses the unclaim",()=>{},HELD_LINE,1,true],
  ["the job is claimed by another run",()=>[heldOwn({runId:"run_other"})],""],
 ];
 for(const [name,arrange,err=HELD_LINE,calls=0,refuse=false] of cases){
  const r=codeRepo(t),h=codeHost(t,r.cwd,unclaimHook(refuse)),own=heldOwn();waitingJournal(h,own);
  const arranged=arrange(h,r,own),undo=typeof arranged==="function"?arranged:()=>{};t.after(undo);h.setJobs(Array.isArray(arranged)?arranged:[own]);
  const journal=existsSync(join(h.home,"rel_held.json"))?readFileSync(join(h.home,"rel_held.json"),"utf8"):null,jobs=ledger(h);
  let said;try{said=await stopped(h);}finally{undo();}
  assert.equal(said,err,name);assert.equal(unclaims(h).length,calls,name);assert.deepEqual(ledger(h),jobs,name);
  assert.equal(existsSync(join(h.home,"rel_held.json"))?readFileSync(join(h.home,"rel_held.json"),"utf8"):null,journal,name);
  assert.deepEqual(readdirSync(h.home).filter(n=>n.includes(".unclaimed-")),[],name);assert.equal(h.claims().length,0,name);
 }
 // A ledger that cannot be read says so, and nothing is unclaimed.
 const r=codeRepo(t),h=codeHost(t,r.cwd,"if(a[1]==='list')process.exit(3);"),own=heldOwn();waitingJournal(h,own);h.setJobs([own]);
 assert.equal(await stopped(h),"Stopped without reading the release ledger; any claim of this run waits for handler reconciliation.\n");assert.equal(unclaims(h).length,0);
 // The predicate alone: null on any doubt about its inputs.
 const base={jobs:[own],details:new Map([[own.id,own]]),agent:CODE_AGENT,run:CODE_RUN,journalDirectory:h.home,lock:lockOf(r.cwd),matrixChildren:0};
 assert.equal(unclaimableJob(base),"rel_held");
 for(const over of [{jobs:[]},{details:new Map()},{agent:undefined},{run:""},{matrixChildren:1},{matrixChildren:undefined},{journalDirectory:join(h.home,"absent")},{details:new Map([[own.id,{...own,commit:"short"}]])},{details:new Map([[own.id,{...own,batch:{id:"rbt_x"}}]])},{details:null}])assert.equal(unclaimableJob({...base,...over}),null,JSON.stringify(Object.keys(over)));
});
test("stop3 setAsideJournal archives an unclaimed job's exact no-effect journal and holds any other",t=>{
 const home=mkdtempSync(join(tmpdir(),"release-unclaimed-"));t.after(()=>rmSync(home,{recursive:true,force:true}));
 const path=join(home,"rel_held.json"),record=(disposition,over={})=>({id:"rel_held",state:"verified",generation:3,commit:"c".repeat(40),reconciliations:[{disposition,jobId:"rel_held",agentId:CODE_AGENT,runId:CODE_RUN}],...over});
 const write=(over={})=>{writeFileSync(path,JSON.stringify({version:1,jobId:"rel_held",commit:"c".repeat(40),agentId:CODE_AGENT,runId:CODE_RUN,phase:"waiting_inputs",effects:[],...over}));return readFileSync(path,"utf8");};
 let bytes=write();assert.equal(setAsideJournal(path,record("unclaimed")),"archived");assert.equal(existsSync(path),false);assert.equal(readFileSync(path+".unclaimed-g3","utf8"),bytes);
 bytes=write();assert.equal(setAsideJournal(path,record("set_aside",{generation:4})),"archived");assert.equal(readFileSync(path+".set-aside-g4","utf8"),bytes);
 for(const [name,over,job] of [["an effect",{effects:[{target:"hub"}]}],["published",{published:true}],["another run",{runId:"run_other"}],["another agent",{agentId:"agt_other"}],["another commit",{commit:"d".repeat(40)}],["another job",{jobId:"rel_other"}]]){
  bytes=write(over);assert.equal(setAsideJournal(path,job||record("unclaimed",{generation:5})),"held",name);assert.equal(readFileSync(path,"utf8"),bytes,name);assert.equal(existsSync(path+".unclaimed-g5"),false,name);
 }
 bytes=write();
 for(const job of [record("requeue"),record("unclaimed",{state:"claimed"}),{...record("unclaimed"),reconciliations:[]}])assert.equal(setAsideJournal(path,job),"none");
 assert.equal(readFileSync(path,"utf8"),bytes);
});
// An unclaim the hub saved whose reply was lost or failed validation
// (wi_9a8037eb1a0d543e, order #39143): reply is the fake hub's answer after
// saving it, and reread, when set, answers the one get that follows.
const savedUnclaimHook=(reply,reread="")=>`if(a[1]==='get'&&fs.existsSync(require('path').join(require('path').dirname(process.argv[1]),'unclaimed'))){${reread}}
if(a[1]==='unclaim'){${unclaimSave}fs.writeFileSync(require('path').join(require('path').dirname(process.argv[1]),'unclaimed'),'');${reply}}`;
const rereadAs=over=>`console.log(JSON.stringify({...jobs.find(j=>j.id==='rel_held'),...${over}}));process.exit(0);`;
// The gets made after the unclaim call: the stop's one re-read, or none.
const rereads=h=>{const argvs=h.calls().map(c=>c.argv),i=argvs.findIndex(a=>a[1]==="unclaim");return argvs.slice(i+1).filter(a=>a[1]==="get");};
test("stop5 an unclaim that throws is followed by one re-read: returned only when the hub shows this run's unclaim saved",async t=>{
 const LOST="process.exit(1);",RETURNED="Release rel_held returned to verified at stop; journal archived.\n",REREAD=[["deployment","get","--job","rel_held"]];
 const returned=[
  ["the unclaim reply is lost",LOST],
  ["the unclaim reply is not JSON","console.log('{');process.exit(0);"],
  ["the unclaim reply fails validation","console.log(JSON.stringify({...next,generation:next.generation+5}));process.exit(0);"],
 ];
 for(const [name,reply] of returned){
  const r=codeRepo(t),h=codeHost(t,r.cwd,savedUnclaimHook(reply)),own=heldOwn();waitingJournal(h,own);h.setJobs([own]);
  const before=readFileSync(join(h.home,"rel_held.json"),"utf8");
  assert.equal(await stopped(h),RETURNED,name);
  assert.equal(unclaims(h).length,1,name);assert.deepEqual(rereads(h),REREAD,name);
  assert.equal(existsSync(join(h.home,"rel_held.json")),false,name);assert.equal(readFileSync(join(h.home,"rel_held.json.unclaimed-g3"),"utf8"),before,name);
  const [freed]=ledger(h);assert.deepEqual([freed.state,freed.generation,freed.agentId,freed.runId],["verified",3,undefined,undefined],name);
 }
 // [name, hook, the gets after the unclaim]: the job stays held and its journal untouched.
 const held=[
  ["the hub refuses the unclaim, so the re-read shows it still claimed by this run",unclaimHook(true)],
  ["the re-read fails",savedUnclaimHook(LOST,"process.exit(1);")],
  ["the re-read fails in transport and is not retried",savedUnclaimHook(LOST,"process.stderr.write('tt: hub: 503\\n');process.exit(1);")],
  ["the re-read is not JSON",savedUnclaimHook(LOST,"console.log('{');process.exit(0);")],
  ["the re-read shows the job claimed again",savedUnclaimHook(LOST,rereadAs(`{state:'claimed',generation:4,agentId:'agt_other',runId:'run_other'}`))],
  ["the re-read shows it verified naming a run",savedUnclaimHook(LOST,rereadAs(`{agentId:${JSON.stringify(CODE_AGENT)},runId:${JSON.stringify(CODE_RUN)}}`))],
  ["the re-read shows it at the claim's generation",savedUnclaimHook(LOST,rereadAs("{generation:2}"))],
  ["the re-read shows another commit",savedUnclaimHook(LOST,rereadAs(`{commit:'${"d".repeat(40)}'}`))],
  ["the re-read is a summary",savedUnclaimHook(LOST,rereadAs("{summary:true}"))],
  ["the re-read's last record is another run's unclaim",savedUnclaimHook(LOST,rereadAs("{reconciliations:[{disposition:'unclaimed',jobId:'rel_held',agentId:'agt_other',runId:'run_other'}]}"))],
  ["the re-read's last record is a set-aside",savedUnclaimHook(LOST,rereadAs(`{reconciliations:[{disposition:'set_aside',jobId:'rel_held',agentId:${JSON.stringify(CODE_AGENT)},runId:${JSON.stringify(CODE_RUN)}}]}`))],
  ["the re-read has no records",savedUnclaimHook(LOST,rereadAs("{reconciliations:[]}"))],
 ];
 for(const [name,hook] of held){
  const r=codeRepo(t),h=codeHost(t,r.cwd,hook),own=heldOwn();waitingJournal(h,own);h.setJobs([own]);
  const journal=readFileSync(join(h.home,"rel_held.json"),"utf8");
  assert.equal(await stopped(h),HELD_LINE,name);
  assert.equal(unclaims(h).length,1,name);assert.deepEqual(rereads(h),REREAD,name);
  assert.equal(readFileSync(join(h.home,"rel_held.json"),"utf8"),journal,name);
  assert.deepEqual(readdirSync(h.home).filter(n=>n.includes(".unclaimed-")),[],name);assert.equal(h.claims().length,0,name);
 }
 // A successful unclaim is not re-read.
 const r=codeRepo(t),h=codeHost(t,r.cwd,unclaimHook()),own=heldOwn();waitingJournal(h,own);h.setJobs([own]);
 assert.equal(await stopped(h),RETURNED);assert.equal(unclaims(h).length,1);assert.deepEqual(rereads(h),[]);
 assert.equal(existsSync(join(h.home,"rel_held.json.unclaimed-g3")),true);
});
test("stop4 a stop signal during the 30 s wait ends the daemon without waiting it out",async t=>{
 const r=codeRepo(t),h=codeHost(t,r.cwd),stop=new AbortController();h.setJobs([]);
 const began=Date.now(),timer=setTimeout(()=>stop.abort(),300);t.after(()=>clearTimeout(timer));
 assert.equal(await h.poll(undefined,undefined,{signal:stop.signal}),"");
 assert.ok(Date.now()-began<10000,`ended after ${Date.now()-began} ms`);assert.ok(h.calls().every(c=>c.argv[1]==="list"));
});
