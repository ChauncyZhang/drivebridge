# T04 partial — 原任务完成证明和等待展示

状态：本组件代码 9adc0ce657005bcc236f53632476d1ff483fa534 的定向测试、最后完整 Bridge Go 回归、47项 Node 和相关 race 均 exit0。T04 整项仍未完成，也没有原生、实际模型或真实云端完成声明。

## 实际实现

- intake 首次交接保留 OriginalFailure，后续更新不能替换原 episode、generation、目标和资源绑定。故障 DTO 增加 SourceBinding，只包含私有身份/路由的摘要。
- 新完成证明通过认证 POST /ai/failure-resolution 取得，manager 核对返回的完整原故障、账号身份及摘要；runner 再核对原 task/revision/owner/cycle/episode/generation。模型没有提交完成证明的入口。
- 文件必须有原 job 的 synced、发布完成和确认快照；目录必须有同一故障周期内、晚于原失败及最近失败的完整成功观察；namespace 必须是原操作的云端步骤确认，排除本地回执、取消、未确认派发及路径变化。
- 后续 AI 修复利用已有按 generation 保存的 trace、immutable validation、原 entry 恢复记录和 receipt，逐层核对原输入到新 job 的关联。一层和两层后续修复均经原执行器 SyncEntry 后验验证。仅接纳计划或一次读取成功不能关闭旧故障。
- 快照及资源 blob 在数据库读事务外逐块核对 SHA256，之后再次读取原始状态；缺失/损坏、更新的保存、错误身份/任务/episode/generation及取消均拒绝自动关闭。
- 完成证明不依赖可重建故障索引。目录 CycleID 在原故障记录中持久化，重试及索引丢失/重建保持 episode；实际 producer 写入可接续旧索引保存的周期。旧数据的完整离线采用仍由 T06 实施，不提前安装。
- runner 每次认领最多8个后验检查；检查点独立于 task CAS，30秒轮转，不收费或创建模型 attempt。后台有界检查也可在 AIoff 时核对已有结果。
- 成功后状态为 resolved_by_followup，保留原诊断、预算、等待历史和具体证据，晚到的旧处理阶段不能覆盖完成。只关闭匹配原 episode 的 intake，不影响后来的故障。
- 学习规则的旧完成路径对规范 owner 强制校验当前 scope、identity、原 generation，避免绕过新的归属检查。
- UI 显示每日/周期等待、UTC恢复时点、原周期消耗，以及后续处理的独立确认依据；历史状态/预算保留，已确认任务不再显示停止按钮。

## 实测边界与记录

- RED：缺少完成 DTO/接口；规则旧路径可跨 canonical identity；namespace 原路径改变仍被确认；索引丢失隐藏了真实完成；目录周期仅存在于索引；UI 未识别新状态。
- GREEN：源事实 store、真实 sync executor、runner repository、认证 worker IPC 及 UI 定向用例通过；拒绝反例未被关联为完成，完成查询路径没有云端变更能力。
- 持续检查公平轮转及 task revision 不受 bookkeeping 影响；已耗尽的8次周期预算不会因完成关联清零。
- Node 全部47项通过。相关 AI/store/sync/manager race exit0，仍有既有 macOS LC_DYSYMTAB linker warning，无 race 报告。
- 最后完整命令：go test ./internal/bridge/... ./cmd/feishu -count=1，exit0；manager205.830s、store103.487s、sync163.314s。日志见 t04-proof-full-go.log，SHA256清单见 t04-proof-sha256.json。

测试夹具最初缺少目录路径索引、实现最初误按裸 Snapshot 读取 snapshotRecord 包装，均已定位并修正；这两项不当作用户已有产品问题。正式0.2.43及其配置、SK、云端业务内容均未修改。

## 后续尚需完成

T04 的网络/凭据/权限/worker/冷却及观察等待的实际事件生产、有界复核和通知聚合；与 T06 的旧 owner/预算/周期迁移及协议下限交接。T05/T07/T08–T12 及真实7目录处置继续保留未验证，不因本组件通过而勾选整项。
