'use strict';
const assert=require('node:assert/strict'),fs=require('node:fs'),vm=require('node:vm');
class Element{
 constructor(){this.value='';this.children=[];this.listeners={};this.checked=false;this.classList={toggle(){}};}
 append(...items){this.children.push(...items);}replaceChildren(...items){this.children=items;}addEventListener(k,fn){this.listeners[k]=fn;}
 get selectedOptions(){return this.children.filter(c=>c.selected);}
 async fire(k){await this.listeners[k]?.({preventDefault(){}});}
}
const elements=new Map(),get=id=>{if(!elements.has(id))elements.set(id,new Element());return elements.get(id);};
const document={getElementById:get,createElement:()=>new Element()};
let settings={revision:1,endpoint:'https://example.invalid/responses',model:'model',mode:'auto',allowed_mounts:['mount'],learn_rules:true,use_learned_rules:true,budgets:{daily_calls:100,cycle_calls:8,learning_calls:2,context_bytes:65537,queue_size:20}},saved,automaticMount;
const api=async(path,method,body)=>{
 if(path==='/api/ai/settings'){
  if(method==='PUT'){saved=structuredClone(body);settings=structuredClone(body.settings);settings.revision++;}
  return {settings:structuredClone(settings),secret_state:'local_file',automatic_mount:automaticMount};
 }
 if(path==='/api/ai/tasks')return [{state:'resolved_by_rule',rule_resolution:{final_snapshot:'confirmed'},summary:'old diagnostic',last_error:'budget_exhausted',budget_stop:{dimension:'candidate_plans',used:3,limit:3}}];
 if(path==='/api/config')return {mounts:[{id:'mount'},{id:'account',display_name:'工作账号盘'}]};
 return [];
};
const root={window:{}};vm.runInNewContext(fs.readFileSync(require.resolve('../assets/ai-view.js'),'utf8'),root);
(async()=>{
 const ui=root.window.DriveBridgeAI.create({document,api});await ui.load();
 const texts=node=>[node.textContent||'',...node.children.flatMap(x=>typeof x==='object'?texts(x):[String(x)])];
 assert.ok(texts(get('ai-tasks')).includes('已由学习规则修复'),'confirmed rule resolution needs its own status');
 assert.ok(texts(get('ai-tasks')).some(s=>s.startsWith('历史状态：')));
 assert.ok(!texts(get('ai-tasks')).includes('停止此任务'),'resolved history is terminal');
 assert.equal(Number(get('ai-budget-daily').value),100,'current daily budget must appear');
 const html=fs.readFileSync(require.resolve('../assets/index.html'),'utf8'),tag=html.match(/<input id="ai-budget-context"[^>]*>/)[0],step=Number(tag.match(/step="([^"]+)/)[1]);
 const steps=(Number(get('ai-budget-context').value)-1)/step;
 assert.equal(steps,Math.round(steps),'valid preexisting integer byte limits must satisfy native KiB step constraints');
 await get('ai-form').fire('submit');assert.equal(saved.settings.budgets.context_bytes,65537,'unchanged byte limit must roundtrip without loss');
 get('ai-budget-daily').value='150';get('ai-budget-cycle').value='10';get('ai-budget-learning').value='1';get('ai-budget-context').value='96';get('ai-budget-queue').value='30';
 await get('ai-form').fire('submit');
 assert.deepEqual(saved.settings.budgets,{daily_calls:150,cycle_calls:10,learning_calls:1,context_bytes:98304,queue_size:30});
 assert.equal(Number(get('ai-budget-daily').value),150,'save/reload must retain changed limit');
 assert.equal(saved.secret,null,'budget edits must preserve the saved key');
 assert.equal(saved.settings.mode,'auto');assert.deepEqual(saved.settings.allowed_mounts,['mount']);
 automaticMount='account';
 await ui.load();
 assert.equal(get('ai-mount-field').hidden,true,'the account drive must need no scope selection');
 assert.match(get('ai-account-scope').textContent,/工作账号盘/);
 await get('ai-form').fire('submit');
 assert.deepEqual(saved.settings.allowed_mounts,['account'],'the sole account drive replaces the old folder range');
 automaticMount=undefined;
 await ui.load();
 assert.equal(get('ai-mount-field').hidden,false,'ambiguous account-drive scope still needs selection');
 assert.equal(get('ai-account-scope').hidden,true);
 console.log('AI budget settings roundtrip passed');
})().catch(e=>{console.error(e);process.exitCode=1;});
