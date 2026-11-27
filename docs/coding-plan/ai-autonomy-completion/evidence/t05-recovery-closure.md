# T05 partial — 延迟回执、原目录操作与创建续接

本组件继续 T05，保留 T04/T05 未完成及 T06 兼容安装门禁。无真实模型/云端/密钥调用或正式安装修改，默认预算和固定保护上限不变。

## 延迟和取消后的原回执

RED 复现：canonical 恢复任务超过5分钟核验窗（或旧记录缺 deadline）后变为 stopped，原请求仍在，但不再进入只读观察；后来的原回执无法自动接上。现在转为已有的 `receipt_observation` 等待，沿用8个/30秒的有界观察调度，不重发恢复或写入，不调用模型，也不重置原周期/预算。6种情形通过：unknown、worker暂不可用、回执不匹配、AI关闭、缺deadline、已准入后取消。重启后只能继续原 verification，后来取得严格绑定的原证明才确认。

取消仍撤销执行；仅已有请求的原回执观察可继续。取消前未准入的任务不能被凭据、预算或普通事件复活。新增实际认证 IPC 的 passive_canceled 场景通过；合计35场景包含用户停止、AI关闭、撤销范围、错误目标、错误账号和预算等反例。原模型额度已用尽时，补认仍可完成，之后额度保持用尽。

## 原 namespace 操作

两个实际 Engine RED：未知删除没有文件 job ID，却被通用 progress 的 jobless shortcut 标为 Done；原改名对象已经位于目标位置时，执行器无需再写，但没有完成步骤证据，原失败无法关闭。

namespace 继续通过原精确身份执行器及原失败 proof 路由处理，不新增普通 job 重试能力。新的目标观察在完整读取前捕获原操作 binding、当前 entry、账号 scope 和目标父目录；读取后重查账号身份，在同一事务核验上述事实、更新观察到的云端名称、记录 `observed_destination` 并确认原 action。已有目标无需重复改名。旧 LocalOnly/local ack、未确认派发和同名替代都不是此证明。

另外实际 RED 拦截了读取中账号身份失效、同 token 的错误资源种类、重复 token 的含糊列表。改名/移动的首次及后续读取均检查唯一原 token 和种类，完成提交前再检查账号。错误不被解释为对象删除。

9种原 namespace 场景通过：正常改名、已经位于目标、仍无权限、同名替代、种类不匹配、重复 token、身份不可用、读取中身份失效、未知删除只补观察。还有 jobless 假完成反例和父依赖完整链路：父目录未绑定时不移动、不改名；保留 `parent_pending` 而非丢成通用 busy，父目录由原执行器创建后只移动一次，原失败取得最终证明。11种 store 事务边界包含原对象/父目录/generation/账号/名称/路由、未确认派发和仅本地确认；仅有效原观察可确认，且重复证明幂等。

## 原创建任务

两个实际 RED：唯一候选经完整内容观察后，binary job 的既有 plan 门禁仍阻止原创建续接；修正准入后，最终已发布的原创建又因 token 从空变为原执行器绑定值而无法关联其原 recovery expected。

现在只允许原 CreateOp 明确 ObservationReady、唯一候选、同 job/entry/generation/kind/input/artifact 且无 NeedsAttention 的创建穿过该门禁。原执行器仍重新核验、绑定和完成剩余改名；没有新增上传。空 token → owned token 的关联只接受原 durable CreateOp 的 bound/renaming/finished 状态、相同输入和严格资源绑定，最终完成仍须原 job 发布和全部 blob 独立 hash 校验。该身份关联本身不证明任务完成或授权写入。

8种实际场景通过：唯一正确候选只上传1次、剩余改名1次；多候选、内容不符、权限拒绝、不可见、新人工保存、取消及AI关闭都不取得错误所有权或重新上传。11种 store 身份关联情形覆盖错误 input、entry、generation、token、kind、artifact、状态、候选、job和账号；只接受原已拥有资源链。二进制正文不进入模型上下文。

源码 `963b3fe5b5f709179a74156be4eb7621bbe8f920` 的定向 ai/store/sync/manager 组件、全量 `go test ./internal/bridge/... ./cmd/feishu -count=1`、相关 race 和 Node47 均 exit0。全量 manager205.390s/store107.517s/sync177.054s/CLI6.801s，race 仅既有 macOS linker warning，无竞态报告。最终退出码、原始日志及 SHA256 清单均保存。只读 metadata/document 的中断回执交接、T06旧数据迁移及完整V06/V07对照验收仍需继续，不能凭本组件关闭整体 Goal。
