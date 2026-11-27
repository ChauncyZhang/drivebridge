# Native AI merge verification and repair Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [x]`) syntax for tracking.

**Goal:** 验证并修复真实飞书 docx 内容冲突的自主合并，减少人工处理。

**Architecture:** 沿用规则优先、三方捕获、Responses 决策、确定性校验、正常同步器执行和独立云端回读链路。先用独立测试配置的唯一自有文档重现，再对实际失败写回归测试和最小修复。

**Tech Stack:** Go、现有 Responses client、worker IPC、macOS 独立测试包、官方飞书 CLI。

**Spec:** `docs/coding-plan/ai-assisted-sync/design.md` sections 4, 11, 14, 16（用户已授权自主合并及继续优化；不重新请求逐项确认）。

## Global Constraints

- 保留正式版 0.2.32，沿用现有隔离工作树和独立测试配置；SK 继续本地文件存储，不输出密钥。
- 只修改本轮唯一命名的自有测试文档，不改旧目录的原始文档。
- 不改变 preserve_local_intent 默认策略；不因 AI 声称成功而跳过 F3 或回读。
- 未知派发不重试；重新保存、手动重试、探测和 AI 调用数量如实记录。
- 不把本轮 docx 结果外推为普通 md、所有富格式、上游恢复或整体发布通过。

## Review Focus

- UTF-8/Markdown 转义造成模型决策范围不准确时，应有可修正的反馈且不放宽来源校验。
- 独立远端改动不得被本地事实选择覆盖，冲突金额不得凭空折中。
- 草稿、新一代本地保存或远端版本变化后不得提交旧候选。
- 云端已写但未知结果不能按失败重放。
- 任务 completed 必须有最终 snapshot，测试不能仅断言队列为空。

### Task 1: 真实冲突与最小修复闭环

**Files:**
- Test/create: 本计划 workspace 的 native actor、真实用例和脱敏证据。
- Modify (real failure reproduced): `internal/bridge/ai/{client,prompts,validator}.go`，新增 `merge_context.go` 为模型生成已脱敏来源的精确变更范围；不改 worker 准入与 F3。
- Test: `internal/bridge/ai/merge_test.go` 与根因组件的现有测试文件。
- Record: `docs/coding-plan/ai-assisted-sync/implementation-evidence/native-merge-2026-11-27.md`。

**Interfaces:**
- Consumes: `WorkerPort.CaptureAI/ValidateAI/ApplyAI/CompletedAI`，UI tasks/status，现有受限 cloud client。
- Produces: 一个真实 conflict 自动完成的任务与最终云端内容证明；若有代码修改，提供回归测试与新独立测试包。

- [x] 建立金额 100 的唯一新文档并正常同步、独立回读基线。使用独立远端 actor 将金额改成 110 并加入远端独立内容，本地改成 120 并加入本地独立内容。每个远端 mutation 一次尝试，未知结果停止并只读检查。
- [x] 观察规则是否失败以及 AI 实际阶段和反馈，不人工提交合并候选。Expected: AI 选择已有本地金额 120，保留双方独立内容和不变段落，或捕获明确失败根因。
- [x] 若失败，先写精确回归测试并观察 RED；仅修改证据支持的根因，再观察 GREEN。测试覆盖上述五类 Review Focus；已有有效覆盖可引用，不能为流程制造无意义新测试。
- [x] Run `go test ./internal/bridge/... ./cmd/feishu -count=1`，必要时目标 race 与 UI Node suite。Expected: PASS；保留全部实际失败和最终修复结果。
- [x] 若修改产品，构建/安装 0.2.42 独立测试包，再运行新唯一文档用例。Expected: 实际 AI 自动接管、F3 完成、独立云端语义匹配，冲突关闭。
- [x] 记录实测边界并提交；一次独立审查本批改动，Important/Critical 用 RED→GREEN 修复，不循环审查。恢复 auto，确认挂载 synced、queued/inflight/conflicts 为 0。

## 已定位根因及实现补充

0.2.41 实测任务 ce44c908 连续三次正文正确而来源账本失败：selected_local.sources 包含 base；冲突行范围 [0,19) 少了换行，应为 [0,20)。4 次模型调用、82.95 秒模型活动、1 个正文候选（不是预算停止）。保留拒绝，新增静态字段反馈 `decision_source_side_mismatch` / `conflict_range_not_covered`；模型输入 `merge_changes` 含 hunk_id、range、base_range、conflicts_with，全部基于已脱敏 UTF-8 来源，不需要模型计算偏移。prompt 指示复制完整范围、基线上下文放 evidence_refs。

最终证据检查：`python3 -B docs/coding-plan/ai-assisted-sync/implementation-evidence/native-merge-2026-11-27/verify_evidence.py`；Expected: 两份真实结果 completed/F3/云端语义匹配、同诊断周期预算累计正确、当前 auto/local_file/synced/三队列0。
