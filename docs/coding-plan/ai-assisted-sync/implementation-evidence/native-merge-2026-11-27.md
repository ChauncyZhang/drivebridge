# 真实 docx 自主合并与来源范围修复（2026-11-27）

本批承接“继续优化”，完成真实内容冲突验证及发现的问题修复。开发仍在基于本地 main 的 `codex/ai-autonomous-sync` 隔离工作树；正式 `/Applications/DriveBridge.app` 0.2.32 保留。独立测试配置安装 unsigned 0.2.42，Responses URL/model、local_file SK 存储及现有调用预算不变。此记录不替代原整体审计或发布关卡。

## 实际发现及修复

第一份唯一自有测试文档 `DriveBridge-AI-LocalTest-20261127-merge-07015414.md`：基线金额100，两端分别修改成120/110，并各自修改独立 note，保留最后一个段落。独立远端 actor 每次只执行一个 fresh-state block_replace，派发一次后回读，不重试未知写入。

0.2.41 能自动发现冲突并生成正确正文，但三次校验失败后停止。读取停止后的 AI repository 证实：

- `selected_local.sources` 同时包含 base 和 local，违反原有来源约束。
- 金额行 `range=[0,19)` 少了行尾换行，实际完整变更范围是 `[0,20)`。
- 重规划仅得到泛化错误，不能知道是正文还是决策记录有误。
- 本轮4次模型调用、82.948525秒模型活动、1个正文候选；不是调用预算或时限停止。AI 没有派发正文写入，云端仍为远端 actor 的 revision6。

修复提交 `763687186`、`6ab787fcf`：

1. 模型输入增加 `merge_changes`，由程序基于已经脱敏的 source 计算 hunk_id、UTF-8 byte range、base_range、conflicts_with，包含行尾换行。人工编辑草稿时采用 draft 来源；不暴露原始资源引用。
2. prompt 要求复制程序范围；selected_local 只能引用 local/draft，selected_remote 只能引用 remote；base 上下文放 evidence_refs，被舍弃的对端变化放 discarded；独立改动也必须有来源账本。
3. 程序返回精确字段错误：`decision_source_side_mismatch`、`invalid_decision_source_range`、`conflict_range_not_covered`、`independent_change_not_accounted`。保留来源、事实、内容和准入校验。
4. 对重叠且不等长的多行复合替换，无法证明内部独立内容边界时标记 `ambiguous_overlap` 并拒绝自动写入，反馈 `compound_conflict_requires_finer_evidence`；禁止整段舍弃可能包含独立新增的内容。此类复杂输入仍可能需要补充证据或人工处理。

## 原有冲突升级后恢复

完整 Responses 能力探测任务 `44e1242f-7cdb-43ef-9e25-288ca54b31dd` 在 worker 停止时通过，随后启动同一挂载，自动发现原有冲突。没有重新保存、手动 retry 或人工接受候选。

| 项目 | 实测结果 |
| --- | --- |
| 新自动任务 | `de3654a4-2d22-42aa-a1db-e9b283d80a76` completed |
| 候选重规划 | 0次 |
| 最终 F3 snapshot | `3b02b75b-ad81-4baa-a787-9c10232fd432` |
| 独立云端回读 | revision10，`Matches(expected)=true` |
| 金额与正文 | 120；LOCAL-ONLY、REMOTE-ONLY 和保留段落均存在 |
| 挂载结果 | synced；queued/inflight/conflicts均0 |

云端 Markdown 将普通连字符投影为 `\-`，使用 codec 独立语义匹配，不要求预期输入与投影字节完全相同。原始失败任务作为历史保留，不伪改为首次成功。新任务在同一诊断周期下沿用累计预算。

## 新中文及转义用例

第二份唯一新文档 `DriveBridge-AI-LocalTest-20261127-merge-05e466ae.md`，note 和保留段落带中文。两端同时修改金额并各自编辑 note，真实任务 `d24d526a-afd0-4613-afec-6c8402eec91e` 自动 completed，0次候选重规划；最终 snapshot 见归档 `utf8-success.json`。独立云端 revision10，`Matches(expected)=true`：金额120、`LOCAL\-ONLY 本地初始`、`REMOTE\-ONLY 远端初始`、`保留段落` 均保留。未人工提交合并正文。

本轮验证工具的普通 sync retry 仅用于建立基线和发起双端修改后的初始同步，各一次；AI 发现冲突后没有再保存、retry 或人工选择。不要把用例的初始化触发写成“从未调用 retry”。

## 调用预算实测

所有任务结束后，仅停止独立 GUI/AI runner 并以只读方式读取 AI repository，随后恢复 GUI；原生挂载 worker 未停止，未读取运行中 mount store。

| 诊断周期 | 调用次数 | 模型活动 | 正文候选数 |
| --- | --- | --- | --- |
| 旧失败时点（0.2.41） | 4 | 82.948525秒 | 1 |
| 同一周期恢复后累计 | 6 | 111.799143秒 | 2 |
| 本次恢复新增 | **2** | 28.850618秒 | 1 |
| 新中文用例 | **2** | 27.936500秒 | 1 |
| 合成能力探测（独立周期） | 2 | 8.985156秒 | 0 |

学习调用均0。旧周期累计6次，没有因升级、配置修订或新任务ID重置预算。预算维持每日100次、每周期8次、学习2次、上下文65536字节、队列20；固定时限和候选上限不变。这里是应用请求计数，不是费用或 token 金额承诺。

## 验证与独立审查

- 原生失败先复现，再写回归测试看到 RED，最后修复至 GREEN。原始失败与修复后云端证据分别保留。
- `go test ./internal/bridge/... ./cmd/feishu -count=1` 最终完整运行通过；相关 AI/manager race 通过。
- 一次独立审查发现3个 Important：复合替换可能丢失独立文本、非法 UTF-8/越界范围没有字段反馈、独立变化缺少逐项来源。均已 RED→GREEN 修复并通过最终完整测试；未进行重复审查。
- 文档引用不存在的第17节已纠正为实际4/11/14/16节。审查时待验证的 full/build/live 已继续执行，整体发布、其他格式与上游恢复仍在各自关卡内。
- 取消、较新保存/远端漂移和未知派发保护沿用已有 worker 测试，本批没有绕过或改动这些准入约束。

证据目录：[native-merge-2026-11-27](native-merge-2026-11-27/)。`SHA256SUMS` 覆盖归档内容。测试脚本最初的编译/单步计划限制错误发生在远端 actor 写入前，确认云端仍为基线后修正测试工具继续；不记为产品故障或成功派发。

最终安装目录为 `/Users/rrong/Applications/DriveBridge AI Test`，manifest version0.2.42。最终包由与修复提交相同源码内容的开发工作树构建，不作为干净签名发布产物；安装时只更新独立 payload，保留正式版0.2.32。最终设置及运行状态见 `final-runtime.json`。

## 本批边界

只验证独立飞书配置下的自有 docx；未修改旧目录的原始5份文档。普通 `.md` 文件真实冲突、图片/复杂表格、跨段移动、高频远端漂移及上游错误恢复仍需分别验证。未提升预算，也未把业务金额取舍学习为通用格式规则。复杂复合冲突的安全停写会增加少数需要补充证据的情况，不能据本轮结果宣称完全无需人工或已达到整体发布条件。
