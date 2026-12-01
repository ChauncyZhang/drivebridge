# T08 复杂合并与安全补偿验收

- 30 个受控合并案例通过。19 个取得与原请求绑定的云端回读凭证，11 个在写入前等待或拒绝。独立断言覆盖不等长编辑、重复锚点、段落移动、删除与修改、中文和转义、较新的冲突草稿、链接及媒体归属。
- 能唯一对应的改动保留本地意图与独立远端内容。验收同时核对原始素材、资源和审核记录，无法明确对应的复合变更保持待确认。
- 补偿在授权有效时保留撤销发生前后的独立编辑，发生较新的本地保存或草稿时保留最新内容。关闭权限后，计划到派发的两个边界分别为零新写入。派发后关闭权限时，原写入可以回读，剩余工作停在派发前。
- 受控受管 CLI 进程验证了持久日志提交后、凭据等待期间撤权的顺序。新增加的并发验收还覆盖同一 Apply 请求的两条并发路径和撤销时版本切换。

本机 54 个验收测试和子测试通过竞态检测，覆盖 AI、同步及 Markdown 三包。真实飞书和正式模型验收仍由 T11/T12 执行。

```sh
go test -race ./internal/bridge/ai ./internal/bridge/sync ./internal/bridge/markdown -run '^TestAIMerge|^TestMerge(Input|Ledger|Decision|Rejects)|^TestAICompoundMarkdown|^TestAIUndo|^TestUndo(ManagedCLI|Format)|^TestNativeList' -count=1
```
