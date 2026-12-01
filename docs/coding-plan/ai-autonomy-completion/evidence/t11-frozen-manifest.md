# AI 自主处理验收清单

清单以 160 个已固定的输入作为评分依据。每个条目保存用例哈希、预期处置、独立的输出或不变量、资源参考、运行层和重复次数。自动处理率以上述 57 个预标注用例为分母，零模型复用率以 8 个第二例为分母。85 个预标注的等待及停止用例纳入总量并要求正确处置。

| 分组 | 用例 | 受控执行次数 |
|---|---:|---:|
| 合并 | 30 | 32 |
| 格式 | 25 | 27 |
| 上游恢复 | 20 | 22 |
| 规则学习 | 20 | 22 |
| 并发与重启 | 15 | 17 |
| 注入与非法响应 | 10 | 12 |
| 发现与唤醒 | 20 | 22 |
| 维护与可观测性 | 20 | 22 |
| 总计 | 160 | 176 |

44 个场景分别关联正向及拦截断言。每条断言指定执行该行为的测试和独立可观察的结果。跨测试包的断言包含内容冲突转合并、目录依赖、共因诊断与集中的人工提醒。根据测试执行日志检查每项实际运行一次，代表用例分别保留三次运行。运行被筛掉、被跳过、重复计数或缺少包级完成记录时，审计失败。

```sh
go test -race ./internal/bridge/integration -run '^TestAutonomy(EvaluationManifest|DeterministicEvaluation|FrozenFixtureInventory)$' -count=1 -timeout=16m -json > deterministic.jsonl
go test -race ./internal/bridge/ai ./internal/bridge/sync ./internal/bridge/manager -run '^Test(Autonomy|TechnicalCauseDiagnosisSharedAcrossOneHundredTargets$|TechnicalCauseKeyRequiresSameVerifiedTechnicalScope$|AIFormatConflictReturnsToAutonomousSemanticPlanning$|AINamespaceParentDependencyKeepsOriginalFailureUntilParentReady$|AINotificationsGroupActionableWaitsAcrossSettingsChanges$)' -count=1 -timeout=5m -json > companion.jsonl
python3 scripts/ai-autonomy/check_deterministic.py --manifest internal/bridge/integration/testdata/ai-autonomy/manifest.json --go-log deterministic.jsonl --go-log companion.jsonl
```

清单要求 61 个 IPC、49 个实际模型及 12 个跨平台原生用例。受控用例中的资源参考摘要来自预先固定的测试数据。真实文件的资源内容、原预算扣账、飞书回读、IPC 运行和两个系统的原生证据各自计入相应运行层。获得这些证据后才计算正式端到端通过率。

macOS 启用竞态检测后，日志审计确认 176 次受控用例执行、176 个不同的场景测试路径全部通过。删除一个代表用例的第三次运行记录，或删除同句放行反例的记录，即使保留原先的包通过记录，审计也会失败。Windows amd64 的同一验收包已交叉编译。 [审计记录](t11-frozen-manifest.json)

候选 `b2d8a8c2467abbc0e85383711562c46bdf8b36fc` 的重跑覆盖 Integration、AI、Sync 和 Manager，启用竞态检测。完整日志再次证明 176 场和 176 项场景断言，审计没有缺失、重复或失败。原日志 SHA-256 为 `faa8e5dd89c4e3ee147821eb12cc99f0e394f67e0b19791d2a94460577f900b3`。真实服务层和 Windows 原生验收仍待完成。

候选 `2e16727cd9fa74a61acbdc66886c65ab958efde5` 在 macOS 上重新执行同一离线清单。独立日志审计证实全部 176 次执行和 176 项场景断言通过，覆盖 44 个场景。Integration、AI、Sync、Manager 四个包均有成功记录，审计无缺失、重复或失败。本轮显式关闭实际服务与原生运行层。清单日志 SHA-256 为 `1576bb2f0a0d2286406b38f4c6de3631b152219dc625db0b791da350b72b4875`，补充断言日志 SHA-256 为 `5242d13203109a7c67d644e33a448ba8ed46d2ecb14e2f7d76a2ea0bd379cb3d`。
