'use strict';
const assert=require('node:assert/strict'),fs=require('node:fs'),vm=require('node:vm');
class Element {
 constructor(tag){this.tag=tag;this.children=[];this.listeners={};this.value='';this.checked=false;this.classList={toggle(){}};}
 append(...items){this.children.push(...items);}replaceChildren(...items){this.children=items;}addEventListener(k,f){this.listeners[k]=f;}
 get selectedOptions(){return this.children.filter(x=>x.selected);}
}
const elements=new Map();
const get=id=>{if(!elements.has(id))elements.set(id,new Element('div'));return elements.get(id);};
const text=e=>(e.textContent||'')+e.children.map(x=>typeof x==='object'?text(x):String(x)).join(' ');
const settings={mode:'auto',endpoint:'https://example.invalid/responses',model:'controlled',allowed_mounts:['account'],budgets:{daily_calls:100,cycle_calls:8,learning_calls:2,context_bytes:65536,queue_size:20}};
const group={id:'verified-group',reason:'credentials',profile_id:'feishu-account',count:20};
const tasks=[{id:'latest-login',state:'waiting_condition',wait:{reason:'credentials'},actionable_group:group.id,summary:'等待账号恢复'}, {id:'unknown-old',state:'waiting_condition',wait:{reason:'credentials'},summary:'历史任务详情'}, {id:'in-progress',state:'verifying',summary:'正常回读'}];
let overview={ready:true,health:{schema_version:1,state:'issues',domains:{file:0,directory:7,history:1},pending:21},actionable_waits:[group],tasks};
let probe={id:'original-probe',state:'completed'};
const actions=[], navigation=[];
const api=async(route,method,body)=>{
 if(route==='/api/ai/settings')return{settings,secret_state:'local_file'};
 if(route==='/api/config')return{mounts:[{id:'account'}],profiles:[{id:'feishu-account',name:'工作飞书'}]};
 if(route==='/api/ai/overview')return overview;
 if(route==='/api/ai/status')return{ready:true,health:overview.health};
 if(route==='/api/ai/tasks')return overview.tasks;
 if(route==='/api/ai/probe')return probe;
 if(route==='/api/ai/cancel')actions.push([method,body.id]);
 return [];
};
const root={window:{}};
vm.runInNewContext(fs.readFileSync(require.resolve('../assets/ai-view.js'),'utf8'),root);
(async()=>{
 const view=root.window.DriveBridgeAI.create({document:{getElementById:get,createElement:tag=>new Element(tag)},api,openAccount:profile=>navigation.push(profile)});
 await view.load();
 const list=get('ai-tasks');
 const dedicated=list.children.filter(card=>card.children.some(child=>child.textContent==='前往账号授权'));
 assert.equal(dedicated.length,1,'the same verified login condition has exactly one action');
 const card=dedicated[0];
 assert.match(text(card),/20 个任务/);
 assert.match(text(card),/工作飞书/);
 const details=card.children.find(child=>child.tag==='details');
 assert.ok(details,'each recent member preserves its own controls under details');
 details.open=true;
 const member=details.children.find(child=>child.tag==='article');
 await member.children.find(child=>child.textContent==='停止此任务').listeners.click();
 assert.deepEqual(actions,[['POST','latest-login']]);
 assert.ok(list.children.some(group=>group.children.some(child=>child.tag==='details'&&child.open)),'the periodic refresh keeps open task details expanded');
 card.children.find(child=>child.textContent==='前往账号授权').listeners.click();
 assert.deepEqual(navigation,['feishu-account']);
 assert.match(text(list),/目录问题 7/);assert.match(text(list),/文件问题 0/);assert.match(text(list),/历史问题 1/);
 assert.match(text(list),/历史任务详情/);assert.match(text(list),/正常回读/);
 overview={...overview,tasks:[]};
 await view.refresh();
 assert.match(text(list),/20 个任务/,'the authoritative count includes hidden older tasks');
 assert.doesNotMatch(text(list),/暂无 AI 任务/);
 overview={...overview,actionable_waits:[]};
 await view.refresh();
 assert.doesNotMatch(text(list),/前往账号授权/);
 await get('ai-probe').listeners.click();
 assert.equal(get('ai-feedback').textContent,'接口检查已通过。');
 probe={...probe,state:'waiting_condition',wait:{reason:'cycle_budget'}};
 overview={...overview,tasks:[probe]};
 await get('ai-probe').listeners.click();
 assert.match(get('ai-feedback').textContent,/原接口检查的状态/);
 assert.match(text(list),/等待本问题预算条件/);
 console.log('Actionable waits coalesce without losing member controls, full counts or health');
})().catch(e=>{console.error(e);process.exitCode=1;});
