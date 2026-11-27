# AI Local Key Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:executing-plans. Steps use checkbox syntax for tracking.

**Goal:** 按用户指定改为本地明文 SK，AI 不再依赖钥匙串授权。
**Architecture:** 配置目录内 immutable key file + local:UUID；manager 保存与迁移，runner 按配置读取，UI 显示实际存储位置类型。
**Tech Stack:** Go / JavaScript / macOS portable payload.
**Spec:** docs/superpowers/specs/2026-11-27-local-ai-key-design.md

## Global Constraints
正式版0.2.32保留；不输出真实SK；单独配置目录；用户已选择明文，不添加审批提示。

## Review Focus
- CAS冲突不能删除现用旧密钥。
- URL origin改变不能携带旧SK迁移。
- local引用不能跨配置读取或穿越目录。
- 默认持久保存、读取不能调用系统钥匙串。
- 迁移失败不能提前删除旧记录。

### Task 1: Local storage and settings integration
Files: platform/ai_secret_local.go; platform/ai_secret.go; config/ai_settings.go; manager/ai_settings.go, ai_runner.go; ui/assets/ai-view.js,index.html; corresponding *_test.go.
- [x] Add failing tests for restart/scope/path/delete and manager save/replace/conflict/public state.
- [x] Run tests RED.
- [x] Implement local API NewAISecretsWithLocalDir / SaveLocalAISecret / DeleteLocalAISecret, manager local directory and migrate_to_local, runner wiring, UI state.
- [x] Run package tests and race plus UI syntax; record outcome.
- [x] Commit implementation.

### Task 2: Install and validate
- [x] Fresh independent review of this increment, one fix pass if needed.
- [x] Build unsigned-test0.2.39; validate payload; stop only test worker/GUI/runner; install.
- [x] Migrate existing test SK via authenticated local API; confirm local provider and real capability probe, no secret output.
- [x] Update evidence and local app instructions; report remaining live-chain gaps.
