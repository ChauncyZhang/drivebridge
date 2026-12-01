# T04 partial — 条件复核、冷却与通知

状态：组件源码 `7a507a1556a315b79538b5b9e9b6205aaf4236c0` 的定向行为测试、最终 AI/manager 全包、最终定向 race 和47项 Node 均 exit0。初轮完整 Bridge 回归亦已通过，具体源码边界见下文。T04 不标记完成，不安装候选。

## 实现与边界

- `CaptureEpoch` 对文档绑定原输入，对目录/binary/namespace 使用稳定来源摘要和明确失败事实，排除重试 ID、时间和倒计时。错误码或实际内容改变可触发复核；纯轮询不触发新模型诊断。
- 外部等待保留原 task/owner/episode/cycle；唤醒事件额外绑定 task revision，避免一个对象的变化唤醒其他对象或覆盖更新的状态。
- 认证完整异常扫描后，有界调用 worker CaptureAI；每次最多8项、每项1秒、30秒公平复核检查点。检查点独立于 task CAS，纯复核不创建模型 attempt。
- 服务端冷却期间不调用模型；排队后及诊断/规划/恢复前重新捕获的冷却均有效。`RetryAfterSeconds` 转换饱和处理，避免上游最大 duration 向上取整后溢出成过去时间。冷却延长时不提前唤醒。
- 通用 worker 错误发生在已持久化变更意图之后，恢复阶段只能核验原请求。旧 waiting_worker/executing 也规范为 verifying；policy revision 变化不能清除原请求。
- 已准入请求的 receipt_observation 只认证 worker 可用性，不重新捕获内容或创建模型客户端。关闭 AI、移除 AllowedMounts 后仍可查询原请求；用户主动停止挂载不会触发 Start。
- 登录/权限必要通知按配置、profile、身份、固定原因及 UTCday 合并；普通设置保存不重置通知。同原因20个文件只认领一次；其他身份独立。worker/服务/观察/预算等待不产生人工弹窗，原 Notify 偏好继续生效。
- `unsupported` 等真正人工处置保留 stopped；没有因为等待框架而伪装成可自动修复。

## 已检查的行为

- Pipeline：首次诊断调用1次并持久等待；相同语义捕获不唤醒；实际输入/错误变化可继续；跨 owner、旧 task revision、取消、未来条件和预算等待被拒绝。
- 复核队列：5项按2/2/1/0轮转，30秒后重新可查，不修改 task revision，不跨账号。
- 真实 store/worker/认证 IPC，捕获边界受控：unchanged、changed、wrong_target、stopped、off、canceled、cooldown、cooldown_extended、cooldown_maximum、passive_off、passive_stopped、passive_revoked，共12种场景。
- 原意图：Apply 与 Recovery 连接丢失后保留原 ID；关闭 AI/修改 policy 后不重新派发，旧 waiting_worker 不丢待确认请求。
- 通知：20个同因登录等待只认领一次，普通设置 revision 改变不新增通知；另一原因及另一身份可独立提示；临时等待无通知。

## 证据与非证据

`t04-observation-components.log` 为最后定向通过；`t04-observation-final-race.log` 为最后相关 race，通过且无 race 报告，仍有既有 macOS LC_DYSYMTAB linker warning。`t04-observation-node.log` 为47项 Node 通过。

`t04-observation-full-go.log` 是边界补充前完整 `go test ./internal/bridge/... ./cmd/feishu -count=1`，exit0；manager249.164s/store129.381s/sync181.531s。最后补充了最大冷却、诊断时新冷却、transport/TLS分类及撤权只读入口，因此最终 `go test ./internal/bridge/ai ./internal/bridge/manager -count=1` 结果另存 `t04-observation-final-packages.log`，exit0，AI10.684s/manager147.609s。不得用早一轮日志冒充最后源码完整 Bridge 回归。

保留最初 RED、通知 RED、原意图/policy RED、撤权 RED、冷却 RED 和边界 RED。初次边界命令的 manager 选择为空不是通过证据；独立 manager 命令已实际复现并修复其问题。第一次撤权夹具在 auto 模式下配置空 AllowedMounts 不合法，改为 off 模式后再复现真实失败，不把夹具问题当产品缺陷。

## 尚未达到的范围

凭据/权限恢复但旧记录未变的可靠信号，原任务中段 worker 恢复但捕获语义未变，以及 Responses 服务恢复的生产端仍需接入；`needs_observation` 与带 StopReason 的外部条件应继续核对类型化处置覆盖。T06 仍需迁移旧 owner/周期/预算/取消及协议下限。它们不能由本组件模拟边界通过推导为完成。

无真实模型调用或真实云端故障注入；正式0.2.43、账号盘设置、SK和业务内容没有变化。当前7项真实目录异常、后续T05–T12及V01–V22/S01–S44的原生门槛继续保留。
