'use strict';
const assert=require('node:assert/strict'),fs=require('node:fs'),vm=require('node:vm');
class Element {
 constructor(){this.children=[];this.listeners={};this.value='';this.checked=false;this.classList={toggle(){}};}
 append(...items){this.children.push(...items);}replaceChildren(...items){this.children=items;}addEventListener(k,f){this.listeners[k]=f;}
 get selectedOptions(){return this.children.filter(x=>x.selected);}
}
const elements=new Map(),get=id=>{if(!elements.has(id))elements.set(id,new Element());return elements.get(id);};
const text=e=>(e.textContent||'')+e.children.map(x=>typeof x==='object'?text(x):String(x)).join(' ');
let health={schema_version:1,state:'incomplete',domains:{file:0,directory:7,namespace:0,history:1},active:20,waiting_slot:80,scans:[{state:'waiting_upgrade',complete:false}]};
const settings={mode:'auto',endpoint:'https://example.invalid/responses',model:'controlled',allowed_mounts:['mount'],budgets:{daily_calls:100,cycle_calls:8,learning_calls:2,context_bytes:65536,queue_size:20}};
const api=async route=>{
 if(route==='/api/ai/settings')return{settings,secret_state:'local_file'};
 if(route==='/api/config')return{mounts:[{id:'mount'}]};
 if(route==='/api/ai/status')return{ready:true,health};
 return [];
};
const root={window:{}};vm.runInNewContext(fs.readFileSync(require.resolve('../assets/ai-view.js'),'utf8'),root);
(async()=>{
 const ui=root.window.DriveBridgeAI.create({document:{getElementById:get,createElement:()=>new Element()},api});await ui.load();
 assert.match(text(get('ai-tasks')),/扫描尚未完成/);
 assert.match(text(get('ai-tasks')),/目录问题 7/);assert.match(text(get('ai-tasks')),/历史问题 1/);
 assert.match(text(get('ai-tasks')),/等待名额 80/);assert.match(text(get('ai-tasks')),/等待后台升级/);
 health={...health,state:'healthy',domains:{file:0,directory:0,namespace:0,history:0},active:0,waiting_slot:0,scans:[{state:'ready',complete:true}]};
 await ui.refresh();assert.match(text(get('ai-tasks')),/异常扫描完成/);assert.doesNotMatch(text(get('ai-tasks')),/等待后台升级/);
 health={...health,state:'verifying',pending:1};await ui.refresh();assert.match(text(get('ai-tasks')),/等待原任务核验/);
 console.log('AI failure coverage, domain counts, bounded queue and incomplete/proof states verified');
})().catch(e=>{console.error(e);process.exitCode=1;});
