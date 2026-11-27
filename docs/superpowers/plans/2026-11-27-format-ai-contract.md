# Format AI Contract Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans. Track checkbox steps.

**Goal:** 修复真实mark候选的协议拒绝，减少无效重试，让预算可配置、停止原因可解释。
**Architecture:** 共享choice枚举、白名单反馈、内容导向计划哈希、类型化预算停止信息，复用既有独立证明与规则学习链。
**Tech Stack:** Go, JavaScript, Responses, native macOS test payload.
**Spec:** docs/superpowers/specs/2026-11-27-format-ai-contract-design.md

## Global Constraints
不改原有限额，不清零预算；正式版保留；真实SK不输出；只写自建测试文档；不以模型自评替代独立验证。

## Review Focus
- 枚举schema与校验器漂移、自由文本误填choice。
- 不可信内容不能混进程序生成的校验反馈。
- 同正文不同transform_id不能反复消耗方案槽。
- 预算变更不能丢旧设置或被页面重新读取覆盖。
- 全新格式缺少独立证明时不能自动发布规则。

### Task 1: Contract and budget clarity
Files: ai/protocol.go,validator.go,prompts.go,pipeline.go,budget.go,repository.go; model/ai.go; manager/ipc.go,ai_runner.go; ui/assets/ai-view.js,index.html; focused tests.
- [x] RED: schema enum, original mark rejection feedback, annotation-only plan hashes, budget dimension, UI budget save roundtrip.
- [x] Implement shared enum, field feedback IPC and retry input, canonical annotation-free plan hash, typed budget status, five budget controls.
- [x] GREEN: targeted then bridge/cmd full suite, relevant race and Node UI suite.
- [x] Fresh independent review, one fix pass if important findings.
- [ ] Commit.

### Task 2: Installed live evidence
- [ ] Build and verify independent0.2.40, preserve-stop only test worker, install.
- [ ] Probe file-backed credentials, test fresh owned mark sample, independently read cloud and rules; different input/model-off rule reuse where confirmed.
- [ ] Record accurate success/failure, original quota state and learning boundaries; restore normal test running state.
