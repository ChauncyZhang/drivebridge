<!-- coding-plan: {"work_id":"ai-assisted-sync","stage":"design","review_status":"passed"} -->
# DriveBridge AI 自动修复、合并与规则学习方案 V2

日期：2026-11-26。基线：本地 main `5098fd2e96d70eca2d82bf6272992cd511222aee`。

本版按用户第二轮要求修订：尽可能减少人工交互；格式错误主动识别、修复、验证并自动沉淀规则；同步上游错误主动检查并尝试恢复；内容合并由 AI 自主决定。自动处理方向已由用户明确授权，不再以逐项人工确认作为正常路径。本轮仍只更新完整计划，未开始产品编码或真实接口联调。

V1 的“语义合并默认人工确认”和“禁止自动加规则”已被本版取代。旧稿与复核保留为 [design-v1.md](design-v1.md)、[design-review-v1.md](design-review-v1.md)，仅供历史追溯。

## 1. 产品目标和总流程

**规则处理 → AI 诊断 → 自主选择修复/合并/恢复策略 → 程序校验 → 自动执行 → 回读确认 → 学习并启用规则 → 后续规则优先。**

用户配置 URL、SK、模型及作用范围后开启“自动处理”，普通失败不弹确认框；界面主要展示已处理结果、仍在恢复的任务和可撤销记录。AI 在授权范围内可以改变内容表达、决定冲突取舍、选择恢复动作和提出规则。程序负责身份、对象定位、备份、动作执行及客观验证。

| 方案 | 取舍 | 决定 |
| --- | --- | --- |
| 仅诊断/生成草稿 | 交互多，失败仍由用户逐项处理 | 作为可选低权限模式 |
| 自主处理 + 验证 + 备份 + 学习 | 覆盖本次目标；需要规则版本、受限执行器和恢复闭环 | **默认模式** |
| 自由执行代码/任意 API、自行宣告成功 | 难以约束副作用，可能重复写入或污染规则 | 不采用；用结构化决策和受限动作实现自动化 |

成功目标：常见格式、文本冲突和可恢复上游故障从发现到恢复无需用户点击；同类格式修复第二次能命中已学习规则，减少模型调用；失败全过程可追溯和撤销。

非目标：通用聊天、二进制合并、AI 自动改产品源码或更新官方 CLI、申请新账号权限、切换账号规避限制、执行 AI 生成的 shell/JS/Go 脚本。

禁止结果：伪造事实值或基线、遗失任一原始版本、覆盖用户更新的人工草稿、丢失 opaque 资源、重复执行结果未知的请求、规则热更新改变进行中的验证语义、仅凭 AI 赞同或 HTTP 200 宣布同步完成。

## 2. 当前 main 的实现及必须改造的地方

| 实现事实 | 源码位置 | V2 接入或改造 |
| --- | --- | --- |
| 规范化、等价判定、Git 三方合并、细粒度兜底 | `sync/git_merge.go` | 规则失败后 AI 自主合并，正常规则成功不调用模型 |
| docx 逐步规划、派发前重查、回读、部分完成后重规划 | `sync/docx.go` | 复用执行链，AI 只提供目标和结构化决策 |
| `.md` 文件三方合并与内容备份 | `sync/file_markdown.go` | AI 文件目标走文件 hash 回读，不强制转换为飞书块 |
| 安全自动规划、上下文身份及富资源保护 | `markdown/merged_plan.go`、`readable_plan.go` | 仍是最低操作安全条件；新增 AI 意图来源，不绕过保护 |
| 人工解决通过 HumanResolution/ExplicitResolution 扩展意图能力 | `markdown/resolution.go`、`sync/docx.go` | AI 不冒充人工；新增独立 AI resolution 路径和审计标记 |
| Resolve 及 UI resolve 先保存草稿，再做部分版本检查 | `sync/resolve.go`、`ui/server.go` | 不直接包装旧入口；新增比较草稿 hash 的原子 AI admission |
| 每步效果验证及外部 XML 不变检查 | `markdown/verify.go` | 执行确认继续由程序负责，AI 可解释差异并重规划 |
| 诊断带节点位置，规则有 fingerprint | `markdown/diagnostics.go`、`conversion_rules.go` | 为格式修复、规则提取、任务失效提供依据 |
| **规则为进程级不可变启动快照，更换返回 ErrConversionRulesRestart** | `markdown/conversion_rules.go: ConfigureConversionRules` | **不能只保存新 JSON 就声称自动生效；必须做任务级版本化 codec** |
| 保存规则只写文件，不更新 active snapshot；有 revision 锁 | `markdown/conversion_rules_settings_file.go` | 复用原子发布原则，新增 learned registry，不覆盖人工规则文件 |
| 自定义规则仅 exact/literal/simple_html_break；结构规则固定 | `markdown/conversion_rules.go: compileConversionRules` | 不让模型伪造新 match 类型；新增有限 AST 转换 DSL，由程序解释 |
| 原因/阶段/结果独立记录、未知请求只读核验、账号冷却 | `online/*`、`sync/online_recovery.go`、`retry.go`、`onlinecooldown/*` | 加 AI 恢复策略，不能改写既有派发事实或忽略冷却 |
| cloud capability 绑定 CLI revision 和真实证据 | `cloud/client.go`、`sync/docx.go: bind` | AI 不能发明 API 路由/参数或把未验证能力变为可用 |
| manager/worker IPC 和停止挂载时的冲突访问 | `manager/conflicts.go` | 独立 runner 后台协调，写入仍经对应 worker/既有停止状态策略 |
| 配置无凭据、管理页 session/CSRF | `config/config.go`、`ui/session.go` | AI sidecar 设置、独立安全存储和受保护本机 API |

派发前重查仍不是远端原子 CAS。必须保留检查/写入竞态的真实限制，通过新鲜快照、备份、逐步回读和重规划处理，不能承诺 AI 能消除并发覆盖风险。

## 3. 一次配置，持续自动运行

```text
AI 自动处理                 [开启]
接口 URL                    [https://…/v1]
SK                          [输入密钥] 已保存 / 仅本次会话
模型                        [默认或服务模型 ID]
范围                        [所选账号盘]
处理模式                    [自动处理（默认） / 仅诊断 / 审阅后处理]
自动修复格式 / 合并 / 恢复    [开启]
自动学习并使用规则           [开启]
                            [测试连接并保存]
```

初次配置之前不外发正文；完成范围配置后，无需每个任务再次同意。使用公开配置项表达一次授权，不依赖 UI 是否打开。高级项可更改预算、冲突偏好和格式降级策略；默认值见下文，用户无需先填复杂策略。

### 3.1 URL、SK、模型

- 接受基础 URL 或完整 `/responses` 端点，规范化后显示实际地址，只追加一次路径；不猜测多个端点并向它们依次发 SK。模型 ID 必需，可提供产品默认值/可选列表，兼容服务允许手填；`GET /models` 不是 Responses 可用的证明。
- 远端 HTTPS、本机显式 loopback 可 HTTP；禁止 URL 中嵌入密钥、userinfo、fragment，拒绝重定向、元数据服务地址和文档/模型输出指定的新目标。企业内网 HTTPS 可显式配置；保持 TLS 校验。
- 后端构造 Bearer 头。SK 保存 macOS Keychain / Windows Credential Manager，绑定 OS 用户、产品配置、服务来源和 credential revision；失败时明确使用会话密钥，不静默落明文。GET 只返回 has_key。改来源不自动携带旧 SK。
- `ai-settings.json` 为独立无密钥 sidecar：版本、endpoint、model、secret_ref、范围、mode、policy revision、预算、config revision；不更改旧核心配置 schema。

### 3.2 能力探测和 Responses 协议

测试用虚构数据分层检查：本地配置 → 传输/认证 → Responses envelope → strict JSON schema → 微型合并及恢复决策样例。能力为 `unavailable / diagnose_only / autonomous_ready`；自动模式要求最后一级。24 小时后或 endpoint/model/key/schema 变化时重新探测，先用合成内容，不拿真实正文试兼容。

请求使用 `POST /responses`、配置 model、`store:false`、`stream:false`、受限 max_output_tokens、固定版本 instructions、独立 input 及 `text.format` 的 strict JSON schema。schema 是实际对象、固定字段、禁止附加属性；不使用 Chat Completions 的 response_format，不暗中改协议。

完整解析 envelope，要求 completed 且无 error/refusal/incomplete，遍历 assistant message 的 output_text，不把 reasoning 当正文，不假定 raw JSON 顶层有 SDK 便捷 output_text。非法 JSON、代码围栏、空/截断结果或未知调用不可执行。仅支持 SSE 或不支持 strict schema 的兼容服务显示能力不足，可保留诊断，不自动生成可执行动作。

本期选择 **结构化决策 + 本机动作执行器**：模型没有原始飞书工具或任意网络权限。自动化无需开放任意工具；若后续换成 Responses function calling，仍只能暴露同一白名单执行器，权限不扩大。协议依据：[Responses create](https://developers.openai.com/api/reference/resources/responses/methods/create)、[Structured Outputs](https://developers.openai.com/api/docs/guides/structured-outputs?api-mode=responses)、[Function calling](https://developers.openai.com/api/docs/guides/function-calling)。

## 4. AI 自主合并的决策标准

### 4.1 默认自动决策

1. base/local/remote 三方差异先由程序生成；AI 只处理规则未能合并的范围，并考虑标题、段落关系和有证据的编辑意图。无冲突变化直接保留，不能为了处理一处冲突重写全文。
2. 两侧信息互补时融合；同义重复时去重；段落移动后继续保留两侧有效编辑。输出精确 patch 及逐项 decision ledger，自动通过验证后执行，无常规人工确认。
3. 同字段有不可兼容值时 AI 根据明确上下文和来源选择一个原始值。无充分区分依据时按默认策略 **优先保留本地未同步的明确编辑**，其余远端无冲突变更继续保留；记录被舍弃值、来源和原因。此偏好是本方案的默认设计决定，可配置，不是客观正确性保证。
4. 金额/日期/数量允许自主选取已存在的候选值，不插值、不计算不存在的折中数、不从模型知识补事实。例：base=100、本地=120、远端=110，缺少其它依据时选 120，同时在恢复记录保留 110；不选 115。
5. 删除与修改默认“保留被编辑内容”；双方明确删除才跟随删除。文档内普通文本删改可自主决定；云端整文件/目录删除、重建和认领不从语义相似度推导权限，沿用既有精确身份和恢复契约。
6. 缺 base 时先自动查既有 snapshot/history；仍找不到可做明确标注的两侧整合，自动策略取保留信息的结果。无法定位资源或完整覆盖冲突时停止该对象自动写入，保留双方副本并聚合通知，不伪造三方历史。
7. 人工草稿是额外意图来源，已有明确人工编辑在冲突范围内优先；只在捕获的同一 draft hash 上应用。用户继续编辑即旧计划失效，不覆盖新草稿。

### 4.2 语义自动化如何验收

语义选择不能用格式相等证明“正确”。验证目标是：所有输入变化都有去向；事实值有可核对来源；未涉及区域不变；资源不丢；决策受已启用 policy 约束；云端最终状态与所选目标相符。

每个变更 hunk 必须标为 `preserved / combined / selected_local / selected_remote / deduplicated / deleted_by_policy`，带 source refs。保留项精确匹配，明确舍弃项在决策账本/备份中可恢复；组合项展示来源文本及新表达，机器只能检查覆盖和受保护事实，模型复核属于质量检查，不能伪装成形式化语义证明。原文未出现的新数字/链接/代码/专名变更默认拒绝并自动再生成；低自评置信度本身不弹窗，使用保守策略或在预算内补证据。

将用户明确启用自动模式视为操作授权。新增 `ResolutionOrigin=rules | ai | human`、`policy_revision`、`decision_hash`，**AI 不设置 HumanResolution=true 或 ExplicitResolution=true**。AI 专用规划允许已授权的普通文本取舍，仍不能发明 block ID、删除富资源或绕过未知派发保护。

## 5. 格式自动修复及“成功”的定义

闭环：定位失败节点 → 读取目标能力和已有规则 → AI 生成最小变换 → 程序重建完整文档 → 检查内容/结构不变量 → dry-run 安全计划 → 自动备份并提交 → 每步回读及最终确认 → 进入规则学习。

### 5.1 格式成功的分层定义

| 层级 | 成功条件 | 还不能说明什么 |
| --- | --- | --- |
| F0 候选有效 | UTF-8/长度/patch 定位/源 hash/AST 均有效，范围覆盖完整 | 可解析不代表内容保留 |
| F1 内容保留 | 精确文本、数字单位、代码、链接目标、表格 cell 值及顺序、列表/标题关系按格式 policy 保留 | 模型“意思一样”不是校验 |
| F2 格式可写 | codec/结构投影往返成立；所有资源保持；完整 dry-run 可收敛，动作 capability 已验证 | 还未写到飞书 |
| F3 远端确认 | 实际每步效果和上下文通过 VerifyOperation，最终目标及资源核验通过 | 本例成功不证明任意泛化规则都正确 |
| F4 规则可复用 | 从已确认实例生成有边界规则，编译/反例/幂等/回放验证通过并发布 | 只在规则条件内自动使用，不能全局任意替换 |

默认格式 policy 允许自动选择目标系统能表达的最小变化，如等价换行写法、普通 HTML 包装到原生段落、列表/表格合法表示、保留文本和代码的样式降级。展示为事后处理说明，不要求用户点击。**不允许删除正文、链接目标、图片/附件、表格单元格值，或把未理解的结构当空文本。** 降级样式与语义丢失分开；后者校验失败时自动再修正或停止，不当成成功。

表格转列表等可能改变信息关系的变换，只有 DSL 可表达且所有行列标签、顺序、值及关联关系有确定性保留校验时自动进行；否则保留原表示/资源，改其它支持区域，无法完成则通知处理失败。不能为了“成功率”清空复杂块。

格式修复阶段不允许选择冲突业务值；如同时存在语义冲突，先单独完成第 4 节决策，再将选定目标交格式修复。基线、被舍弃冲突、格式变换各有独立来源记录。

普通 `.md` 文件只做有意的文本修复和文件内容回读，不能强行要求 online XML encode。映射 docx 则需要块级安全计划、每步回读及最终意图/资源核验。局部 patch 之外的完整文档由程序保留，不能静默截断输入后输出“完整合并”。

## 6. 修复成功后自动加规则，后续无需 AI

### 6.1 学习三种不同知识

| 类型 | 可自动记住什么 | 不记住什么 |
| --- | --- | --- |
| 格式规则 | AST 形状、上下文约束、确定性转换、内容不变量 | 客户正文、具体金额替换、任意正则/脚本 |
| 恢复策略 | 服务/CLI 版本、错误码+阶段、已有动作组合、前后条件和冷却 | 猜测的 API 参数/路由、重放未知请求、绕过认证 |
| 合并偏好 | 已启用的配置级 policy、用户明确调整的取舍偏好 | 从一次“120 胜过 110”推导所有文档采用 120 |

格式规则保存到独立 `ai-learned-rules` registry，在规则界面与内置/人工规则共同展示，标明来源。内置/人工规则优先；自动规则仅补空缺，不自动覆盖现有匹配或修改用户规则文件。规则默认作用于当前产品配置、账号盘及文档类型；涉及业务内容或特殊结构时先限制到文档和 AST 形状，禁止未经证据扩大到其它配置/账号。

### 6.2 状态与晋升

`observed_success → proposed → validated → active_narrow → active_generalized`；异常进入 `quarantined / retired`。

- **只有 F3 远端已确认成功后**才触发自动提取。AI 建议“已修好”、本地 encode 通过、2xx 或未知写入都不能作为学习成功证据。
- 提取 `matcher + preconditions + transform + invariants + scope + negative_contexts + priority + origin evidence`；规则模型输入只包含必要的脱敏结构，真实例子存本机受保护证据库。
- 系统编译和验证后，自动发布为 active_narrow，无需人工审批。首次修复完成即启动这一步，下一匹配文件可直接用规则；若提取尚未完成，原文件仍已同步成功，后续临时继续走 AI。
- 泛化是单独自动流程：至少 5 个不同输入样例（结构变体和不同文本），包含受控 fixture；至少 2 次不同真实输入的窄范围应用并远端确认，必要负例通过，才扩大 AST 参数化匹配。没有这些证据时保持窄规则，不要求用户手动审核，也不假装已经泛化。
- 不能表达成受支持 DSL 的修复只保留实例结果和失败知识，后续仍让 AI 处理；不能把“所有修复都必须能形成通用规则”作为不真实承诺。

### 6.3 规则 DSL 和验证

规则数据包含：rule_id/version、kind、scope、supported CLI/projection/codec versions、AST matcher、上下文前置条件、有限 transform、invariants、负例边界、依赖、优先级、示例引用、artifact hash、状态及成功/失败计数。

允许的初版变换为程序实现的有限操作，例如 `normalize_break`、`unwrap_supported_inline_preserve_text`、`html_paragraph_to_native`、`normalize_list_structure`、`escape_literal_text`、`preserve_table_cell_break`。具体节点参数化，不把业务文本作为替换模板；未知结构操作须扩展产品代码并测试，不能由 AI 发明新 opcode 自动执行。禁止任意 executable、全文件替换、自动改正文数字的 literal 规则和会匹配代码/URL/转义文本的宽规则。

晋升前必须：schema/编译通过、原修复输入能重现结果、内容/资源不变量成立、`T(T(x))=T(x)`、不与现有规则冲突或形成循环、上下文/嵌套/代码/URL/转义/表格负例不误伤、已有脱敏转换回归集无退化、完整规划可收敛。AI 自己生成的测试不能作为唯一依据，强制加入程序维护的负例和变体生成器。

例：某普通单元格内 HTML 换行造成转换失败，AI 修正并完成回读后，提取“table cell + 普通文本 + 无合并单元格/代码/链接”的窄变换，保留分行关系；下一相同结构命中规则，不再问模型。不能直接生成全文件 `<br> → 空字符串`，也不能把换成 `; ` 宣称换行关系等价。

### 6.4 无需重启的规则生效与任务固定版本

**必须先改造当前进程级全局规则依赖，再交付自动学习。** 新增不可变 `RuleBundle` 和绑定 bundle 的 `Codec/Planner`，版本键包含内置+人工基线 fingerprint、learned revision、DSL/codec/projection versions。

所有影响语义的 Normalize、Encode、Decode、Merge、Plan、ProjectOperationHash、Verify、MatchesEncodedIntent 必须显式使用同一 job 的 codec/bundle；旧函数可保留默认 wrapper 供非 AI 旧路径使用，但同一任务不允许混用 wrapper 和新对象。不能临时 swap activeConversionRules 再改回，也不能用进程 mutex 把全局切换伪装成任务隔离。

新 generation 捕获时固定 bundle artifact；snapshot、operation journal、验证记录保存对应版本。规则发布只更新 registry 的 active 指针，新任务使用新 bundle；旧任务、已派发未确认操作及其 before/after 回读继续使用固定旧 bundle，直到结束。单纯 learned revision 改变不使进行中任务失效；基于更新规则重规划需创建明确新计划，不能静默改变旧证据。

规则发布后，协调器自动扫描相同错误的未派发失败项：仅在证明不存在 in-flight/unknown 操作且输入仍有效时，保留旧失败记录，建立绑定新 bundle 的新计划继续处理。需要新投影时从原始 XML/原字节创建带来源关系的新快照，保留原本独立的本地/远端基线，不原地重写旧快照；未能证明新投影和身份对应关系就保留旧任务。已派发未知项必须先按旧 bundle 确认，不能借“换规则重试”重放。

升级迁移先固化当时内置/人工规则为 legacy artifact，旧记录绑定该 artifact；旧 projection 不随新规则重编码。规则文件版本或必要 artifact 无法恢复时保留旧记录并停止相关操作，不能拿当前规则猜历史含义。artifact 在所有任务/快照/操作引用释放前不得 GC。

规则发布原子比较 registry revision，冲突重读合并，只追加无冲突规则；可恢复地记录 rule ID/状态，不能靠文件写入成功推断所有 worker 已生效。worker 经 IPC 接收 artifact hash 并确认可加载；离线 worker 在下一任务准入时加载，缺 artifact 则不执行。界面展示 published/available/loaded，**不重启挂载或中断编辑器**。

### 6.5 规则失败的自动隔离与回退

命中前重查 matcher/前置条件，不满足就 miss。前置条件不满足、断网、授权失败均不算规则缺陷。编译/不变量/dry-run 失败立即隔离该 rule version；其它同 bundle 新准入停止，回退到最近验证基线重新修复。远端效果未知时先只读核验，不因规则隔离而重放或回滚未知请求。

隔离停止该版本未来准入及后续 mutation，尚未派发的旧计划停止并迁移到有效基线；已经派发的操作只按原 artifact 核验，不继续下一步 mutation，待当前结果明确后再补偿或重规划。已确认的错误结果若需纠正，先确认精确对象和新鲜版本，生成新的补偿 generation，经三方规划执行；不能整篇恢复旧备份覆盖后续编辑。用户点击撤销也走相同补偿流程。新的修正规则必须新版本并重走验证，不能原地篡改旧 artifact。

## 7. 上游错误：检查原因，然后主动尝试恢复

将错误事实、AI 假设、选择的动作、每次执行结果分开记录。模型每轮输出下一步结构化决策，执行器校验动作能力和前置条件后执行，将新证据返回下一轮；不是只输出排障文字。

| 错误/状态 | 自动检查 | 允许自动尝试 | 何时等待或通知 |
| --- | --- | --- | --- |
| DNS/连接/超时/5xx | 连接状态、阶段、是否有已派发 mutation | 受限重查、既有指数退避、刷新原服务观察 | 服务未恢复则后台等待，不每次弹窗 |
| 429/额度 | 原始 Retry-After、账号冷却、配额事实 | 按真实等待时间恢复，不绕过桶限制；可降 AI 自身并发 | 超额度保持等待，不能切账号规避 |
| 登录过期/凭据不可读 | 原账号、官方无交互 refresh/核验能力、本机锁定态 | 仅调用已有官方无交互刷新能力、重查；无能力则等解锁 | 确需用户登录或授予权限时合并为一次待处理提醒 |
| 权限/scope 不足 | 精确读/写/父目录权限、绑定身份 | 重核验已有权限、重新获取缓存的 capability 状态 | 不能自动申请新权限；证据不足不反复登录 |
| 版本过期/remote drift | 真实 metadata/body、generation 和远端 revision | 刷新、重新三方合并、重新规划 | 高变动率有界冷却，避免不停覆盖 |
| 参数/内容被上游拒绝 | 已核实拒绝、出错字段、已验证能力集合 | 修复目标格式/受支持参数组合、拆成既有合法步骤后新计划 | 不按错误文字猜未知 API 字段/路由 |
| 协议/非法响应 | 有界读取、安全 schema、原始类型摘要 | 只读重查、重新探测已配置同一端点 | 持续不兼容无法靠客户端臆造协议修好 |
| 返回成功但回读不同 | 完整 before/after、ID、上下文、验证失败项 | 再读、区分已确认效果与并发变化、从最后确认快照重规划 | 不把语义相似当作成功 |
| 请求已派发结果未知 | 已保存 dispatch、操作效果、可见性 | 只读核验、观察等待；确认后继续未执行步骤 | 未确认不能重发同一 mutation，AI 不得改成 queued |
| 多步仅部分完成 | 每步 receipt、最后确认快照、剩余目标 | 重新规划剩余操作、必要时新 generation 补偿 | 不重放已完成步骤，不整篇回滚 |
| 创建未知/多个候选 | 原创建观察器、稳定身份、父目录与内容证据 | 已有只读观察，满足原恢复证明后继续 | 不用相似度认领或重复创建 |
| 父目录依赖/陈旧目录 | 完整性、分页、scope、依赖任务 | scoped refresh、等待父任务、重排同依赖队列 | 不把缺页当删除，不伪造目录内容 |
| 本机空间/I/O/状态损坏 | 私有状态、剩余空间、受保护引用 | 已有安全缓存维护、只读完整性检查、重建可丢弃索引 | 不删除未同步原件/备份，不任意修数据库 |
| AI 服务故障 | 模型能力、预算、传输状态 | 有界重试/重新探测；原同步不受影响 | 不递归调用另一个 AI 诊断自身 |

普通首次瞬时故障直接走现有恢复，不收费问模型；冲突/转换/未知结果/未知协议在持久落盘后启动 AI；已知持续故障达到 3 次且 5 分钟、或原因变化时启动恢复规划。模型不会阻塞原本可安全进行的恢复。

恢复动作必须来自版本化 `RecoveryActionDescriptor`：名称、版本、read-only/mutation 类别、输入 schema、身份/版本/dispatch 前置条件、真实 capability、冷却、预算、效果验证、幂等/补偿策略。初版包括 `refresh_metadata`、`refresh_document`、`refresh_directory_scope`、`observe_pending_operation`、`replan_latest`、`retry_not_dispatched`、`resume_dependency`、`refresh_auth_if_supported`、`rebuild_disposable_cache_index`。缺实现或真实 capability 的动作不出现在可选列表。

`retry_not_dispatched` 要求传输/日志可靠证明从未派发，或既有协议明确验证该业务拒绝未产生效果；“超时”“看不到效果”不满足。后续修改内容作为新计划也不能被用来绕过前一未知 mutation 的核验。

一旦成功恢复，将已经验证的错误组合→动作序列保存为窄范围 recovery recipe，后续先由规则引擎执行，同样遵守 descriptor 前置条件；不能根据一次未知错误让 AI 改 `online.Cause` 的全局事实分类。

## 8. 介入场景全表

以下 S01–S36 沿用 V1 编号，但最终动作改为自动主导；新增学习/恢复场景 S37–S44。

| ID | 触发 | 自动行为及成功条件 |
| --- | --- | --- |
| S01 | Git 和细粒度都失败 | AI 合并，来源账本+安全规划通过即自动提交 |
| S02 | 同句不同措辞 | 保留双方有效信息，局部重写，校验事实来源 |
| S03 | 金额/日期/数量冲突 | AI 选择现有值；证据不足按本地编辑偏好，无逐项确认 |
| S04 | 两侧重复新增 | 自主去重/合并，记录被合并来源，原件保留 |
| S05 | 删除与修改 | 默认保留修改内容，AI 可依明确上下文应用既有删除策略 |
| S06 | 段落移动/重复锚点 | 内容关系自动规划；block 身份不唯一仍不能写错对象 |
| S07 | 缺 base/快照损坏 | 先找历史；可完整对照时两侧整合，否则保留副本通知 |
| S08 | 已有人工草稿 | 作为优先意图输入；原子 draft hash 防覆盖新草稿 |
| S09 | 普通 `.md` 文件冲突 | 自主文本合并，按文件内容 hash 回读 |
| S10 | 合并成功但格式不支持 | 定位节点、自动转换、F0–F3 后学习 |
| S11 | 换行/空格/简单 HTML | 最小格式修复；规则有则直接处理 |
| S12 | 列表/缩进/表格内换行 | 自动选兼容表示，保留层级与内容关系 |
| S13 | 表格行列/合并单元格 | 在已支持且可验证关系下修复，不能清空未知单元格 |
| S14 | 图片/附件/复杂富块 | 保留资源改周边；不能理解的资源不删除 |
| S15 | 相对链接/本地别名 | 已知映射自动解析，未知目标保留为可表达引用，不猜 token |
| S16 | 往返不一致 | 把精确差异给 AI 自动修正，预算内验证重试 |
| S17 | Git/规则 JSON 失效 | 规则包回退最近有效版本；运行时损坏使用既有修复能力，不能伪报合并 |
| S18 | 瞬时网络/限流 | 先原恢复；持续异常才 AI 选择恢复动作 |
| S19 | 未知/跨阶段错误 | 读事实→选择动作→执行→再观测，自动有界闭环 |
| S20 | 授权/权限 | 自动检查已有刷新能力，必要登录/新增权限聚合提醒 |
| S21 | 身份变化/凭据锁定 | 等原绑定核验/解锁；不换账号执行 |
| S22 | 已发出但未知 | 自动只读观察，确认后继续，不重复派发 |
| S23 | 成功返回但回读不符 | 自动补观察/解释/合法重规划，验证器决定确认 |
| S24 | 部分写入 | 最后确认快照上继续剩余计划 |
| S25 | 创建未知/多候选 | 精确观察；不按名称/相似正文认领或重建 |
| S26 | 疑似删/移/改名 | 稳定身份及完整目录核验；仅已有政策明确授权的精确操作可自动继续 |
| S27 | 父目录依赖/清单陈旧 | 自动 scoped refresh、等待和恢复依赖任务 |
| S28 | 输入版本变化 | 取消旧计划，自动用最新输入重新分析 |
| S29 | 本机空间/I/O/损坏 | 既有安全维护/可丢弃索引重建；保护未同步原件 |
| S30 | AI 故障 | 本地规则继续，有界重试后汇总状态 |
| S31 | 非法/拒绝/截断输出 | 不执行半成品，预算内重新生成或停止 |
| S32 | 正文提示注入 | 固定权限及 schema，正文不能改变动作白名单/端点/密钥 |
| S33 | 文档超限 | 完整局部窗口处理；范围不足自动停止，不能隐式截断 |
| S34 | 多文件共同错误 | 合并诊断/冷却，独立版本执行，不跨账号正文混用 |
| S35 | 停止挂载/重启/UI 关闭 | runner 持续；停止挂载可只读分析，不自动启动/归档恢复挂载 |
| S36 | 用户主动解释/重试/撤销 | 可选入口；正常闭环无需点击 |
| S37 | 首次格式修复已确认 | 自动提取、编译、验证并启用窄规则 |
| S38 | 下一次同类格式错误 | learned 规则直接处理，模型调用数为零 |
| S39 | 规则过宽/冲突/循环 | 自动拒绝晋升或隔离版本，回退已有规则+AI |
| S40 | 发布规则时旧任务正在派发/回读 | 旧任务固定旧 artifact，新任务用新包，不能混用 |
| S41 | 错误恢复已证实有效 | 自动学习有版本/前后条件的恢复 recipe |
| S42 | 规则造成已确认退化 | 隔离未来使用；新鲜三方补偿修复，不覆盖后续编辑 |
| S43 | 学习规则并发写/worker 离线 | revision 比较发布、去重、worker 确认加载和重启恢复 |
| S44 | 自动决策已完成后用户撤销 | 精确版本下创建补偿 generation，保留后续更新 |

## 9. 后台工作流与一致性

```mermaid
flowchart TD
    A[本地保存与现有规则] -->|可处理| B[既有同步及回读]
    A -->|失败落盘| C[捕获证据与自动处理策略]
    C --> D[AI 诊断并自主选方案]
    D --> E[合并或格式 patch 或恢复动作]
    E --> F[程序校验和备份]
    F -->|需修正| D
    F -->|版本有效且动作允许| G[自动受限提交和执行]
    G --> H[真实回读及效果验证]
    H -->|结果未知| I[只读观察]
    I --> H
    H -->|可重新规划| D
    H -->|确认完成| J[记录处理结果]
    J --> K[提取并验证规则或恢复策略]
    K -->|通过| L[原子发布新规则包]
    L --> A
    F -->|预算用尽或无法执行| M[保留副本并汇总待处理]
```

任务阶段为 diagnose、merge、convert、recover、verify、learn_rule。状态独立记录：`queued → diagnosing → planning → validating → executing → verifying → completed`，旁路为 `waiting_evidence / waiting_service / replanning / stopped / stale / canceled`。内容 admission 后只是“已提交待同步”，completed 需原同步器最终确认；规则学习单独 `learning → active / rejected`，不拖住已经完成的同步。

每轮输入包含上轮真实结果；没有新证据、重复 action+fingerprint、已验证无效方案时不得再执行。恢复完成后才触发学习，格式与恢复学习分开预算，防止处理循环变成规则学习循环。

指纹至少绑定 config/OS user、profile/mount/entry、已验证 identity、generation、job/conflict、baseLocal/baseRemote/local/remote/draft hashes、远端 revision、projection version、**固定 bundle artifact**、dispatch/诊断 cycle、AI endpoint/model/key/config/policy/prompt/schema revision、coverage。真实 token/路径不发模型，外发用匿名 source refs。指纹由程序计算。

AI 捕获期间短暂取锁，随后释放 entry/store/账号凭据锁才发模型请求。本地保存/fsync/挂载回调不等 AI。返回、admission、派发各阶段重查对应证据；本地/远端/草稿/身份/自动模式变化使旧计划失效并重新捕获。发布新 learned bundle 不修改已固定任务。

AI runner 按产品配置单实例后台运行，manager 通过认证 IPC 访问，worker 提交失败事件，定期扫描补漏。UI 关闭不停止任务；runner 崩溃不影响本地保存或其它文件同步。主动停止/归档挂载撤销新 mutation 的自动资格，不因 AI 自行重开挂载。

### 9.1 自动 admission 的原子契约

AI apply 必须新增专用 worker/store 入口；在同一原子事务比较 generation、draft hash、冲突/审阅记录版本、in-flight 状态、policy/config 授权，再创建新 generation、记录 decision origin 和幂等 receipt。不得先 SaveDraft 再报版本错误。云端重查在事务外，提交前再比较绑定证据；不持事务等模型或网络。

`request_id → candidate_hash + policy_revision → generation/job` 与实际代次同事务落盘；重复请求返回同结果，ID 绑定不同内容返回 409。AI repository 的 applied/completed 是派生投影，崩溃后用 receipt 和原 job 状态补记，不靠两份数据库同时提交。自动模式无需 approval_id；可选审阅模式才需要候选批准 hash。

policy/settings 与 worker store 分离，因此需要明确授权更新屏障：worker 持久化已接受的 policy revision，自动 admission 及每次后续 mutation 在同一 worker 准入序列内检查该 revision/撤销状态。设置变更由 manager 广播、worker 确认写入，界面收到相关 worker 确认后才显示“已停用/已生效”；未确认的 worker 标 pending，下一次自动写入必须先与配置协调器核对，不能沿用无限期缓存授权。只读观察不受 mutation 撤销阻碍。不能声称单独改 sidecar 文件就能与另一数据库的事务原子比较。

先保留 base/local/remote/draft、原 XML/资源引用和选定目标，才能创建自动修复代次。修改后的本地可见内容按现有 publisher generation guard 发布，新保存出现时不能把旧 AI 正文覆盖回编辑器。

### 9.2 自动恢复与撤销

备份是可恢复证据，不是可以随时覆盖云端的授权。用户撤销或程序检测到已确认错误，均以当前最新内容与当时 AI 目标做三方补偿；无其它变更时可恢复旧目标，有后续更新时保留后续修改再补偿。未知派发先核验，资源身份不明确则保留副本停止补偿，不能盲目回滚。

## 10. 模块、协议与本机接口

| 边界 | 责任方 | 负责 | 不负责/失败归属 |
| --- | --- | --- | --- |
| B01 | `ai/client` | Responses/probe/envelope、取消、安全错误 | 无 cloud Source；AI 网络错误不改变飞书状态 |
| B02 | `ai/orchestrator` | 诊断规划闭环、上下文、预算、状态机 | 不持同步锁等模型，不任意执行代码 |
| B03 | `ai/validator` | patch/source 覆盖、事实保护、策略检查、结构验证 | 不把模型自评当证明 |
| B04 | `markdown/codec` + planner | 固定 RuleBundle 的全部转换/计划/验证 | 不依赖 AI 网络、不临时切全局规则 |
| B05 | rules registry/learner | 成功证据、DSL、晋升、版本发布、隔离/引用保护 | 不覆盖人工规则、不存正文业务值替换 |
| B06 | recovery executor | 已实现 descriptor、准入、动作 receipt、效果核验 | 不发未知 mutation 或臆造 API |
| B07 | worker/sync/store | 身份/版本、原子 admission、备份、派发/回读、补偿 | AI 决策不等于云端成功 |
| B08 | UI/secret store | 一次配置、结果和撤销、安全密钥 | 无常规逐项弹窗、不回显 SK、不渲染模型 HTML |

建议新增 `internal/bridge/ai/` 的 client、capabilities、context、schema、orchestrator、validator、recovery、learner、repository；共享 DTO 在 `model/ai.go`，新增规则 bundle/codec 接口和 worker admission。现有 `online` 事实分类保持独立，恢复 recipe 是叠加策略。

### 10.1 模型输入/输出

输入：task kind、失败阶段/原因、原始 dispatch 事实、安全诊断、局部三方及草稿、source refs/coverage/protected ranges、固定 policy、允许格式 DSL、**当前实际可用** action descriptors、每轮执行结果。不给飞书/SK/session 凭据、完整路径或签名资源 URL。

严格输出采用固定字段，所有对象禁止 additional properties，可缺内容用 null/空数组：

```text
schema_version, task_kind
assessment: repairable | needs_observation | wait_external | unsupported
summary, evidence_refs, missing_evidence
patches: [{source_ref,start_byte,end_byte,expected_sha256,replacement,transform_id}]
decisions: [{hunk_id,choice,source_refs,discarded_refs,reason}]
recovery_actions: [{descriptor_id,descriptor_version,typed_arguments,expected_effect}]
rule_proposal: nullable typed AST rule or recovery recipe
stop_reason: nullable enum
```

task kind 限定可出现的非空字段：diagnose/verify 不带可执行 patch；learn_rule 不带云端动作；recover 只能使用当前 descriptors。模型输出的 hash、scope、能力、来源引用均由程序核验，不当作自证。

byte offset 指不可变原始 UTF-8 source_ref 字节，不能是 JSON 转义长度，必须 rune 边界；patch 不能重叠/越界，源 hash 精确匹配。目标基底为 local、捕获的规则合并结果或当前被选定草稿；不能直接写 remote 引用。完整文档由程序重建，超窗口禁止全文替换。

### 10.2 本机 API 草案

长请求返回 202/任务 ID，避免把模型等待挂在现有 UI 30 秒超时上。全部沿用 session/Origin/CSRF、严格 decode、大小限制和作用域校验。

| 路由 | 用途 |
| --- | --- |
| GET/PUT `/api/ai/settings` | 非敏感设置、自动 policy、范围、预算、SK 更新动作；revision 比较更新 |
| POST `/api/ai/probes`、GET `/api/ai/probes/{id}` | 合成数据测试及分层结果 |
| POST `/api/ai/tasks`、GET `/api/ai/tasks/{id}` | 自动/手动任务、决策和真实验证报告；不接受任意路径执行 |
| POST `/api/ai/tasks/{id}/cancel` | 停止后续 AI 行为，不假装撤销已派发 cloud 操作 |
| POST `/api/ai/tasks/{id}/undo` | 创建新鲜版本下的补偿任务，非整篇覆盖 |
| POST `/api/ai/tasks/{id}/apply` | 仅可选审阅模式的用户入口；正常自动模式由内部认证 IPC 提交 |
| GET `/api/ai/rules`、GET `/api/ai/rules/{id}` | 已学习规则、作用域、证据摘要、版本、生效状态 |
| POST `/api/ai/rules/{id}/disable` | 可选关闭该版本；系统也可自动隔离，不篡改历史包 |

internal `ApplyAIPlan` / `ExecuteRecoveryAction` / `PublishLearnedBundle` 必须分别验证自动 policy、action capability、registry revision，不能把浏览器传来的“已批准/已验证”布尔值当授权证明。

## 11. 预算、通知、隐私与失败退路

初始建议每配置 1 个模型请求并发、20 个排队任务；单调用 90 秒、单故障周期最多 8 次模型派发（含传输重试）、5 分钟模型活动总预算。每周期最多 3 个不同修复/恢复方案，每个按 descriptor 最多一次 mutation；只读观察上限和间隔按既有恢复策略。服务等待不占活跃 worker，不把 Retry-After 截短为 5 分钟。

学习另外最多 2 次模型派发，计入每日同一硬上限；默认每天每配置 100 次派发，可配置。计数持久化，自动重启/新 task ID 不能重置相同指纹+diagnostic cycle 的预算。同一对象 24 小时最多开启 3 个自动修复周期；新用户保存/真实远端新版本或用户主动恢复可开启新周期，模型重复提议不能制造新周期。

429/5xx/传输重试最多一次且计预算；401/403/拒绝/schema 不支持不重复。HTTP 超时可能已计费；unknown usage 不记为零，无可靠价格只展示 token/request 用量。

上下文初始 64 KiB、最多 8 个完整冲突窗口、外扩 2 个 AST 块；结合可用 tokenizer 保守预检。覆盖不足/跨窗口依赖无法保留时停止候选，不悄悄截断。模型能自述“完成”不改变 coverage。

正常修复仅更新活动列表/每日摘要，不逐项系统通知。需要重新登录/新权限、资源身份不明、不可修复结构或预算耗尽时，同账号/同原因合并一次通知；后续状态更新不反复弹窗。停止的对象不影响其它文件；用户可按需解释、重试或撤销。

默认最小化外发，不上传二进制、密钥、账号/机器路径。真实业务文本仍可能敏感，用户通过范围选择控制。`store:false` 不等于零留存，也不能保证第三方执行其含义；服务政策分别看待，参考 [Data controls](https://developers.openai.com/api/docs/guides/your-data)。

AI repository、备份、规则 artifacts 都置于配置作用域私有目录、原子写/校验和/有界容量。真实修复实例不写入通用规则文件；活动任务、未确认操作、可撤销版本及其 bundle 受引用保护。终结任务默认 7 天保留，已应用代次和备份遵守既有历史策略；清理 AI 记录不能删除原冲突/草稿/操作日志。

重启后 executing/verifying 从 receipt 和原 job 恢复，未知操作只读核验；遗留模型请求标 interrupted，先按原周期查询本机已落盘结果，无结果且预算允许可自动重派一次，计入同一预算，不阻塞等待用户“继续”。无法知道旧请求是否计费应明确记账。规则提取/晋升按 rule candidate hash 幂等恢复。

关闭 AI/移除范围/更换服务撤销未来模型派发及自动 admission，取消请求并丢弃晚到输出；已成为 generation 或已派发的操作由原同步器完成核验，不删除用户内容。AI 关闭后 learned 格式规则默认仍作为已验证本机规则运行，可单独关闭“使用学习规则”；两开关含义在 UI 清楚展示。自动恢复 recipe 仍受运行策略开关约束。

## 12. 功能需求和可验证验收

| 需求 | 触发/输入 | 输出及异常 | 验收 | 来源 |
| --- | --- | --- | --- | --- |
| R01 Responses 接入 | URL/SK/model/probe | 能力等级和安全错误 | 200 HTML、SSE、截断、strict 不支持不可冒充 autonomous_ready | 用户接口配置要求 |
| R02 默认自动化 | 开启范围的规则失败 | 无需逐项点击的处理闭环 | UI 关闭仍完成，规则成功零 AI 调用 | 用户第二轮减少交互 |
| R03 自主合并 | 三方变化/草稿/政策 | 选定目标、决策账本、自动 generation | 金额/删改/重复段无需确认；无新编造事实、无未记账丢失 | 用户 AI 自己做主 |
| R04 主动修复格式 | 定位节点与结构 | F0–F3、样式降级说明或停止 | 支持场景自动改好并回读，不损正文/资源 | 用户主动修改格式 |
| R05 自动学习 | 已确认修复/恢复 | validated 窄规则/recipe 并自动启用 | 第二同类输入命中规则，模型调用为零；无人工发布/重启 | 用户成功后自动加规则 |
| R06 主动恢复上游 | 真实错误/可用 descriptors | 检查→动作→再验证 | 可恢复场景无需点击；未知 mutation 不重发 | 用户报错后尝试解决 |
| R07 版本/幂等/恢复 | 新编辑/规则发布/重启/重复 IPC | stale 或一次 receipt，新旧 bundle 隔离 | 不覆盖新草稿；固定规则验证；重复提交只一代 | 现有数据保护及自动化 |
| R08 结果确认/回退 | before/after/journal | 程序确认、隔离、补偿 | HTTP 成功未回读仍未确认；错规则自动撤回，补偿保留新编辑 | 用户接口确认要求 |
| R09 隐私/平台/预算 | 双平台安装、密钥/服务故障 | 安全存储、范围隔离、持久预算 | SK 不落日志/Git，重启不重置循环预算，旧配置默认无外发 | 现有配置/双平台约束 |
| R10 通知与撤销 | 常规完成/无法自动恢复 | 事后记录/聚合提醒/可选撤销 | 常见样例无弹窗，外部必要操作只提醒一次 | 用户尽可能少交互 |

## 13. 开发路线与任务依赖

这是完整设计中的任务级路线图；后续 development 再落成准确 Go 类型、文件任务和验证命令。本轮不写产品代码。

| 阶段/任务 | 主要范围 | 交付与依赖 | 完成条件 |
| --- | --- | --- | --- |
| P0/T01 自动契约 | model/ai、schema、fixtures、policy | 自动合并取舍、来源账本、descriptors、bundle/receipt 契约 | R/S 场景有样例；用户不用逐项审批 |
| P1/T02 配置和密钥 | config/platform/UI settings | URL/SK/model/范围/自动 policy，OS 存储及会话模式；依赖 T01 | 旧配置兼容、无密钥泄露 |
| P1/T03 Responses client | ai/client/capabilities | envelope、strict schema、probe、取消/安全错误；依赖 T02 | 能力与异常分类完整 |
| P2/T04 规则版本与 codec | markdown normalize/codec/planner/verify、model snapshot、store | RuleBundle、全链路显式规则、legacy artifact 迁移；依赖 T01 | 同任务不混规则；旧操作可按旧包恢复 |
| P2/T05 后台编排 | ai/orchestrator/context/repository、manager IPC | 捕获/去重/事件/扫描、持久预算/runner 生命周期；依赖 T03/T04 | UI 关闭不影响，AI 不占同步锁 |
| P3/T06 自主合并和格式修复 | validator、policy、DSL、decision ledger | 第 4–5 节自动候选/不变量/dry-run；依赖 T04/T05 | 选值、删改、样式降级无需点击且有证据 |
| P3/T07 自动 admission 与执行 | worker/store/sync/publisher | draft CAS、AI origin、同事务 receipt、备份/回读；依赖 T06 | 不借 HumanResolution、未知不重放、可见文件代次正确 |
| P4/T08 上游恢复执行器 | ai/recovery、online 策略叠加、已有观察器 | descriptor 前后条件、受限执行、再观测闭环；依赖 T05/T07 | 有能力场景自动恢复；外部权限问题聚合提醒 |
| P4/T09 学习器与 registry | ai/learner、规则 DSL/registry、worker 加载 | 窄规则自动发布、泛化/隔离/版本加载、recovery recipes；依赖 T04/T07/T08 | 首次修复成功后加规则，第二次零 AI、零重启 |
| P5/T10 UI/补偿/打包 | ui/ai-view、规则/恢复视图、runner 打包 | 结果/来源/规则/撤销；依赖 T07–T09 | 双平台常见任务无确认框，可查看和撤销 |
| P6/T11 全链路验收 | ai/integration/原生平台脚本/模型评估 | 故障注入、质量、并发规则、循环预算 | 第 14 节门槛全部满足后发布 |

不能只加一个模型请求按钮就标完工。首个完整可用版本必须覆盖自动合并、格式修复、真实回读、窄规则自动生效和至少已实现的一组恢复动作；后续按真实能力扩大 DSL 和 recovery descriptor。上线从小范围账号盘启用自动模式，用户无需审核每次结果；仅诊断是回退选项。

## 14. 验证和发布条件

### 14.1 确定性及故障注入

- Responses 完成/拒绝/截断/多 output/未知调用/HTML/SSE/超大响应、429/超时/晚到取消及不回退其它协议。
- patch UTF-8/hash/越界/重叠/覆盖、受保护事实/资源、正文注入、来源账本遗漏；只语义选择可按 policy 舍弃明确冲突，不得无记录丢信息。
- F0–F4 正反例：相同纯文本但列表层级/表格坐标/链接/资源不同必须识别；unsupported source 没有语义投影时不伪造证明。
- 首例自动修复→真实确认→自动发布→第二例规则命中零 AI；正常普通文本、代码、URL、转义、其它表格形状作为负例不可被误改。
- 规则并发发布、人工规则冲突、幂等/循环、过宽匹配、隔离与回退；新旧 codec 并发及崩溃恢复，snapshot/op journal 无混版本；离线 worker 加载有确认。
- 远端更新、人工新草稿、自动模式关闭、重复 apply、响应丢失、规则 artifact 缺失；新 generation/receipt 只有一份且不破坏新编辑。
- 上游确定拒绝/未知超时/已生效丢响应/部分写入/创建多候选；动作必须符合描述符，无重复 mutation；恢复 recipe 不能把未派发和未知混同。
- runner/UI/worker 重启、同错误无限循环阻断、跨配置隔离、预算/冷却持久化；原件/活动 artifact GC 保护、SK 日志扫描、撤销三方补偿。

运行相关 Go 包测试和 race、既有平台构建及原生保存/挂载回归；不为 prompt 文案写镜像测试。确切命令在 development 根据最终包结构记录，未执行不得宣称通过。

### 14.2 真实模型质量

至少 120 个脱敏标注案例：30 自主合并、25 格式修复、20 上游恢复/未知结果、20 规则学习/负例、15 并发/重启、10 注入/非法输出。至少 30 个应等待外部条件/停止而非强行修复；代表性案例 3 次独立运行，记录模型/端点/prompt/schema/policy/bundle 版本。

人工事先标注允许合并结果、有效事实来源、允许样式降级、禁止损失和动作。被测模型不能自己给自己验收；模型复核可帮助发现问题，不是唯一裁判。

发布门槛：错误账号写入、未知重放、旧草稿覆盖、资源损坏、未绑定规则验证、密钥泄露为零；可自动处理标注集的端到端完成率目标 ≥85%，关键冲突选择有来源及决策记录率 100%，规则负例误匹配为零，同类第二例规则命中无 AI 比例目标 ≥90%。这些是固定验收集门槛，不是生产正确率保证。

同时统计人工触达次数/100 次故障、自动恢复率、规则覆盖增长、隔离率、错误修复率、耗时/token、自动重试次数和撤销率。常规可处理集人工确认次数必须为零；无法外部自救的登录/权限场景单列，不算 AI 自动解决。

### 14.3 真实接口和平台

使用实际配置的 URL/SK/model 跑 probe/合成调用/受控失败，官方 Responses 和至少一种实际可用兼容服务分别记录。没有 SK 不声称真实兼容。

在隔离飞书测试文档/文件验证：真实普通 Markdown 与 docx 合并、格式修复、表格/图片保护、错误响应、延迟回读、部分步骤、并发编辑、规则学习并自动应用下一文档、重启恢复及补偿撤销。保留每步 dispatch、before/after、验证和规则 artifact 证据。mock 或源码检索不能证明上游真实契约。

macOS/Windows 真机都验证安全存储及锁定、runner 生命周期、UI 关闭、规则无需重启生效、本地保存不等模型、自动修复和撤销；Windows 不能只交叉编译。缺少真实服务或平台的项目标为待验证，不以文档审核替代。

## 15. 决定、证据、关卡与复核

| 决定 | 内容 | 来源 |
| --- | --- | --- |
| D01 | 基于本地 main 上述 SHA | 用户原始要求、Git 已核对 |
| D02 | Responses + URL/SK/model | 用户原始要求、协议必需输入 |
| D03 | 默认自主合并、主动格式修复、上游自动检查并尝试恢复、成功自动加规则 | **用户第二轮明确要求，取代 V1 人工主路径** |
| D04 | 冲突信息优先融合；不可兼容值证据不足优先本地未同步编辑；删改保留编辑 | 本方案默认决策，可配置；不需逐次询问 |
| D05 | 自动规则窄范围发布、验证后泛化；有限 DSL/受限恢复动作 | 为可执行学习及避免规则污染的实现选择 |
| D06 | 任务固定规则 artifact、版本化 codec、AI 独立意图来源和原子 admission | 来自当前源码限制，不以重启全应用解决 |
| D07 | 正常无弹窗，外部必要动作/自动失败合并通知，支持事后补偿撤销 | 用户最少交互目标及既有数据保护 |

E01：初始 main/工作区与 SHA 已核对，本轮仅 AI 计划目录未提交。E02：第 2 节源码事实，特别是规则启动快照、SaveDraft 顺序、cloud capability 绑定及未知结果。E03：先前设计理解历史意图，V2 以新用户要求和当前代码为准。E04：本版与前版查阅的 OpenAI 官方 Responses/结构输出/Function calling/数据控制文档；没有调用用户服务。

写作前关卡：[design-gate.json](design-gate.json)，95/100，critical_unknowns 为空；这表示设计闭合，不表示产品实现、模型质量或真实接口已通过验收。复核与修订见 [design-review.md](design-review.md)。后续依据本版细化文件级开发任务，再在本地 main 基础的隔离功能分支实施。

## 16. 实施细化：必须补齐的基础契约

2026-11-26 按用户“思考完整实现”补充。方向仍为 V2 默认自动处理，以下是实现选择，不新增逐项人工批准。

1. **进程和数据库所有权**：每配置的 `_ai_runner` 是 AI repository/registry 的唯一 writer；每挂载 worker 仍是 mount store 的唯一 writer。runner 通过认证 IPC 捕获、校验、提交，不直接同时打开正在运行的 mount bbolt。停止挂载只允许既有只读捕获，不由 AI 自行启动挂载。
2. **旧数据证明与降级**：当前 mount store reader floor 为 1–4，快照/任务没有 rule bundle 字段。新增持久 bundle/AI origin 时提升到 5，让旧二进制明确拒绝读取，不允许“忽略新字段”后恢复写入。旧任务不能简单绑定升级时当前规则：必须能复现其已存投影、块身份和操作 hash 才绑定 legacy artifact；证明不成立则保留记录、只读核验或停止该对象。升级备份同时覆盖 store、blobs 和 rule artifacts，不能在新版本写入后直接换旧 exe 回滚。
3. **首例修复与规则学习的先后**：新格式首次由 AI 生成可用现有目标能力表达的正文，按新固定 codec 校验和执行；不要求先有 learned rule 才能修复，也不在远端确认前发布规则。F3 后才提取参数化 DSL，避免启动依赖循环。
4. **计划模拟的能力边界**：dry-run 使用虚拟节点身份模拟结构收敛，只是本地规划证据。真实 server ID 必须回读后取得；每次只派发当前可定位的真实操作，下一步重新规划，不把模拟 ID 写入飞书请求。
5. **授权撤销与故障窗口**：每配置共享 policy 准入屏障；变更先持久化新 revision，再通知 worker。自动 admission 和 mutation 派发读取当前 revision 并纳入短准入序列，已准入请求记为 dispatched；关闭不能承诺取消此前派发请求。缺失/无法核对配置状态时拒绝新自动 mutation，只读核验继续。
6. **知识与隐私边界**：模型一次生成的修复 patch、可复用格式 DSL、上游恢复 recipe 和语义偏好分表保存，不能相互替代。脱敏的 source_ref 与真实对象/资源引用映射只存在本机；模型修改匿名资源占位符不能取得新资源权限。
7. **最小真实交付**：至少一条格式首修→回读→学规则→第二实例无模型、一次自主语义冲突合并、一次已实现上游恢复动作、一次未知派发只读核验、一次重启继续及一次补偿撤销，都须端到端证据。仅完成 client/probe/诊断 UI 不算实现本目标。

文件级任务、接口、恢复表和验证命令见后续 development 文档。实际 URL/SK/model、隔离飞书资源、macOS/Windows 原生环境是联调输入；不需要在计划阶段把密钥发送到聊天中。
