# Confirmed Rule Retry Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans. Track steps with checkboxes.

**Goal:** 旧格式阻塞无需重新保存即可由确认规则自动恢复，历史状态准确关联。
**Architecture:** Store候选/CAS审计 + 调度器本地发现与原执行器 + F3证明/认证IPC + runner历史关联。
**Tech Stack:** Go, JavaScript, independent macOS native test payload.
**Spec:** docs/superpowers/specs/2026-11-27-rule-retry-design.md

## Global Constraints
保留jobID/generation/Local/预算；未知写入不重发；不可变原pin保留，新pin可审计；只有F3可标记完成；正式版保留，测试只写自建文档。

## Review Focus
- 同entry未确认前驱或create journal不能放过。
- 用户取消/隔离/挂载授权撤回/仅诊断必须生效。
- 人工规则版本、并发保存、bundle变化需CAS。
- 拒绝候选不能形成每秒验证循环。
- 历史关联不能凭仅接受或本地成功冒称云端完成。

### Task1: Durable adoption and automatic dispatch
- [x] RED Store freshness/negative cases and engine new-rule automatic retry with unchanged input.
- [x] Implement candidate/CAS/audit/negative cache and bounded scheduler entry; source proof and policy guards.
- [x] GREEN store/sync relevant tests and race.
### Task2: History and runtime evidence
- [x] RED F3-only history reconciliation and IPC/UI indication; implement.
- [x] Full bridge/cmd and Node/race verification, fresh scoped review, one fix pass.
- [x] Build/install independent0.2.41, real new blocked sample, enable confirmed rules without save/retry, independent cloud readback and history check.
- [x] Archive evidence and remaining roadmap; restore ordinary auto mode; commit.
