# AI 自动处理实施文档复核

日期：2026-11-26；范围：design.md V2 + §16、development.md、development-gate.json。本轮只读源码和编写计划，未运行产品验证。

## 方式与范围

作者先读设计及 manager/worker/IPC/store/schema/markdown/CLI/integration 实现，建立需求→差异→任务映射。独立审查者 `/root/ai_implementation_review` 使用新上下文只读复核完整两份文档与关卡，并按需核对代码；未改文件、未再分派。

复核关注：是否真正无人值守、共享接口可执行性、单 writer/跨进程所有权、迁移与未知操作、任务依赖、真实验收条件。独立审查首轮发现一项关键接口缺口，后续针对同一链路复核两次，没有重复整篇审核。

## 发现与闭合

| ID | 观察 | 核验 | 修订 |
| --- | --- | --- | --- |
| F01 | Registry.Publish 只接受含 AI generation/snapshot 的 AICompletedRepair，但目录刷新/恢复依赖成功没有这些对象 | 成立，恢复和内容修复不是同一种证据 | §4.1 增加 worker 权威 AICompletedRecovery 和严格二选一 AILearningEvidence；Publish 验证对应 receipt；I02 新增 ai_recovery_receipts，I10记录后置条件，I11 TestAILearnRecoveryWithoutGeneration |
| F02 | 新增恢复 receipt 查询后，ActionID 仅在返回值；响应首次丢失，runner 无 ID 可查询 | 成立，输出中的 ID 无法为丢失响应提供恢复键 | 增加 runner 先持久化的 AIRecoveryRequest（ID/hash/expected/action），worker 先存 intent，同ID同hash查询结果、异hash拒绝；I10 TestAIRecoveryLostResponseReceipt 验证重启不重做 |

独立审查最终原文结论：“原发现及 ActionID 链已闭合，nothing important left。”明确只针对文档契约，不代表实现或测试通过。

## 作者额外自查

1. 当前 store Open 仅接受 schema 1–4；新持久规则语义必须提高 reader floor 到 5，避免旧程序忽略新字段继续派发。
2. 旧任务没有 bundle 字段，不能仅以升级时当前规则推定 legacy；须重现已有投影/hash，缺证明保留旧记录。
3. 脱敏会改变字节偏移，新增本机 SourceMap、完整目标还原和占位符保护，不能直接把外发 offset 写回原文件。
4. 前台保存只读取已预加载内存 bundle ref，规则 I/O/编译在后台；不得因学习规则拖慢 save/fsync。
5. 新 generation/receipt 同事务，AI repo 是派生投影；恢复动作也有独立持久 intent/receipt。
6. I03 在 I01共享 DTO 固定后开始，消除原 DAG 的表述不一致；UI 模板已核对为 assets/index.html。
7. R01–R10、S01–S44 均有对应任务；I01–I14 连续完整。接口及错误字段、当前源码路径、相对链接、元数据和设计摘要重新校验。

## 交付边界

开发文档可用于执行前审阅；自动化目标不再要求逐项批准。实际执行需配置 Responses 服务、OS安全存储、隔离飞书资源和双平台环境。模型质量、真实接口、原生挂载、安装、故障恢复及最终审核仍是未来必需验证，本文不把它们写为已通过。

结论：实施方案完成独立复核、关键发现修订及定向闭合，可交付。未创建 Goal，未开始编码，未提交/发布。
