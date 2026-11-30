'use strict';
const assert=require('node:assert/strict'),fs=require('node:fs'),vm=require('node:vm');
class Element { constructor(){this.children=[];this.hidden=false;this.listeners={};this.classList={toggle(){}};}append(...items){this.children.push(...items);}replaceChildren(...items){this.children=items;}addEventListener(k,f){this.listeners[k]=f;}setAttribute(){} }
const elements=new Map(),get=id=>{if(!elements.has(id))elements.set(id,new Element());return elements.get(id);};
const recovery=require('../assets/recovery-view.js');
const context={document:{getElementById:get,createElement:()=>new Element(),querySelectorAll:()=>[]},window:{DriveBridgeRecovery:recovery,DriveBridgeBatch:require('../assets/batch-view.js'),DriveBridgeAuth:{create:()=>({})},DriveBridgeDiscovery:{create:()=>({})},addEventListener(){}}};
const source=fs.readFileSync(require.resolve('../assets/app.js'),'utf8');
vm.runInNewContext(source.replace('  start();','  globalThis.renderOverall=renderGlobalStatus;'),context);
const state={running:true,cloud_state:'synced',queued:0,inflight:0,conflicts:0};
for(const detail of [{directory_index:{failed:7}},{history:{maintenance_error:'history_timeout'}},{history:{over_budget:true}},{history:{last_error:'history_io'}}]){
 const current={...state,...detail};context.renderOverall({mounts:[{id:'mount',state:current}]});
 assert.equal(get('global-status').textContent,'同步遇到问题','directory/history failure cannot be hidden by file sync success');
 assert.deepEqual(recovery.cloudChip(current,true),['上传已确认','ok'],'file confirmation retains its own meaning');
}
context.renderOverall({mounts:[{id:'mount',state:{...state,directory_index:{failed:0},history:{}}}]});
assert.equal(get('global-status').textContent,'同步正常');
console.log('overall status preserves file semantics while exposing directory and history failures');
