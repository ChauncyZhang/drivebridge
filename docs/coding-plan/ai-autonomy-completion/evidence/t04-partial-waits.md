# T04 partial — 持久等待和预算唤醒

T04 尚未完成。本记录只覆盖等待核心与预算恢复路径；其他事件、证明和 UI 尚待接入。没有安装、云端或真实模型验收。

## 核心组件（2835c6656）

WaitState 保存原 task/cycle/owner/episode/target、条件、阶段及诊断。waiting_condition 不占活动队列、不直接进入执行。WakeEligible 只接受同一类型化 owner 的匹配事件，检查当前模式、worker运行观察、条件变化、冷却/日界、队列容量和原始预算。

原任务/周期保持不变；普通工作回到 queued 重新捕获，原诊断进入紧凑等待历史。已有 Apply/Recovery 只能恢复原请求的 readback；即使 AIoff 也不重新派发。取消、停挂载、不同身份、不匹配事件、未变化 epoch 均不唤醒。队列满保留等待，释放名额后继续。

真实 repository 关闭/重开与假时钟测试覆盖 UTC 日界、每日消耗、每周期8次不跨日清零、仅明确提高配置上限可继续。WakeEligible 与 ReserveCall 共用只读预算检查；唤醒不生成模型 attempt。

已执行：AI 包全套 exit0；等待定向 race exit0；manager 反馈/通知定向 exit0。日志前缀 t04-core-*。

## 实际预算路径（dd192a45954446c8c1b60e63b204f940aee1b819）

Pipeline 对规范 owner 的预算错误保存为条件等待。每日预算绑定下一 UTC 00:00；周期/候选等保护不成为次日自动重试。无规范 owner 的旧任务保留旧处置，待 T06 原预算和所有权迁移。

manager 只有在接受当前认证 worker 的完整故障页后才产生预算检查事件，使用当前 settings；worker 停止、协议不可用或身份拒绝不会生成唤醒。重新排队后仍需新捕获与既有执行准入。

RED：原 Pipeline 将预算错误直接终止；实际 worker 扫描不能唤醒已过日界任务。修复后定向 AI/manager runtime 用例通过。原测试中 Stop 参数数目错误已修正，产品 RED 见 t04-budget-worker-red.log。

相关 runtime race exit0（既有 macOS LC_DYSYMTAB linker warning，无 race 报告）。完整 AI/manager/UI 包回归 exit0（分别3.665s/109.380s/3.218s）；补充实际 worker 生命周期断言定向 exit0，停止的 worker 保持停止。完整日志见 t04-budget-packages.log，补充日志见 t04-budget-runtime-lifecycle.log。T04 其余范围继续保留未完成。

## 尚未完成

- 网络/凭据/权限/worker/观察等条件的实际事件生产与有界重核验，取消和用户停止时序。
- typed/legacy 原周期及 rolling owner 预算采用/迁移（与 T06 交接），固定保护与学习阶段的完整唤醒语义。
- ResolutionProof 精确关联 owner/episode/job/generation/身份及最终证明；新保存、缺失证明和取消反例。
- 等待 UI、原因聚合、通知语义及剩余 T04 全套门槛。
- 原生/真实服务门槛保持未验证；T04 不勾选完成。
