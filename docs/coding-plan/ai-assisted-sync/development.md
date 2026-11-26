<!-- coding-plan: {"work_id":"ai-assisted-sync","stage":"development","review_status":"passed","design_sha256":"6075da33ebb705960d36d04c7c21b831902802fe5fbe2d538f6b4adcc3d3d43d"} -->
# AI 自动处理 Implementation Plan

> **For agentic workers:** 实际执行时使用 `superpowers:executing-plans` 按任务实现；本文的复核不代表已启动编码。步骤使用 checkbox 记录真实进度。

**Goal：** 交付无需常规人工确认的 AI 自主合并、格式首修及规则学习、上游故障恢复闭环。
**Architecture：** 规则优先；独立 runner 负责模型、知识和编排；worker 独占 mount store，负责版本化转换、原子提交及云端验证。模型给结构化决策，程序执行与确认。
**Tech Stack：** 仓库 Go 1.25、net/http、encoding/json、bbolt、Goldmark、既有 Git/IPC/飞书 cloud 客户端、原生平台密钥存储、现有原生 JS 管理页。
**Spec：** [design.md](/Users/rrong/Documents/perf/projects/drivebridge/docs/coding-plan/ai-assisted-sync/design.md)，V2 + §16，绑定本页元数据 SHA-256。
**Baseline：** 本地 main `5098fd2e96d70eca2d82bf6272992cd511222aee`。
**执行边界：** 本轮只规划；下文的文件、接口和测试是待实现交付物，不是声称当前代码已存在。

## 1. 还缺什么：实现闭合清单

| 缺少内容 | 为什么必须有 | 实施任务 |
| --- | --- | --- |
| 一次授权的自动处理 policy | 让模型可以自主取舍，又不能换账号/无限重试 | I01/I03/I09 |
| 结构化任务协议和固定 prompt | 模型返回可校验 patch/动作，不只是自然语言建议 | I04/I07/I08 |
| 可靠变更来源记录 | 看出哪些信息保留、合并、被选择或舍弃 | I06/I07 |
| 确定性格式转换器/模拟器 | 本地证明候选可写，不能只让第二次模型说“正确” | I01/I08 |
| 任务级规则版本和迁移 | 自动加规则后无需重启，旧请求仍可用原规则核验 | I01/I02/I11 |
| 真正的执行器和动作表 | AI 能主动尝试恢复，不停留在解释错误 | I09/I10 |
| 持久工作流/预算/幂等 | UI 关闭、模型超时、进程崩溃后能继续且不重复写 | I02/I05/I09 |
| 规则学习/反例/隔离 | 一次修复才能变成后续可复用知识 | I08/I11 |
| 备份、GC 和补偿撤销 | 自动决策之后可恢复，并保留后来编辑 | I02/I12 |
| 原生打包、真实能力和评估 | 单元测试不能证明飞书/平台行为及语义质量 | I13/I14 |

不需要再让用户逐项审批上述机制。执行前只需要确认实施文档版本；真实联调时提供服务及隔离资源配置，不把 SK 发进聊天。

## 2. 全局约束与重点复核

- 默认自动处理；语义合并无需 approval_id，不冒用 HumanResolution/ExplicitResolution。
- 无冲突变化保留；事实冲突从来源选择；无依据默认本地未同步编辑；删改保留编辑。实际语义质量靠标注评估，不能宣称可形式化证明。
- 每个 job 固定 bundle artifact；Normalize/Encode/Decode/Plan/Verify/意图确认不能混规则；AI 不能切全局 activeConversionRules。
- 本地保存/fsync 不等模型；runner 不持 mount store/entry/飞书凭据锁发请求。
- 未知派发先核验，回读不见效果不授权重发。真实 capability/CLI 版本不由模型生成。
- 初始预算保持设计值：单调用 90s、故障周期 8 次模型派发/5 分钟模型活动、3 种方案、学习额外 2 次、每日 100 次、并发 1/队列 20、上下文 64 KiB/8 窗口。
- AI repo 与 mount store 不做跨库原子提交；mount receipt 是执行权威，AI 状态可恢复补记。
- 任何会持久化新规则引用/AI 操作语义的写入先将 mount reader floor 升至 5，旧程序明确拒读。关闭 AI 不意味着旧二进制可以读取新状态。
- 真实服务/原生测试缺失标未验证；实际产品测试、构建、审核在执行阶段运行。

五个最容易遗漏的检查点：I02 证明不了历史规则时不猜；I08 模拟 ID 不能进真实请求；I09 草稿变更与响应丢失不能覆盖/多提交；I10 未知结果不能通过新方案绕过；I11 隔离规则后旧多步任务不能继续下一 mutation。

## 3. 当前代码差异与任务映射

| 需求 | main 实际行为 | 差异及实现决定 | 任务 |
| --- | --- | --- | --- |
| R01 | 没有 AI client/settings | 独立设置、最小 Responses 子集和能力探测 | I03/I04 |
| R02 | 失败有持久诊断，无 AI runner | 失败事件+扫描补漏、独立进程、后台自动推进 | I05/I06 |
| R03 | Git/细粒度合并后需已有人工路径 | source ledger + policy + AI origin，自动受限提交 | I07/I09 |
| R04 | codec/规则支持有限，无自动候选及完整模拟 | 显式 codec、最小 patch、结构事实保护和 dry-run | I01/I08 |
| R05 | 规则启动快照、保存后要求重启 | immutable registry + DSL + F3 后学习、自动窄发布 | I01/I11 |
| R06 | 已有确定性恢复和在线记录 | 动作 descriptor、AI 多轮选择、结果再观察、recipe | I10 |
| R07 | bbolt 单 writer；旧 schema=1–4；没有 bundle 字段 | runner 不开 mount DB；schema=5；原子 receipt/授权屏障 | I02/I05/I09 |
| R08 | VerifyOperation/历史/Publisher 已存在 | 保留原机制，增加 AI 证据/补偿，规则隔离和固定版本核验 | I09/I11/I12 |
| R09 | 核心配置无凭据、双平台打包 | AI sidecar/安全存储、引用保护/持续预算/原生门槛 | I02/I03/I05/I13/I14 |
| R10 | 冲突 UI 有人工按钮 | 自动事件记录、聚合提醒、可选解释/重试/撤销 | I12/I13 |

## 4. 数据与模块所有权

| 存储/进程 | 唯一 writer | 保存内容/恢复权威 |
| --- | --- | --- |
| `ai-settings.json`，现有 config 目录 | manager 设置入口，配置级锁 | 无密钥设置、config/policy revisions、范围/预算 |
| OS secret store；会话 key 为 runner 内存 | 平台接口，由 runner 管理生命周期 | SK；session key 不在重启后假装仍存在 |
| `<StateDir>/ai/<config-digest>/ai.db` | 同配置 `_ai_runner` | tasks、steps、budgets、rule_candidates、registry、notifications、pins；schema=1 |
| 同目录 `artifacts/<sha256>`、`blobs/<sha256>` | runner，原子临时文件发布 | 不可变规则包、AI 输入/候选/报告；真实实例不混入可共享规则 |
| 每挂载既有 `store.db`/blobs | 该 mount worker 或既有停挂载只读流程 | 新桶 `ai_receipts`、`ai_validations`、`ai_pins`、`ai_recovery_receipts`；meta policy revision；job/snapshot/op 的规则引用 |
| cloud mutation/确认 | 原 worker/sync | 日志、真实 before/after、逐步确认，AI 无直接 cloud Source |

runner 只经认证 IPC 请求捕获/校验/提交；不得为了扫描失败打开活跃 mount DB。单实例锁与 endpoint descriptor 绑定 canonical config digest、OS 用户、instance ID、PID、协议版本；沿用现有 loopback/Bearer 私有文件模式。静态 endpoint 文件不是进程存活/身份的唯一证明，每次响应核对实例与配置。

### 4.1 共享 DTO：`internal/bridge/model/ai.go`

以下字段为 V1 必需契约；实际 Go 类型用具名 struct/enum，不用 `map[string]any` 代替结构化动作。

| 类型 | 固定字段 |
| --- | --- |
| `AIBundleRef` | `ID string`（canonical artifact SHA-256）、`CodecVersion uint32`、`ProjectionVersion int` |
| `AITarget` | `MountID, EntryID`、`JobID`、`ConflictID`、`DiagnosticCycle string`；必须能绑定一个已存在对象 |
| `AIExpected` | `Target AITarget`、`Generation uint64`、`IdentityDigest, InputHash, DraftHash, RemoteRevision string`、`Bundle AIBundleRef`、`PolicyRevision uint64` |
| `AISource` | `Ref, Side, SHA256 string`、`Body []byte`、`OriginalStart int`、`Complete bool`；offset 以 Body 的 UTF-8 原字节为准 |
| `AICapture` | `Expected AIExpected`、`Sources []AISource`、`Failure OnlineFailure`、`Coverage []AISourceRange`、`Protected []AISourceRange`；真实资源映射不外发 |
| `AISourceRange` | `SourceRef string`、`Start, End int`，左闭右开、合法 rune 边界 |
| `AIPatch` | `Range AISourceRange`、`BeforeSHA256, Replacement, TransformID string` |
| `AIDecision` | `HunkID, Choice, Reason string`、`Sources, Discarded []AISourceRange` |
| `AIRecoveryAction` | `DescriptorID string`、`DescriptorVersion uint32`、`Arguments AIActionArgs`（具名 union struct）、`ExpectedEffect string` |
| `AIRecoveryRequest` | `ActionID, ActionHash string`、`Expected AIExpected`、`Action AIRecoveryAction`；ID 由 runner 派发前生成并持久化，hash 绑定 canonical action+expected，不由模型指定 |
| `AIResponse` | `SchemaVersion, Kind, Assessment, Summary string`、`Evidence []AISourceRange`、`Patches []AIPatch`、`Decisions []AIDecision`、`Actions []AIRecoveryAction`、`Rule *AILearnedRule`、`MissingEvidence []string`、`StopReason *string` |
| `AIValidation` | `ID, InputHash, CandidateHash, DecisionHash, ProtectedHash, LossHash string`、`Expected AIExpected`、`Desired BlobID`、`Valid bool`、`Failures []string`、`ExpiresAt time.Time` |
| `AIPlanRequest` | `Expected AIExpected`、`Response AIResponse`、`RequestID string` |
| `AIApplyRequest` | `RequestID, ValidationID, CandidateHash string`、`Expected AIExpected`；不接受浏览器“已验证=true” |
| `AIApplyReceipt` | `RequestID, CandidateHash string`、`EntryID, JobID`、`Generation uint64`、`Origin string`、`AcceptedAt time.Time` |
| `AIStageRequest` | `Apply AIApplyRequest`、`Remote Snapshot`、`Bundle AIBundleRef`；仅 sync 的受限提交调用，store 自行读取 validation |
| `AIActionResult` | `ActionID, Outcome string`、`Dispatched bool`、`EvidenceRefs []string`、`RetryAt time.Time`；Outcome 不由模型提供 |
| `AICompletedRepair` | `Receipt AIApplyReceipt`、`FinalSnapshot SnapshotID`、`InputHash, OutputHash, ValidationHash string`；学习前验证对应 job 已确认 |
| `AICompletedRecovery` | `ActionID, DescriptorID string`、`DescriptorVersion uint32`、`Expected AIExpected`、`BeforeEvidenceHash, AfterEvidenceHash, VerificationHash string`、`Outcome string`、`CompletedAt time.Time`；worker 核实后置条件后写入 ai_recovery_receipts，无须 generation 或文档 snapshot |
| `AILearningEvidence` | `Kind string`（format_repair/recovery）、`Repair *AICompletedRepair`、`Recovery *AICompletedRecovery`；严格二选一，不能为空或同时存在 |
| `AIUndoRequest` | `RequestID, OriginalRequestID string`、`Expected AIExpected` |

`AIActionArgs` 明确列出 entry、scope remote、诊断/操作 ID、等待时间，不允许 URL、shell、任意 API payload。source_ref 在本机映射，匿名资源占位符需精确保留；模型更改占位符拒绝执行。原始目标/证据 blob 在验证前落入 worker blob 并 pin，失败仅回收无引用临时 blob。

脱敏可能改变字节长度，因此 `OriginalStart` 不能单独承担 offset 映射。worker 保留不外发的分段 `SourceMap`（原始/脱敏区间、占位符 ID、原字节 hash）；模型 patch 的 range/hash 只针对外发 Body。patch 不得切开占位符；程序先在捕获的脱敏基底应用 patch，再按精确映射还原完整目标，并逐段核对未修改区域原字节及资源身份。未知/缺失/新增的占位符直接拒绝；不能把脱敏字节偏移直接加 OriginalStart 写回原文件。

### 4.2 固定共享接口

以下都是待新增签名。跨任务实现不得改名另起不兼容接口；新增字段保持 schema/prompt/IPC 版本一致。

```go
// package markdown: 隐藏内部 atom/xnode，不把转换器依赖反向引入 ai。
func NewCodec(bundle RuleBundle) (*Codec, error)
func (c *Codec) Normalize(source []byte) ([]byte, error)
func (c *Codec) Encode(source []byte) ([]byte, error)
func (c *Codec) Decode(xml []byte, revision string, opt Options) (model.DocView, error)
func (c *Codec) Equivalent(a, b []byte) bool
func (c *Codec) PlanMerged(desired []byte, baseline, current model.DocView) (model.MergeResult, error)
func (c *Codec) PlanAI(base, desired []byte, baseline, current model.DocView) (model.MergeResult, error)
func (c *Codec) ProjectHash(op model.Operation, before model.DocView) (model.Operation, error)
func (c *Codec) Verify(before, after model.DocView, op model.Operation) error
func (c *Codec) Matches(intent []byte, remote model.DocView) bool
func (c *Codec) CheckTransform(before, after []byte) (TransformProof, error)
func (c *Codec) Simulate(desired []byte, baseline, current model.DocView) (Simulation, error)

// package syncer: 运行在 worker 内，有真实 Source 与身份准入。
func (e *Engine) CaptureAI(ctx context.Context, target model.AITarget) (model.AICapture, error)
func (e *Engine) ValidateAIPlan(ctx context.Context, req model.AIPlanRequest) (model.AIValidation, error)
func (e *Engine) ApplyAIPlan(ctx context.Context, req model.AIApplyRequest) (model.AIApplyReceipt, error)
func (e *Engine) ExecuteAIRecovery(ctx context.Context, req model.AIRecoveryRequest) (model.AIActionResult, error)
func (e *Engine) UndoAIPlan(ctx context.Context, req model.AIUndoRequest) (model.AIApplyReceipt, error)

// package store: 一次 bbolt write tx 内读取 validation/比较/创建 generation/receipt。
func (s *Store) SaveAIValidation(ctx context.Context, report model.AIValidation) error
func (s *Store) StageAI(ctx context.Context, req model.AIStageRequest) (model.AIApplyReceipt, error)
func (s *Store) AIReceipt(ctx context.Context, requestID string) (model.AIApplyReceipt, error)
func (s *Store) AIRecoveryReceipt(ctx context.Context, actionID string) (model.AICompletedRecovery, error)
func (s *Store) PinAIBundle(ctx context.Context, owner string, ref model.AIBundleRef) error
```

`RuleBundle`：格式版本、内置+人工规则 JSON、learned DSL 数组、codec/projection 版本，`ID` 对去掉自身 ID 后的 canonical bytes 求 hash。`TransformProof`：有序文本/结构/事实/资源差异、允许降级、Valid；`Simulation`：步数、收敛目标 hash、保护检查、虚拟节点依赖、停止原因，不包含可直接发 cloud 的操作列表。

ai 包入口固定为 `NewClient(ClientOptions)`、`(*Client).Probe(ctx, ProbeRequest)`、`(*Client).Decide(ctx, DecisionRequest)`；返回分别为 `(*Client,error)`、`(ProbeResult,error)`、`(model.AIResponse,Usage,error)`。ClientOptions 提供 http.RoundTripper、endpoint、model、SecretProvider、超时/上限；ProbeRequest 绑定 config/key revision；DecisionRequest 包含 capture、kind、上轮 action results、允许 descriptors、prompt/schema revisions。

`SecretProvider.Load(ctx, ref string) ([]byte,error)` 由平台实现；持久写删为 `SaveAISecret(ctx, ref string, value []byte) error`、`DeleteAISecret(ctx, ref string) error`。key 只能经认证 IPC 的专用写入体进入 runner，不能出现在 argv/env/GET。macOS 非 cgo/其它平台可编译并返回明确不可持久保存，再用会话模式；session key 只在 runner 内存有效。

runner 的注入端口 `WorkerPort` 的 Capture/Validate/Apply/Recover/Undo 逐项采用上述 Engine 的输入输出签名，Receipt/RecoveryReceipt 逐项采用上述 Store 查询签名，均通过 manager 的认证 worker IPC 适配。测试使用状态型 fake，不能证明真实 cloud 契约。

`Registry.Publish(ctx context.Context, expectedRevision uint64, rule model.AILearnedRule, evidence model.AILearningEvidence) (model.AIBundleRef,error)`；`Registry.Load(ctx context.Context, ref model.AIBundleRef) (markdown.RuleBundle,error)`；`Registry.Quarantine(ctx context.Context, ref model.AIBundleRef, ruleID, reason string) error`。格式规则必须核实 worker 已确认的 Repair receipt；恢复 recipe 必须查询 AIRecoveryReceipt 并核实 descriptor 后置条件证据。runner 不信模型自报成功，也不能为目录刷新/依赖恢复构造虚假的 generation/snapshot。

恢复动作在 worker 的 `ai_recovery_receipts` 中先持久化 `ActionID + ActionHash + Expected + intent`，执行后更新 running/unknown/completed/rejected 及真实证据；完成时带 AICompletedRecovery。相同 ActionID/Hash 返回既有结果或 `ErrAIRecoveryPending`，不同 hash 返回冲突；不得再次派发。RecoveryReceipt 完成时返回成功记录，未完成返回可识别 pending/unknown，只有可靠未执行证明才按 descriptor 继续，未知 mutation 仍只读核验。runner 即使从未收到首次响应，也能用已持久化的 ActionID 查询原结果。

### 4.3 持久化和原子性细节

- `model.Snapshot`、`DocSidecar`、store snapshotRecord、jobRecord/JobJournal、operation step payload 添加 BundleRef；job journal 添加 ResolutionOrigin、PolicyRevision、DecisionHash。HistoryEvent 增加可选 AI 来源摘要和 artifact 引用，不把 SK/全文模型输入塞进 Git metadata。
- floor=5 与第一笔新语义记录同事务写入；Open/Validate 接受 5，旧 1–4 保留兼容读取。不启用新语义的 store 不无故提高 floor。
- legacy 绑定必须逐项重现已存 Markdown/BlockMap/必要 op hash；不能从“当前规则文件存在”推定历史规则。没有证明的旧 unknown 不重编码；保留现有只读观察能力，无法验证就明确停止，不触发重发。
- 前台 stageBlob 只捕获已预加载、已验证的内存 bundle ref。可以通过 `Store.Options.CurrentAIBundle func() model.AIBundleRef` 注入无 I/O 的原子快照读取；禁用版本化语义时返回零值。bundle 下载/读盘/编译均在 worker 后台完成，不能进 save/fsync；下一代读到新 ref 时再固定并 pin。
- runner 提交 blob 前拿 worker pin receipt；跨库引用先 pin 后存引用，崩溃遗留 pin 只做可审计清理，不靠租约到期删除可能已用于未知写入的证据。终结后由任务与 worker 确认无活跃引用再 unpin。
- 每条 mutation 派发前短暂获取 config policy 准入锁，读取当前持久 revision、校验 worker gate，再持久记录 dispatch；释放锁后发网络。settings 更新持同锁写新 revision；已进入 dispatch 的请求属在途，不能因 disable 伪报已取消。锁内不等待模型、cloud 或 worker ACK。

## 5. 单任务闭环和崩溃恢复

| 检查点 | 必须先持久化 | 崩溃后动作 |
| --- | --- | --- |
| 发模型前 | task fingerprint、周期预算扣次、attempt ID | 无本机结果可自动重派一次，计原预算；不认为超时免费 |
| 模型返回 | raw response 的受保护引用、安全结构化结果 | 继续本地校验，不重复调用模型 |
| 自动 admission | validation 引用、原件 pin、备份、原子 receipt | 查 mount receipt；不按 AI repo 状态重复建 generation |
| 恢复动作前 | runner 的 ActionID/Hash 和预算；worker 的同ID动作 intent | 用原 ActionID 查 worker receipt，完成不重做，unknown 只核验，不生成新 ID 绕过 |
| mutation 前 | 正常 job/operation dispatch 日志、bundle、policy | 无结果视为未知，只读核验 |
| 每步回读 | after snapshot、Verify 结果、操作 receipt | 最后确认快照上规划剩余步骤 |
| 整体确认 | 原同步 job confirmed + final snapshot | AI completed 可补记，触发学习 outbox |
| 学习发布 | candidate/evidence/hash、registry revision | 根据同 candidate ID 补记或继续发布，不重复插规则 |

故障周期 ID 不含随机 task ID，也不因模型自产生新代次而重置：以 entry + 原始诊断 cycle + 输入来源变化维持 lineage。实际用户保存/真实远端新版本可开新周期。连续相同 action+input hash 无新证据停止该方案；停服等待按既有冷却，不占 worker 活动线程。

## 6. 可执行任务与依赖

I01 起步；共享 DTO 固定后 I02/I03 可分别推进；I04←I03；I05←I02/I04；I06←I05；I07/I08←I06；I09←I02/I07/I08；I10/I12←I09；I11←I08/I09/I10；I13←I03/I05/I11/I12；I14←全部。每任务按红→绿验证，确认交付后提交独立 commit。本文不提前勾完成。

### Task I01: 任务固定 codec 与格式内核

**关联：** R04/R05/R07；对应设计 T01/T04。**依赖：** 无。
**文件：** 新增 `model/ai.go`、`markdown/codec.go`、`markdown/rule_bundle.go`、`markdown/codec_rules_test.go`；修改 `conversion_rules.go`、`normalize_merge.go`、`render.go`、`compatibility.go`、`readable_plan.go`、`resolution.go`、`parse.go`、`decode.go`、`verify.go`、`projected_intent.go`。
**接口：** 产出 §4.1 基础 DTO、§4.2 Codec 和 RuleBundle；旧函数继续默认 wrapper，但所有内部递归调用使用 receiver，禁用全局切换。
- [ ] 增加 `TestCodecRulesAreIsolated`：相同输入两个 codec 不同合法规则，交错运行结果各自稳定，无全局更改。
- [ ] 将转换/规划/哈希/验证改为 receiver 链，保持现有默认行为。
- [ ] 增加 `TestCodecConcurrentDecodeVerify`：race 下不同包的操作只在对应包验证通过。
- [ ] 运行 `go test ./internal/bridge/markdown -count=1` 与 `go test -race ./internal/bridge/markdown -count=1`，均退出 0。
**完成：** 原有转换测试通过；新 job 不依赖启动全局快照。**边界：** 不做模型、registry 或云端写入。

### Task I02: store schema=5、引用保护与迁移

**关联：** R07–R09；T04/T07。**依赖：** I01。
**文件：** 新增 `store/ai_records.go`、`store/ai_migration.go`、`store/ai_records_test.go`；修改 `store.go`、`validate.go`、`reader_floor.go`、`jobs.go`、`snapshots.go`、`history.go`、`model/types.go`、`model/history.go`。
**接口：** 产出 SaveAIValidation/AIReceipt/PinAIBundle 和绑定字段；StageAI 在 I09 完成。升级前备份 manifest 包含 DB/blobs/artifacts hash，断点恢复不覆盖备份。
- [ ] 增加 `TestAIRulesReaderFloorAndLegacyProof`：旧 schema 1–4 不自动抬升；新增 AI 语义后 floor=5；缺 legacy 证据不得伪造 bundle。
- [ ] 实现新字段和四个 AI 桶，按 §4.3 固定旧记录证据，备份可验证。
- [ ] 增加 `TestAIPinsSurviveCrashAndGC`：活动/未知操作 blob 和 artifact 不被回收，终结无引用才释放。
- [ ] 运行 `go test ./internal/bridge/store ./internal/bridge/model -count=1`，退出 0。
**完成：** 新版本可恢复引用；旧二进制/旧 reader fixture 拒绝 floor5。**边界：** 不尝试修改未知历史为可重放。

### Task I03: 设置与平台密钥

**关联：** R01/R09；T02。**依赖：** I01 的 policy/DTO 定义。
**文件：** 新增 `config/ai_settings.go`、`config/ai_settings_test.go`、`platform/ai_secret.go`、`platform/ai_secret_darwin.go`、`platform/ai_secret_windows.go`、`platform/ai_secret_other.go`、`platform/ai_secret_test.go`；macOS cgo 与非 cgo 使用互斥 build tags；修改 `config/paths.go`。
**接口：** 平台实现 §4.2 SecretProvider 和写删函数；设置为 `LoadAISettings(path string) (AISettings,error)`、`SaveAISettings(ctx context.Context,path string,expectedRevision uint64,settings AISettings) (AISettings,error)`。`config.AISettings` 固定包含 SchemaVersion、Revision、PolicyRevision、Endpoint、Model、SecretRef、Mode、AllowedMounts、MergePolicy、FormatPolicy、Budgets；无 SK 字段。新文件默认 SchemaVersion=1/Revision=0，成功保存 Revision+1，冲突返回 `ErrAISettingsChanged`，非法配置返回 `ErrAISettingsInvalid`。
- [ ] 增加 `TestAISettingsNeverPersistSecret`：保存/失败/诊断无 SK；URL 换来源不沿用旧 ref；revision 冲突不覆盖。
- [ ] 实现 sidecar、URL 规范化、scope/policy 与 OS secret 存储；不可用返回会话模式原因。
- [ ] 增加 `TestAISessionSecretEndsWithRunner`：重启后 session ref 不可取，不落临时文件。
- [ ] 运行 `go test ./internal/bridge/config ./internal/bridge/platform -count=1`，退出 0；两平台原生存储验证留 I14。
**完成：** 用户只需 URL/SK/model/范围即可用默认自动策略。**边界：** 不改飞书凭据和核心配置 schema。

### Task I04: Responses client、schema、prompt 与 probe

**关联：** R01；T03。**依赖：** I03。
**文件：** 新增 `ai/client.go`、`capabilities.go`、`protocol.go`、`prompts.go`、`schema/decision-v1.json`、`prompts/diagnose-v1.txt`、`merge-v1.txt`、`convert-v1.txt`、`recover-v1.txt`、`learn-v1.txt`、`ai/client_test.go`。使用 go:embed，不依赖外部安装的提示词目录。
**接口：** NewClient/Probe/Decide；Usage 为 token 及 unknown 标记；返回 typed AIError，不保存任意原始错误字符串。
- [ ] 增加 `TestResponsesEnvelopeAndProbe`：completed 正常提取；refusal/incomplete/HTML/SSE/空结果/多歧义 message/未知动作均不能执行。
- [ ] 实现 strict schema、输出 body 上限 2 MiB、90s timeout、重定向拒绝、store=false 和参数子集。
- [ ] 增加 `TestAIEndpointAndCapabilityBinding`：401 不重试；429 遵守 Retry-After；模型/key/schema 改变 probe 失效；原始错误无密钥。
- [ ] 运行 `go test ./internal/bridge/ai -run 'TestResponses|TestAIEndpoint' -count=1`，退出 0。
**完成：** probe 只用合成内容，不拿正文试兼容。**边界：** mock 只证明客户端解析，不证明供应商能力。

### Task I05: runner、持久队列及认证 IPC

**关联：** R02/R07/R09；T05。**依赖：** I02/I04。
**文件：** 新增 `ai/repository.go`、`orchestrator.go`、`budget.go`、`manager/ai_runner.go`、`manager/ai_ipc.go`、对应测试；修改 `cmd/feishu/commands.go`（隐藏 `_ai_runner`）、`manager/manager.go`、`worker.go`、`ipc.go`。
**接口：** WorkerPort 与 §4 数据所有权；runner endpoint/进程锁在独立 AI runtime 目录，协议 v1；新 worker 路由 capture/validate/apply/recover/receipt/undo/bundle-load/policy-update。
- [ ] 增加 `TestAIRunnerSingleWriterAndRestart`：两个 manager 只启动一个 runner，runner 从不抢开活跃 mount store。
- [ ] 实现一次调用前先扣持久预算、状态 CAS、事件 inbox/outbox、扫描补漏及后台启动。
- [ ] 增加 `TestAIBudgetCannotResetWithTaskID`：重复任务/模型产生代次/重启不重置同周期；UI 关闭仍推进。
- [ ] 运行 `go test ./internal/bridge/ai ./internal/bridge/manager ./cmd/feishu -count=1`，退出 0。
**完成：** worker/runner 跨进程可恢复，无法认证或实例变化拒绝请求。**边界：** 不从 runner 启动已停止/归档挂载。

### Task I06: 不可变捕获、脱敏及变更账本

**关联：** R02/R03/R04；T05/T06。**依赖：** I05。
**文件：** 新增 `sync/ai_capture.go`、`ai/context.go`、`ai/provenance.go`、对应测试；修改 `sync/errors.go`、`dispatch.go`、`manager/worker.go`、`conflicts.go`。
**接口：** CaptureAI；程序生成 hunk ID、source refs、coverage、input hash、匿名资源映射；捕获 blob 用 worker pin，失败事件只发轻量 ID。
- [ ] 增加 `TestAICaptureDoesNotHoldEntryLockDuringModelCall`：阻塞模型时本地 save/fsync 和其它 entry 仍完成。
- [ ] 实现 UTF-8 窗口、64KiB/8窗口预检、protected ranges、真实 token/URL/路径脱敏及本机映射。
- [ ] 增加 `TestAICoverageAndOpaqueReferences`：截断/跨段不足明确停止；占位符被改拒绝；草稿变化令 fingerprint stale。
- [ ] 运行 `go test ./internal/bridge/sync ./internal/bridge/ai -run 'TestAICapture|TestAICoverage' -count=1`，退出 0。
**完成：** 模型上下文可重放核对，无新账号/资源权限。**边界：** 不生成合并策略或直接修改草稿。

### Task I07: 自主合并与决策校验

**关联：** R03；T06。**依赖：** I06。
**文件：** 新增 `ai/merge.go`、`policy.go`、`validator.go`、`merge_test.go`；修改 I04 schema/prompt 的版本化内容。
**接口：** model.AIResponse → 本地完整目标及 decisions；代码实现 policy 的稳定 fallback，模型自报来源需程序核对。
- [ ] 增加 `TestAIMergeChoosesExistingFacts`：base100/local120/remote110 无证据选120，110留决策/备份，不产生115。
- [ ] 实现 hunk 去向覆盖、精确事实/代码/链接保护、merge/dedup/删除策略及草稿优先级。
- [ ] 增加 `TestAIMergePreservesIndependentRemoteChange`：选择本地冲突值仍保留远端非冲突变化；重叠 patch/错误 hash/漏账本拒绝。
- [ ] 运行 `go test ./internal/bridge/ai -run 'TestAIMerge' -count=1`，退出 0。
**完成：** 可自动决定，结果与语义选择日志一并交 I09，无审批依赖。**边界：** 无法证明完整语义正确，模型质量在 I14 独立标注评估。

### Task I08: 首例格式修复、DSL、不变量和模拟

**关联：** R04/R05；T06/T09 的格式内核。**依赖：** I06。
**文件：** 新增 `markdown/transform_dsl.go`、`transform_proof.go`、`simulation.go`、对应测试；新增 `ai/convert.go`；修改 I01 Codec。
**接口：** CheckTransform/Simulate；DSL 为设计 §6.3 六种受支持 opcode，matcher/参数不得携带脚本/业务文本替换。
- [ ] 增加 `TestAIFormatFirstRepairWithoutLearnedRule`：无学习规则仍能对失败局部生成受支持目标，保留全部事实与资源。
- [ ] 实现有序结构投影、格式损失报告、幂等变换校验及至多1000步/256个虚拟新节点的 dry-run；超限明确停止。
- [ ] 增加 `TestAISimulationIDsNeverBecomeCloudIDs`：模拟可计划后续依赖，实际每步只发真实当前 ID；其它结构变化不能仅纯文本相等就通过。
- [ ] 运行 `go test ./internal/bridge/markdown ./internal/bridge/ai -run 'TestAIFormat|TestAISimulation|TestTransform' -count=1`，退出 0。
**完成：** 新格式首修可用，成功前不发布规则。**边界：** DSL 没有表达能力的未知结构不执行，也不借样式降级丢正文。

### Task I09: 原子 AI admission、policy 屏障与真实执行

**关联：** R03/R04/R07/R08；T07。**依赖：** I02/I07/I08。
**文件：** 新增 `sync/ai_apply.go`、`store/ai_admission.go`、`manager/ai_policy.go`、对应测试；修改 `sync/docx.go`、`git_merge.go`、`snapshots.go`、`format_retry.go`、`create.go`、`create_observer.go`、`file_markdown.go`、`manager/native.go`、`worker.go`、`store/jobs.go`。
**接口：** ValidateAIPlan 保存 worker 生成的 validation（5分钟有效）；ApplyAIPlan/StageAI；Bundle 从入队、读取基线、执行到回读固定。临近过期可自动重新验证，不要求用户确认。
- [ ] 增加 `TestAIApplyDraftCASAndReceipt`：validation 后人工改草稿返回 stale，草稿字节不变；响应丢失后同 requestID 仅一代；不同 hash 同ID冲突。
- [ ] 实现 validation/原件/证据绑定、AI PlanAI 路径、原子新 generation+receipt、真实 capability 和每步回读；保留 publisher guard。
- [ ] 增加 `TestAIPolicyRevocationAndInFlight`：disable revision 先落盘，后续 dispatch 被拒；此前已派发只核验；不得持 config 锁等网络。
- [ ] 运行 `go test ./internal/bridge/store ./internal/bridge/sync ./internal/bridge/manager -run 'TestAIApply|TestAIPolicy|TestAIOrigin' -count=1`，退出 0。
**完成：** 自主合并/格式修复能完整同步，HumanResolution/ExplicitResolution 仍 false。**边界：** 不放宽富资源/身份保护，不重建整个云文档。

### Task I10: 上游恢复动作执行与 recipe

**关联：** R06/R08；T08。**依赖：** I09。
**文件：** 新增 `ai/recovery.go`、`sync/ai_recovery.go`、`recovery_descriptors.go`、对应测试；复用 `online/*`、`sync/online_recovery.go`、`retry.go`、`create_observer.go`、目录 refresh 和凭据恢复入口。
**接口：** ExecuteAIRecovery 输入 AIRecoveryRequest（ActionID/Hash/Expected/Action）；descriptor 每个有 schema/version、前后条件、mutation 上限、幂等和验证函数。只读动作不调用可能继续 mutation 的整套 SyncEntry。
- [ ] 增加 `TestAIRecoveryUnknownNeverReplays`：超时已生效/暂未看见/部分完成均不重发，不通过新代次规避；真正证明未派发才允许原路径重试。
- [ ] 实现已有能力的 refresh_metadata/document/directory、observe_pending_operation、replan_latest、retry_not_dispatched、resume_dependency；auth refresh/cache rebuild 仅真实实现并验证后才广告能力。
- [ ] 为 ActionID 持久化 worker 权威的 AICompletedRecovery；返回丢失后可经 RecoveryReceipt 查询，unknown 或后置条件未满足不能标 completed。
- [ ] 增加 `TestAIRecoveryLostResponseReceipt`：runner 先存ID，动作完成后响应丢失/重启，按原ID查到成功且不重做；同ID不同动作拒绝，pending/unknown不生成伪成功。
- [ ] 增加 `TestAIRecoveryCooldownAndActionLoop`：Retry-After 10分钟不截成5分钟；无新证据同 action/input 不循环；无法自动获取权限只聚合提醒。
- [ ] 运行 `go test ./internal/bridge/ai ./internal/bridge/sync ./internal/bridge/manager -run 'TestAIRecovery' -count=1`，退出 0。
**完成：** 至少一个真实可执行恢复动作闭环，有 effect 验证才记录成功。**边界：** 不修改全局 online.Cause，不猜 CLI/API 新字段。

### Task I11: 规则自动学习、晋升、生效与隔离

**关联：** R05/R07/R08；T09。**依赖：** I08/I09/I10。
**文件：** 新增 `ai/learner.go`、`registry.go`、`rule_evaluation.go`、对应测试；新增 `manager/ai_rules.go`；修改 worker bundle-load、sync 下一步准入及规则展示适配。
**接口：** Registry.Publish/Load/Quarantine；model.AILearnedRule 包含 ID/version/kind/scope、matcher、有限 transform、前置/不变量/负例、依赖、evidence refs；恢复 recipe 仅引用既有 descriptors。
- [ ] 增加 `TestAILearnOnlyConfirmedThenReuse`：2xx/本地通过/unknown 不学；F3后自动窄发布，第二匹配输入零模型；发布冲突不覆盖人工规则。
- [ ] 增加 `TestAILearnRecoveryWithoutGeneration`：仅目录刷新达到 descriptor 后置条件即可发布 recipe，第二次零模型执行；没有文档 snapshot/AI代次也能成立，unknown/伪造 receipt/未满足后置条件不学习。
- [ ] 实现原例回放、程序维护负例、幂等/冲突/循环检查；5个不同样例+2个真实不同输入确认后自动泛化，不足保持窄范围。
- [ ] 增加 `TestAIRuleQuarantineStopsNextMutation`：旧操作用旧包核验，禁止下一步写；其它未派发任务自动新计划；离线 worker 再准入必须加载 artifact。
- [ ] 运行 `go test ./internal/bridge/ai ./internal/bridge/manager ./internal/bridge/sync -run 'TestAILearn|TestAIRule' -count=1`，退出 0。
**完成：** 学习结果无需重启自动生效；规则不携带正文敏感值；学习失败不回退已完成同步状态。**边界：** 单例不自动成为全局规则；不原地修改旧 artifact。

### Task I12: 自动结果追溯、补偿撤销与保留策略

**关联：** R08/R10；T10。**依赖：** I09。
**文件：** 新增 `sync/ai_undo.go`、`ai/retention.go`、`manager/ai_results.go`、对应测试；修改 `store/history.go`、`model/history.go`、现有清理引用逻辑。
**接口：** UndoAIPlan/AIUndoRequest；用当前内容、原 AI 目标与原件规划补偿 generation；必须绑定最新 Expected，失效自动刷新再规划。
- [ ] 增加 `TestAIUndoPreservesNewEdits`：AI 后用户新段落/远端变化仍保留；未知写入未确认不能回滚。
- [ ] 实现处理来源/决策/损失/规则/原 job 的追踪及补偿幂等 receipt。
- [ ] 增加 `TestAIRetentionCannotDeleteActiveEvidence`：终结7天可清理未引用 AI 数据；历史/草稿/unknown/bundle 引用仍保留。
- [ ] 运行 `go test ./internal/bridge/ai ./internal/bridge/sync ./internal/bridge/store -run 'TestAIUndo|TestAIRetention' -count=1`，退出 0。
**完成：** 事后可撤销且不覆盖后续编辑。**边界：** 备份不是任意 cloud 整篇覆盖授权。

### Task I13: 自动模式界面、通知、安装生命周期

**关联：** R01/R02/R09/R10；T02/T10。**依赖：** I03/I05/I11/I12。
**文件：** 新增 `ui/ai.go`、`ui/assets/ai-view.js`、`ui/ai_test.go`、`manager/ai_notifications.go`；修改 `ui/types.go`、`server.go`、`assets/app.js`、`assets/style.css`、`assets/index.html`，`cmd/feishu/commands.go`、`packaging/drivebridge/package.py` 及其测试。
**接口：** 设计 §10.2 HTTP 路由；202 轮询；自动任务走内部 IPC，公开 apply 只服务可选审阅模式。
- [ ] 增加 `TestAIAutonomousUIHasNoApprovalDependency`：自动闭环不等待页面/批准；GET不回SK；仅诊断模式无 mutation；所有写接口要求会话/CSRF。
- [ ] 实现一次设置、进行中/已处理/待外部条件、规则生效状态、解释/撤销；同原因同周期只提醒一次，普通完成只更新摘要。
- [ ] 增加 `TestAIPackageRunnerAndAssets`：安装包内 runner 为同一二进制隐藏命令，资源完整；升级不能启动两个 runner，AI关闭仍可核验在途原操作。
- [ ] 运行 `go test ./internal/bridge/ui ./internal/bridge/manager ./cmd/feishu -count=1` 和 `python3 -m unittest discover -s packaging/drivebridge/tests -p 'test_*.py'`，均退出 0。
**完成：** 两平台一致，正常任务无需点击。**边界：** 不更换既有 UI 框架或安装新聊天界面。

### Task I14: 端到端、模型质量、双平台与最终审核

**关联：** R01–R10；T11。**依赖：** 全部。
**文件：** 新增 `integration/ai_autonomy_test.go`、`ai_live_test.go`、`ai_native_test.go`、`ai/testdata/evaluation/`、`docs/coding-plan/ai-assisted-sync/implementation-evidence/`；更新 `integration/README.md`。代码路径前缀均为 `internal/bridge/`。
- [ ] 增加 `TestAIAutonomousEndToEnd`：真实 Store/Overlay/Engine/Publisher + 合成 cloud + 状态型 model server，无用户确认完成格式首修/学习/复用、冲突合并、恢复、重启、撤销六条链。
- [ ] 建立设计规定120例标注集和独立评分，记录固定模型/协议/规则/政策版本，检查85%完成率、90%二次规则命中目标及全部硬安全门槛。
- [ ] 实现并运行下节真实 API/原生 fail-closed 测试，缺依赖时 required 模式失败，不能 skip 后宣称发布通过。
- [ ] 完成相关回归/race/两平台安装验证后发起只读 audit；按发现修复并定向复验，记录真实证据后再判完成。
**完成：** 必需验证均有实际退出码和证据，阻塞项为零。**边界：** 不用固定集得分承诺生产零语义错误，不在生产文档试错。

## 7. 场景覆盖索引

| 场景 | 主要实现及验证任务 |
| --- | --- |
| S01–S09 自主合并/草稿/缺基线/文件 | I06/I07/I09/I14 |
| S10–S16 格式/表格/资源/往返 | I01/I08/I09/I14 |
| S17 运行时或规则失效 | I01/I10/I11 |
| S18–S27 上游恢复/权限/未知/创建/目录 | I10/I14 |
| S28–S29 版本和本机异常 | I02/I09/I10 |
| S30–S34 AI故障/注入/超限/跨文件 | I04/I05/I06/I14 |
| S35–S36 生命周期/可选操作 | I05/I12/I13 |
| S37–S43 规则学习/复用/隔离/版本/recipe | I01/I02/I10/I11/I14 |
| S44 撤销 | I12/I14 |

## 8. 验证命令、环境和发布

以下命令用于未来执行，**本轮均未运行**：

```sh
go test ./internal/bridge/ai ./internal/bridge/markdown ./internal/bridge/model ./internal/bridge/store ./internal/bridge/sync ./internal/bridge/manager ./internal/bridge/config ./internal/bridge/platform ./internal/bridge/ui ./cmd/feishu -count=1
go test -race ./internal/bridge/ai ./internal/bridge/markdown ./internal/bridge/store ./internal/bridge/sync ./internal/bridge/manager -count=1
DRIVEBRIDGE_NATIVE=0 DRIVEBRIDGE_LIVE=0 go test -p 4 ./internal/bridge/integration -count=1
python3 -m unittest discover -s packaging/drivebridge/tests -p 'test_*.py'
```

新增真实测试的固定入口：`TestLiveAIAutonomy`、`TestNativeAIAutonomy`。live 使用现有 `DRIVEBRIDGE_LIVE=1`、`DRIVEBRIDGE_REQUIRE_LIVE=1`、`DRIVEBRIDGE_LIVE_ALLOW_MUTATIONS=1`、`DRIVEBRIDGE_LIVE_CONFIRM_ISOLATED=1`、绝对 config/CLI、已核验 profile 和可丢弃 folder；新增 `DRIVEBRIDGE_AI_TEST_SETTINGS` 指向无 SK 的 AI 测试设置文件，密钥从 OS store/session 取得。禁止 env/argv 带 SK。

```sh
go test -p 1 ./internal/bridge/integration -run '^TestLiveAIAutonomy$' -count=1 -timeout=20m
go test -p 1 ./internal/bridge/integration -run '^TestNativeAIAutonomy$' -count=1 -timeout=10m
```

native 同时要求既有 `DRIVEBRIDGE_NATIVE=1`、`DRIVEBRIDGE_REQUIRE_NATIVE=1`、`DRIVEBRIDGE_NATIVE_ALLOW_MOUNT=1` 和实际驱动。需要 cmount 时加 `-tags cmount` 并满足 cgo/驱动；不能自动提权安装。分别在 macOS/Windows 执行，不能在 macOS 跑一个 test 名就声称 Windows通过。安装使用仓库现有 `packaging/drivebridge/build-macos.sh`、`build-windows.ps1`，按脚本真实参数执行并保存平台证据，不虚构一次通用交叉编译命令。

实际执行还需要：①可用 Responses URL/model 与本机安全存储中的 SK；②隔离飞书资源与已有 capability 真实证明；③macOS/Windows 原生测试机和驱动；④脱敏120例标注及预期；⑤发布前数据备份位置和恢复验证。缺哪项记录哪项，不妨碍先做其余任务，不假报真实完成。

发布顺序：纯 codec/迁移回归 → 测试配置端到端自动闭环 → 隔离飞书+原生平台 → 小范围自动启用 → 观察规则命中/隔离/撤销/触达率 → 扩范围。模式默认仍自主；小范围不是要求用户逐项审批。回退可关闭新自动 admission/规则，保留在途观察；floor5 数据须由兼容版本恢复，不直接换旧二进制。

## 9. 写作前关卡与复核

关卡：[development-gate.json](development-gate.json)，95/100，无关键实施未知。依据是实际源码/已确认自动化目标/固定接口与验证方案，不代表代码存在或外部服务已验证。

作者自查：R01–R10全部映射；S01–S44索引完整；核心 DTO/接口与任务一致；纯规则、AI候选、学习 DSL 和恢复 recipe 分开；没有把模拟/模型自评/HTTP 200当完成；历史规则、派发事实和新版本不互相覆盖。

独立实施者复核及处置见 [development-review.md](development-review.md)。复核结束后设置 passed，绑定最终设计实际摘要，再生成可复制执行目标。此文档不会自行创建 Goal 或开始编码。
