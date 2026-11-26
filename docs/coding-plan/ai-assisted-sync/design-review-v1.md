# AI 辅助同步设计复核记录

日期：2026-11-26。仅为设计复核，不是实现或运行验收。

## 范围与方式

作者先按用户需求、当前 main 源码自查。随后由独立代理 `/root/ai_design_review` 使用新上下文进行只读实施者复核；没有改代码，没有二次分派。

独立审查者完整阅读 design.md、design-gate.json，核对本地 main SHA，并阅读 `sync/resolve.go`、`sync/docx.go`、`manager/conflicts.go`、`markdown/resolution.go`、`store/conflicts.go`，检索 store/retry/online recovery 未知结果保护。

## 独立复核原始结论

“nothing important left”：没有仍须作者回答、会影响实施计划正确性的关键问题。

| 视角 | 实际结论与依据 |
| --- | --- |
| 逻辑与责任边界 | §4–§8 区分诊断、候选、确定性验证、人工决策及云端确认；AI 不取得状态确认或云端执行权 |
| 并发与未知请求 | §5、§7、§8.3、§9 覆盖指纹失效、幂等 admission、取消/晚到、重启和禁止重放；Store.resolve 对 in-flight 返回 ErrUnknownResult，syncDoc 先核验已派发操作 |
| 接口可执行性 | §3 的 Responses 子集、能力降级、失败行为和 §8 的交接、patch 基底、审批及接口可以拆成任务；精确 Go 类型/schema 明确交给 T01 和 development |
| 验收充分性 | §6、§10、§12 定义格式证明、语义审阅、逐步回读、故障注入、模型及真机验收；未验证的外部服务/平台事实披露明确 |

独立复核同时提醒：“实施时须实现设计要求的 draft 指纹原子核验及受限 admission；现有 Resolve 会先保存 draft，不能将其直接包装后视为满足新契约。”这是实现约束，不是需要用户补答的问题。

## 作者核验与修订

| ID | 观察 | 核验 | 处置 |
| --- | --- | --- | --- |
| F01 | 既有 Resolve 在版本检查前保存草稿，直接复用可能先覆盖新人工草稿再返回错误 | 成立。`ui/server.go` resolve 分支先调用 SaveDraft；`sync/resolve.go` 在 entryLock/generation 检查前调用 SaveDraft；`store/conflicts.go: SaveDraft` 未比较原 draft hash | §6.2 明确禁止直接包装旧入口，要求专用 admission，在 worker 原子事务内比较 draft/generation/审阅记录/in-flight 后才更新草稿与新 generation；版本失败无草稿副作用 |
| F02 | AI repository 与 worker store 分离时，apply 状态可能因崩溃不同步 | 作者追加的边界自查；独立审查要求的幂等 admission 已有，但跨库投影需要明说 | §8.3 明确 receipt 与 generation 在同一 store 事务；AI applied 为可恢复投影，不能靠跨库同时成功 |

修订后作者重新核对 §5/§6.2/§8.3/T08/R07，契约一致。没有尚待用户决定才能交付本次计划的阻塞项。自动语义合并不在默认方案内；用户后续可调整设计偏好。

## 验证边界

- 方案包含 S01–S36 共 36 个唯一场景，R01–R09 共 9 项验收，T01–T10 共 10 项开发任务。
- 关卡 JSON 十项齐全，95 分、无关键设计未知；validate_records 校验通过。此检查只验证记录格式和状态，不证明产品正确。
- 真实 endpoint、SK、模型能力、平台安全存储、飞书回读与模型质量尚未联调，均属于后续验收。
- 本轮未改产品代码、未调用真实模型或飞书修改 API、未运行产品测试、未创建提交或合并分支。

结论：设计已完成一轮独立复核及作者补充核验，可交付用户审阅并据此细化开发文档；不代表用户批准实现，也不代表功能已完成。
