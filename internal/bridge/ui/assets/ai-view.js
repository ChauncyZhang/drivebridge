'use strict';
(function(root){
  const labels={resolved_by_followup:'已由后续处理修复',resolved_by_rule:'已由学习规则修复',waiting_condition:'等待条件恢复',waiting_slot:'等待执行名额',waiting_recheck:'等待原任务核验',waiting_maintenance:'等待历史维护',waiting_worker:'等待挂载恢复',queued:'排队中',diagnosing:'分析原因',planning:'规划修复',validating:'校验候选',executing:'已提交，正在同步',verifying:'等待云端回读',recovering:'规划上游恢复',executing_recovery:'执行恢复',verifying_recovery:'核验恢复结果',learning:'学习可复用规则',completed:'已处理',stopped:'待外部条件',stale:'输入已变化',canceled:'已取消',awaiting_review:'等待审阅'};
  const waitLabels={daily_budget:'等待每日预算恢复',cycle_budget:'等待本问题预算条件',worker:'等待挂载恢复',service:'等待服务恢复',credentials:'等待重新登录',permission:'等待访问权限恢复',observation:'等待原操作结果',ai_configuration:'等待 AI 接口设置修正'};
  function create({document,api,openAccount}){
    const $=id=>document.getElementById(id),make=(tag,text)=>{const e=document.createElement(tag);if(text!==undefined)e.textContent=text;return e;};
    let settings=null,secretState="missing",automaticMount="",loaded=false,flight=null;
    let profileNames=new Map(),groupDetails=new Map();
    function notice(text,error=false){$('ai-feedback').textContent=text;$('ai-feedback').classList.toggle('error',error);}
    function renderHealth(health){
      const card=make('article');card.className='ai-result';card.setAttribute?.('role','status');
      const states={unknown:'异常扫描尚未完成',incomplete:'异常扫描尚未完成',issues:'已发现待处理问题',verifying:'等待原任务核验',healthy:'异常扫描完成'};
      card.append(make('strong',health?.schema_version===1?(states[health.state]||states.unknown):states.unknown));
      if(health?.schema_version===1){
        const d=health.domains||{};card.append(make('p',`文件问题 ${d.file||0} · 目录问题 ${d.directory||0} · 目录操作问题 ${d.namespace||0} · 历史问题 ${d.history||0}`));
        card.append(make('p',`活动 ${health.active||0}，等待名额 ${health.waiting_slot||0}`));
        const reasons={waiting_upgrade:'等待后台升级',waiting_worker:'等待挂载恢复',waiting_identity:'等待账号身份核验',waiting_service:'等待历史测量或服务恢复',disabled:'AI 已关闭',indexing:'正在建立异常索引',scanning:'正在扫描异常'};
        for(const state of new Set((health.scans||[]).map(s=>s.state))){if(reasons[state])card.append(make('p',reasons[state]));}
      }
      $('ai-tasks').append(card);
    }
    function renderBudget(usage){
      const field=$('ai-budget-usage');
      if(usage?.schema_version!==1){
        field.textContent='今日额度消耗待核对。';
        return;
      }
      let text=`今日（UTC ${usage.day_utc}）已计入 ${usage.used} / ${usage.limit} 次，剩余 ${usage.remaining} 次。已报告 Token，输入 ${usage.input_tokens}，输出 ${usage.output_tokens}。`;
      if(usage.unknown_usage_calls)text+=`另有 ${usage.unknown_usage_calls} 次用量未知。`;
      field.textContent=text;
    }
    function render(view,config){
      profileNames=new Map((config.profiles||[]).map(profile=>[profile.id,profile.name]));
      settings=view.settings;secretState=view.secret_state;$('ai-endpoint').value=settings.endpoint;$('ai-model').value=settings.model;$('ai-mode').value=settings.mode==='review'?'diagnose':settings.mode;
      $('ai-learn').checked=settings.learn_rules;$('ai-use-rules').checked=settings.use_learned_rules;
      const b=settings.budgets;$('ai-budget-daily').value=b.daily_calls;$('ai-budget-cycle').value=b.cycle_calls;$('ai-budget-learning').value=b.learning_calls;$('ai-budget-context').value=b.context_bytes/1024;$('ai-budget-queue').value=b.queue_size;
      $('ai-key-state').textContent={missing:'尚未配置密钥',persistent:'旧版密钥位于系统钥匙串；保存时将迁移到本地文件',local_file:'密钥已保存在本地明文文件，不使用系统钥匙串',session:'密钥仅保存在当前后台进程内存中；重启后需重新输入'}[view.secret_state]||'密钥状态待检查';
      automaticMount=view.automatic_mount||'';
      const account=(config.mounts||[]).find(mount=>mount.id===automaticMount);
      $('ai-mount-field').hidden=!!automaticMount;
      $('ai-account-scope').hidden=!automaticMount;
      $('ai-account-scope').textContent=automaticMount?`处理范围为${account?.display_name||account?.name||'账号盘'}内的全部异常。`:'';
      $('ai-mounts').replaceChildren();for(const mount of config.mounts||[]){const o=make('option',mount.display_name||mount.name||mount.id);o.value=mount.id;o.selected=(settings.allowed_mounts||[]).includes(mount.id);$('ai-mounts').append(o);}
      $('ai-save').disabled=false;$('ai-probe').disabled=settings.mode==='off';
    }
    function taskCard(task){
      const resolved=Boolean(task.rule_resolution||task.resolution),card=make('article');card.className='ai-result';
      const waiting=task.state==='waiting_condition',sharedCooldown=waiting&&task.wait?.condition?.event==='shared_cooldown_elapsed';
      const heading=sharedCooldown?'等待飞书限流结束':(waiting&&waitLabels[task.wait?.reason])||labels[task.state]||task.state;
      const summary=sharedCooldown?'同类操作共用飞书返回的等待时间。后台会自动复核。':(resolved?'原诊断：':'')+(task.summary||task.last_error||'后台处理中');
      card.append(make('strong',heading),make('p',summary));
      if(task.rule_resolution)card.append(make('p','确认规则已处理该输入，云端回读成功。原失败记录和预算保留。'));
      if(task.resolution){const kinds={job_f3:'原同步任务回读确认',directory_observation:'目录完整刷新确认',namespace_confirmation:'原目录操作确认',ai_followup_f3:'后续 AI 修复回读确认'};card.append(make('p','确认依据：'+(kinds[task.resolution.result?.kind]||'原任务独立核验')+'。原失败记录和预算保留。'));}
      if(task.state==='waiting_condition'&&task.wait?.reason==='daily_budget')card.append(make('p','每日额度在 UTC 00:00（北京时间 08:00）恢复，后台将按原任务继续。'));
      if(task.state==='waiting_condition'&&task.wait?.reason==='ai_configuration')card.append(make('p','保存新的接口、模型或密钥后，后台将按原任务和预算重新检查，无需逐个重试。'));
      if(task.state==='waiting_condition'&&task.wait?.reason==='cycle_budget')card.append(make('p','本周期消耗跨日或重启不会清零。'+(['cycle_calls','learning_calls'].includes(task.budget_stop?.dimension)?'明确提高对应限额后，后台重新核验。':'当前保护上限保持，已保留原输入和诊断。')));
      if(task.losses?.length)card.append(make('p','表现格式变化：'+task.losses.join('；')));
      if(task.last_error&&!sharedCooldown)card.append(make('p',(resolved?'历史状态：':'状态：')+(task.last_error==='creation_merge_base_unverified'?'等待原对象和共同版本核验':task.last_error)));
      if(task.validation_feedback){const f=task.validation_feedback;card.append(make('p','校验反馈：'+f.code+' · '+f.field+(f.allowed?.length?' · 允许值：'+f.allowed.join(', '):'')));}
      if(task.budget_stop){const b=task.budget_stop,names={daily_calls:'每日调用',cycle_calls:'本问题周期调用',learning_calls:'学习调用',cycle_active_seconds:'本周期活动秒数',candidate_plans:'不同候选方案',entry_cycles_24h:'本文件24小时问题周期'};card.append(make('p',(resolved?'历史预算：':'触发预算：')+(names[b.dimension]||b.dimension)+' '+b.used+' / '+b.limit));}
      if(task.response?.decisions?.length){const detail=make('details');detail.append(make('summary','查看处理依据'));for(const d of task.response.decisions)detail.append(make('p',d.reason+'（'+d.choice+'）'));card.append(detail);}
      if(task.completed&&task.receipt&&!task.receipt.original_request_id){const undo=make('button','撤销本次 AI 修改');undo.className='button small';undo.addEventListener('click',async()=>{undo.disabled=true;try{await api('/api/ai/undo','POST',{task_id:task.id,request_id:crypto.randomUUID()});notice('已创建补偿修改；后续编辑会保留，等待后台回读。');}catch(e){notice(e.message,true);}finally{undo.disabled=false;}});card.append(undo);}
      if(!['completed','stopped','stale','canceled','resolved_by_rule','resolved_by_followup'].includes(task.state)){const cancel=make('button','停止此任务');cancel.className='button small';cancel.addEventListener('click',async()=>{try{await api('/api/ai/cancel','POST',{id:task.id});await refresh();}catch(e){notice(e.message,true);}});card.append(cancel);}
      return card;
    }
    async function readOverview(){
      const overview=await api('/api/ai/overview').catch(()=>null);
      if(overview?.ready&&Array.isArray(overview.tasks)&&Array.isArray(overview.actionable_waits))return overview;
      const [tasks,status]=await Promise.all([api('/api/ai/tasks'),api('/api/ai/status')]);
      return {tasks,health:status?.health,actionable_waits:[]};
    }
    function renderTasks({tasks,health,actionable_waits:waits}){
      const list=$('ai-tasks');list.replaceChildren();renderHealth(health);
      const nextDetails=new Map(),cards=new Map();
      for(const group of waits){
        if(!['credentials','permission','ai_configuration'].includes(group.reason)||!group.id||!Number.isInteger(group.count)||group.count<1)continue;
        const card=make('article');card.className='ai-result';
        const account=profileNames.get(group.profile_id);
        card.append(make('strong',(account?`${account} · `:'')+waitLabels[group.reason]),make('p',`${group.count} 个任务在等此条件恢复。`));
        const configure=group.reason==='ai_configuration';
        if(configure||openAccount){
          const action=make('button',configure?'前往 AI 设置':'前往账号授权');action.className='button small';
          action.addEventListener('click',()=>{
            if(configure){$('ai-endpoint').scrollIntoView?.({block:'center'});$('ai-endpoint').focus?.();}
            else openAccount(group.profile_id);
          });
          card.append(action);
        }
        cards.set(group.id,card);list.append(card);
      }
      for(const task of (Array.isArray(tasks)?tasks:[]).slice().reverse()){
        const card=cards.get(task.actionable_group);
        if(!card){list.append(taskCard(task));continue;}
        let details=nextDetails.get(task.actionable_group);
        if(!details){
          details=make('details');details.open=groupDetails.get(task.actionable_group)?.open===true;
          details.append(make('summary','查看近期任务'));card.append(details);nextDetails.set(task.actionable_group,details);
        }
        details.append(taskCard(task));
      }
      groupDetails=nextDetails;
      if(!tasks?.length&&!cards.size)list.append(make('p','暂无 AI 任务；符合范围的异常会由后台自动发现。'));
    }
    async function refresh(){
      if(!loaded)return;
      const budget=api('/api/ai/budget-usage').catch(()=>null);
      try{
        const [overview,rules]=await Promise.all([readOverview(),api('/api/ai/rules')]);renderTasks(overview);
        $('ai-rules').replaceChildren();for(const record of Array.isArray(rules)?rules:[]){const row=make('p',`${record.quarantined?'已隔离':'已生效'} · ${record.rule.kind==='recovery'?'恢复步骤':'格式规则'} · ${record.rule.source} · ${record.rule.entry_id?"原文档范围":"当前挂载的同类文档"}`);if(!record.quarantined){const button=make('button','停用');button.className='button small';button.addEventListener('click',async()=>{try{await api('/api/ai/quarantine','POST',{id:record.rule.id});await refresh();}catch(e){notice(e.message,true);}});row.append(' ',button);}$('ai-rules').append(row);}
      }catch(e){notice(e.message,true);}
      renderBudget(await budget);
    }
    function load(){if(flight)return flight;flight=(async()=>{try{const [view,config]=await Promise.all([api('/api/ai/settings'),api('/api/config')]);render(view,config);loaded=true;await refresh();}catch(e){notice(e.message,true);}finally{flight=null;}})();return flight;}
    $('ai-form').addEventListener('submit',async event=>{
      event.preventDefault();if(!settings)return;$('ai-save').disabled=true;
      const next={...settings,endpoint:$('ai-endpoint').value.trim(),model:$('ai-model').value.trim(),mode:$('ai-mode').value,allowed_mounts:Array.from($('ai-mounts').selectedOptions).map(o=>o.value),learn_rules:$('ai-learn').checked,use_learned_rules:$('ai-use-rules').checked,budgets:{daily_calls:Number($('ai-budget-daily').value),cycle_calls:Number($('ai-budget-cycle').value),learning_calls:Number($('ai-budget-learning').value),context_bytes:Number($('ai-budget-context').value)*1024,queue_size:Number($('ai-budget-queue').value)}};
      if(automaticMount)next.allowed_mounts=[automaticMount];
      if(next.mode!=='off'&&!next.allowed_mounts.length){notice('启用 AI 前请先添加并选择允许处理的挂载；也可先关闭 AI 保存接口设置。',true);$('ai-save').disabled=false;return;}
      const secret=$('ai-key').value;$('ai-key').value='';
      try{await api('/api/ai/settings','PUT',{revision:settings.revision,settings:next,secret:secret||null,session_only:$('ai-session').checked,delete_secret:false,migrate_to_local:!secret&&!$('ai-session').checked&&secretState==='persistent'});notice('AI 设置已保存。');await load();}catch(e){notice(e.message,true);}finally{$('ai-save').disabled=false;}
    });
    $('ai-probe').addEventListener('click',async()=>{
      try{
        const task=await api('/api/ai/probe','POST',{});
        const messages={completed:'接口检查已通过。',queued:'接口检查已排队，可在下方查看结果。'};
        notice(messages[task?.state]||'可在下方查看原接口检查的状态。');
        await refresh();
      }catch(e){notice(e.message,true);}
    });
    $('ai-reload').addEventListener('click',load);
    return {load,refresh};
  }
  root.DriveBridgeAI={create};
})(window);
