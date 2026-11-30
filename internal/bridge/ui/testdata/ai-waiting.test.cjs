'use strict';
const assert=require('node:assert/strict'),fs=require('node:fs'),vm=require('node:vm');
class Element{
 constructor(){this.children=[];this.listeners={};this.value='';this.checked=false;this.classList={toggle(){}};}
 append(...items){this.children.push(...items);}replaceChildren(...items){this.children=items;}addEventListener(k,f){this.listeners[k]=f;}
 get selectedOptions(){return this.children.filter(x=>x.selected);}
}
const elements=new Map(),get=id=>{if(!elements.has(id))elements.set(id,new Element());return elements.get(id);};
const text=e=>(e.textContent||'')+e.children.map(x=>typeof x==='object'?text(x):String(x)).join(' ');
const settings={mode:'auto',endpoint:'https://example.invalid/responses',model:'controlled',allowed_mounts:['mount'],budgets:{daily_calls:100,cycle_calls:8,learning_calls:2,context_bytes:65536,queue_size:20}};
let tasks=[{state:'waiting_condition',wait:{reason:'daily_budget'},last_error:'budget_exhausted',budget_stop:{dimension:'daily_calls',used:100,limit:100}}];
const api=async route=>{
 if(route==='/api/ai/settings')return{settings,secret_state:'local_file'};
 if(route==='/api/config')return{mounts:[{id:'mount'}]};
 if(route==='/api/ai/tasks')return tasks;
 return [];
};
const root={window:{}};vm.runInNewContext(fs.readFileSync(require.resolve('../assets/ai-view.js'),'utf8'),root);
(async()=>{
 const ui=root.window.DriveBridgeAI.create({document:{getElementById:get,createElement:()=>new Element()},api});await ui.load();
 assert.match(text(get('ai-tasks')),/等待每日预算恢复/);assert.match(text(get('ai-tasks')),/UTC 00:00/);assert.match(text(get('ai-tasks')),/停止此任务/);
 tasks=[{state:'waiting_condition',wait:{reason:'cycle_budget'},last_error:'budget_exhausted',budget_stop:{dimension:'cycle_calls',used:8,limit:8}}];
 await ui.refresh();assert.match(text(get('ai-tasks')),/等待本问题预算条件/);assert.match(text(get('ai-tasks')),/跨日或重启不会清零/);
 tasks=[{state:'waiting_condition',wait:{reason:'ai_configuration'},last_error:'unauthorized'}];
 await ui.refresh();assert.match(text(get('ai-tasks')),/等待 AI 接口设置修正/);assert.match(text(get('ai-tasks')),/保存新的接口、模型或密钥后/);assert.match(text(get('ai-tasks')),/原任务和预算/);
 tasks=[{state:'waiting_condition',wait:{reason:'service',condition:{event:'shared_cooldown_elapsed'}},last_error:'shared_server_cooldown'}];
 await ui.refresh();assert.match(text(get('ai-tasks')),/等待飞书限流结束/);assert.match(text(get('ai-tasks')),/后台会自动复核/);
 assert.doesNotMatch(text(get('ai-tasks')),/shared_server_cooldown|前往账号授权/);
 tasks=[{state:'resolved_by_followup',resolution:{result:{kind:'directory_observation'}},summary:'old diagnostic',last_error:'original_diagnostic',budget_stop:{dimension:'cycle_calls',used:8,limit:8}}];
 await ui.refresh();const result=text(get('ai-tasks'));
 assert.match(result,/已由后续处理修复/);assert.match(result,/目录完整刷新确认/);assert.match(result,/原诊断：old diagnostic/);assert.match(result,/历史预算：/);
 assert.doesNotMatch(result,/停止此任务/);assert.doesNotMatch(result,/原诊断：后台处理中/);
 console.log('Typed waits, automatic budget boundary and independently confirmed followup history rendered correctly');
})().catch(e=>{console.error(e);process.exitCode=1;});
