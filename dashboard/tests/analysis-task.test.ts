import test from 'node:test'
import assert from 'node:assert/strict'
import { createAnalysisSubmission, analysisSourceAvailable, analysisFormatLabel, readSubmit, readTask, readAvailability, promptTargets, shouldPoll, taskLabel, type AnalysisTask } from '../src/platform/analysis-task.ts'
import { createDraftAPI } from '../src/platform/draft-client.ts'
import type { AppSDK,Context,Json,Lifecycle } from '../src/platform/types.ts'
const id=(n:number)=>'01900000-0000-7000-8000-'+n.toString(16).padStart(12,'0')
const input={source:{draft_id:id(1),revision_id:id(2),file_id:id(3)},model_id:'gemini-3.1-pro-preview',prompt_targets:promptTargets}
const request={...input,mode:'submit',task_id:id(4)}
function fixture(){
 const values=new Map<string,string>(),events=new Set<(e:Lifecycle)=>void>(),contexts=new Set<(c:Context)=>void>(),requests:any[]=[]
 let context:Context={userId:'u',organizationId:'o',stationId:'s',appId:'world',installationId:'i',contextRevision:'r',projectId:null},lose=false,mismatch=false
 const records=new Map<string,any>()
 const sdk:AppSDK={version:'1.1.0',context:{get:()=>context,subscribe:f=>{contexts.add(f);return()=>contexts.delete(f)}},theme:{get:()=>'dark',subscribe:()=>()=>{}},lifecycle:{subscribe:f=>{events.add(f);return()=>events.delete(f)}},navigation:{get:()=>({path:'/',revision:1}),subscribe:()=>()=>{},request:async()=>{}},capabilities:{call:async()=>{throw Error('no Artifact needed for submission')}},app:{request:async r=>{
  assert.equal(r.path,'/api/v1/world/analyze');assert.equal(r.method,'POST');const body=r.body as any;requests.push(structuredClone(body));assert.equal(body.project_id,undefined)
  assert.equal(values.size,1,'persist intent before POST')
  let t=records.get(body.task_id);if(!t){t={task_id:body.task_id,name:'Original',request_state:'pending',source:body.source,model_id:body.model_id,prompt_targets:body.prompt_targets,created_at:'2026-10-20T00:00:00Z'};records.set(body.task_id,t)}
  if(lose){lose=false;throw Error('response lost')}
  const result=structuredClone(t);if(mismatch)result.source.file_id=id(99)
  return {status:200,data:result as Json,requestId:'test'}
 }}}
 const storage={getItem:(k:string)=>values.get(k)||null,setItem:(k:string,v:string)=>{values.set(k,v)},removeItem:(k:string)=>{values.delete(k)}}
 return {sdk,storage,values,requests,records,lose:()=>{lose=true},mismatch:()=>{mismatch=true},emit:(e:Lifecycle)=>events.forEach(f=>f(e)),change:()=>{context={...context,organizationId:'other'};contexts.forEach(f=>f(context))}}
}
test('lost admission response resumes exact World intent after page restart without a Project',async()=>{
 const f=fixture(),first=createAnalysisSubmission(f.sdk,f.storage);f.lose();await assert.rejects(first.start(input),/response lost/)
 assert.equal(f.records.size,1);const old=first.pending();assert.ok(old);assert.equal(old.source.file_id,input.source.file_id)
 await assert.rejects(first.start(input),/恢复/);assert.equal(f.requests.length,1);first.dispose()
 const second=createAnalysisSubmission(f.sdk,f.storage);const t=await second.resume();assert.equal(t.task_id,old.task_id);assert.deepEqual(f.requests[1],{mode:'get',task_id:old.task_id});assert.equal(f.records.size,1);assert.equal(second.pending(),null);second.dispose()
})
test('cannot submit if recovery storage fails, or erase intent on mismatched response',async()=>{
 const f=fixture(),s=createAnalysisSubmission(f.sdk,{...f.storage,setItem:()=>{throw Error('denied')}})
 await assert.rejects(s.start(input),/STORAGE_UNAVAILABLE/);assert.equal(f.requests.length,0);s.dispose()
 const w=createAnalysisSubmission(f.sdk,f.storage);f.mismatch();await assert.rejects(w.start(input),/不一致/);assert.ok(w.pending());assert.equal(f.records.size,1);w.dispose()
})
test('hidden and changed identity cannot start analysis or consume old callbacks',async()=>{
 const f=fixture(),api=createDraftAPI(f.sdk);let finish!:(v:any)=>void,signal:AbortSignal|undefined
 f.sdk.app.request=async(_r,options)=>{signal=options?.signal;return new Promise(resolve=>{finish=resolve})}
 const p=api.analyzeRequest({mode:'get',task_id:id(4)});f.emit('hidden');assert.equal(signal?.aborted,true);finish({status:200,data:{},requestId:'r'});await assert.rejects(p)
 await assert.rejects(api.analyzeRequest(request),/DASHBOARD_HIDDEN/)
 f.emit('active');const write=api.analyzeRequest(request);f.emit('hidden');assert.equal(signal?.aborted,false);finish({status:200,data:{accepted:true},requestId:'r'});assert.deepEqual(await write,{accepted:true})
 f.emit('active');const old=api.analyzeRequest({mode:'get',task_id:id(4)});f.change();assert.equal(signal?.aborted,true);finish({status:200,data:{private:true},requestId:'r'});await assert.rejects(old);await assert.rejects(api.analyzeRequest(request),/SESSION_REVOKED/);api.dispose()
})
test('submission rejects limits, spoofing and repeated target keys',()=>{
 assert.equal(readSubmit(request).mode,'submit')
 assert.throws(()=>readSubmit({...request,budget_limit:'10',budget_per_call:'1'}))
 for(const patch of [{budget_limit:'0'},{budget_per_call:'0'},{budget_limit:'0.19999999'},{budget_limit:'1e3'},{project_id:id(9)},{owner_id:id(8)},{model_id:'bad/model'},{source:{...input.source,url:'https://example.invalid'}},{prompt_targets:[promptTargets[0],promptTargets[0]]},{prompt_targets:[]}])assert.throws(()=>readSubmit({...request,...patch}))
 assert.throws(()=>readAvailability({enabled:true,models:[],input_mime_types:['video/mp4'],max_media_bytes:100}))
})
test('progress never turns terminal failures or budget stops into endless active analysis',()=>{
 const t={task_id:id(4),name:'Example',request_state:'queued',source:input.source,model_id:input.model_id,prompt_targets:promptTargets,created_at:'2026-10-20T00:00:00Z',budget:{limit:'10.00',per_call:'0.20',reserved:'0.20'}} as AnalysisTask
 assert.equal(shouldPoll(t),true)
 t.progress={stage:'needs_attention',last_error_code:'budget_exhausted',running:0};assert.equal(shouldPoll(t),false);assert.match(taskLabel(t),/预算已用尽/)
 t.progress.running=1;assert.equal(shouldPoll(t),true)
 t.progress={stage:'needs_attention',failed:1};assert.equal(shouldPoll(t),false)
 t.learning={task_id:t.task_id,state:'saved'};assert.equal(shouldPoll(t),false)
 assert.throws(()=>readTask(t),/不完整|不一致/)
})
test('a saved response must point to an actual fixed learning revision of the same task',()=>{
 const t:any={task_id:id(4),name:'Example',request_state:'queued',source:input.source,model_id:input.model_id,prompt_targets:promptTargets,created_at:'2026-10-20T00:00:00Z',budget:{limit:'10.00',per_call:'0.20',reserved:'1'}}
 assert.equal(readTask(t,id(4)).name,'Example');assert.throws(()=>readTask(t,id(5)))
 const ref={store_id:id(10),artifact_id:id(11),version_id:id(12)}
 const revision={kind:'revision',draft_id:id(20),revision_id:id(21),head_revision_id:id(22),created_at:t.created_at,manifest_ref:ref,manifest:{schema_version:1,kind:'world-draft',draft_id:id(20),purpose:'learning',name:'Learning',subjects:[],files:[],domain_documents:[],source_refs:[],asset_refs:[],run_refs:[{service_id:'world',run_id:'analysis-v1:'+id(4)}]}}
 t.learning={task_id:id(4),state:'saved',revision};assert.equal(readTask(t).learning?.revision?.revision_id,id(21))
 revision.manifest.run_refs[0].run_id='analysis-v1:'+id(5);assert.throws(()=>readTask(t))
})

test('source picker follows current audio capabilities and does not invent support from a filename',()=>{
 const audio={enabled:true,models:['gemini-3.1-pro-preview'],input_mime_types:['audio/wav','audio/mpeg'],max_media_bytes:48<<20}
 assert.equal(analysisFormatLabel(audio),'WAV、MP3')
 assert.equal(analysisFormatLabel({...audio,enabled:false}),'暂无可用格式')
 assert.equal(analysisSourceAvailable('song.MP3',audio),true)
 assert.equal(analysisSourceAvailable('voice.wav',audio),true)
 assert.equal(analysisSourceAvailable('film.mp4',audio),false)
 assert.equal(analysisSourceAvailable('link.mp3.txt',audio),false)
 assert.equal(analysisSourceAvailable('song.ogg',audio),false)
 assert.equal(analysisSourceAvailable('song.mp3',null),false)
 assert.equal(analysisSourceAvailable('song.mp3',{...audio,enabled:false}),false)
 assert.equal(analysisSourceAvailable('film.mp4',{...audio,input_mime_types:[...audio.input_mime_types,'video/mp4']}),true)
})

test('a receipt from the previous version is recovered by lookup only',async()=>{
 const f=fixture(),submission=createAnalysisSubmission(f.sdk,f.storage)
 f.lose()
 await assert.rejects(submission.start(input),/response lost/)
 const key=[...f.values.keys()][0]
 const old=JSON.parse(f.values.get(key)!)
 f.values.set(key,JSON.stringify({...old,budget_limit:'10',budget_per_call:'1'}))
 const t=await submission.resume()
 assert.equal(t.task_id,old.task_id)
 assert.deepEqual(f.requests[1],{mode:'get',task_id:t.task_id})
 assert.equal(f.records.size,1)
 submission.dispose()
})

test('late recovery in one page preserves the next pending analysis in another page',async()=>{
 const f=fixture(),first=createAnalysisSubmission(f.sdk,f.storage),second=createAnalysisSubmission(f.sdk,f.storage)
 f.lose()
 await assert.rejects(first.start(input),/response lost/)
 const original=first.pending()!
 const request=f.sdk.app.request
 let release!:()=>void
 const gate=new Promise<void>(resolve=>{release=resolve})
 f.sdk.app.request=async (...args)=>{
  const reply=await request(...args)
  await gate
  return reply
 }
 const late=first.resume()
 f.sdk.app.request=request
 assert.equal((await second.resume()).task_id,original.task_id)
 f.lose()
 const next=second.start({...input,source:{...input.source,file_id:id(7)}})
 const nextID=second.pending()!.task_id
 assert.notEqual(nextID,original.task_id)
 await assert.rejects(next,/response lost/)
 release()
 assert.equal((await late).task_id,original.task_id)
 assert.equal(second.pending()?.task_id,nextID)
 assert.equal((await second.resume()).task_id,nextID)
 assert.equal(second.pending(),null)
 assert.deepEqual(f.requests.map(r=>[r.mode,r.task_id]),[
  ['submit',original.task_id],['get',original.task_id],['get',original.task_id],['submit',nextID],['get',nextID]
 ])
 first.dispose();second.dispose()
})

test('failure to clear an acknowledged analysis is distinct from failure to submit',async()=>{
 const f=fixture()
 const page=createAnalysisSubmission(f.sdk,{...f.storage,removeItem:()=>{throw Error('denied')}})
 await assert.rejects(page.start(input),/已收到拆解任务回执/)
 const original=page.pending()!
 assert.equal(original.task_id,f.requests[0].task_id)
 await assert.rejects(page.start(input),/恢复/)
 page.dispose()
 const next=createAnalysisSubmission(f.sdk,f.storage)
 assert.equal((await next.resume()).task_id,original.task_id)
 assert.deepEqual(f.requests.slice(1),[{mode:'get',task_id:original.task_id}])
 next.dispose()
})
