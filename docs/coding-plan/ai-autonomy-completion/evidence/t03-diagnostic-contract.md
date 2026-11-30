# T03 — 诊断证据、能力约束及协议纠错

状态：T03 受控开发任务完成，产品提交 f29489d1b。定向验证、相关 race 以及完整 `go test ./internal/bridge/... ./cmd/feishu -count=1` 均 exit0。完整日志见 t03-full-go.log，SHA256 清单见 t03-sha256.json。该完成范围不包括后续任务或真实云端验收。

## 已验证行为

- 程序产生绑定身份、generation、原始输入、阶段、API 码、派发结果及能力版本的 diagnostic_evidence。1061007 保持未知；拒绝权限仅说明原失败操作；不可见不证明删除；读取成功不授予写权限。
- 能力集合为 worker 广告与本机实现协议的交集。未知名称、版本和只读标记变化均不准入；描述使用程序固定文本。文件操作派发未明时只提供 observe_pending_operation；目录只提供只读 refresh_directory；namespace 不获得普通文件恢复权限。
- 诊断阶段也获得对应能力。恢复阶段再次核验所选动作属于当前集合。缺少恢复能力不会阻塞独立的内容转换规划。
- 目录 Expected.InputHash 绑定持久原始 DirectoryOnline；同一 ID/cause 但 API 码变化使旧计划失效。冷却倒计时不改变原始绑定。测试同时验证私有目录 token 不在捕获正文中。
- 协议反馈只包含程序定义的字段/允许值，不回显未知 JSON 键或值。重复键、UTF8 非法、类型、版本、任务类别、诊断动作和 repairable+stop_reason 组合均被拒绝。
- 无效或截断输出最多原地纠正两次，次数持久化并经过关闭/重开验证；原 cycle 和调用预算不变，没有半成品执行。第三次无效响应停止；合法纠正后反馈清除并进入下一合法阶段。
- 中文补丁范围非法时给出 patches[0].range；实际校验错误经 worker IPC 错误编码/解码后保留字段语义。既有 UTF8 decision range、源侧/覆盖、资源和未知写入反例由回归套件继续约束。

## RED / GREEN 证据

- task-3-facts-red：缺少 DiagnosticEvidence/AdmissibleRecoveryDescriptors 接口，编译失败；实现后的 facts-green 运行对应两项行为测试并通过。
- task-3-binding-pipeline-red 的 AI 部分：诊断未提供能力，恢复向未知派发暴露全部动作；pipeline-green 通过。该早期日志中的 sync 编译错误是测试夹具时钟位置写错，不作为产品缺陷证据。
- task-3-directory-red：夹具修正后，API 码变化仍未使计划失效；directory-green 通过。
- task-3-utf8-red：非法中文补丁只得到泛化错误；target-all 通过。
- task-3-content-ipc-red：内容规划含无关恢复阻塞，UTF8 字段在实际 IPC 错误中缺失；target-all 通过。
- task-3-target-all：AI/sync/manager 指定用例运行并通过，含协议纠错、预算、重启、能力拒绝、目录绑定和字段反馈。
- task-3-race：AI/sync/manager 相关用例 exit0。macOS linker 仍产生 LC_DYSYMTAB warning；无 race 报告。

## 验证边界

本项是受控协议、执行准入和证据契约验证，不是实际模型质量或真实云端恢复证明。没有读取真实 SK，没有模型/云端实调，没有覆盖正式安装。原生 7 目录处置、恢复完成证明、等待事件唤醒及历史维护仍分别由 T04/T05/T07/T11/T12 完成。
