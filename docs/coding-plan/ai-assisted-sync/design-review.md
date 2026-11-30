# AI 自主处理方案 V2 复核记录

日期：2026-11-26。设计基线：本地 main `5098fd2e96d70eca2d82bf6272992cd511222aee`。本记录仅为设计复核，不是产品完成验收。

V1 复核保留在 [design-review-v1.md](design-review-v1.md)。用户第二轮明确要求减少人工交互、主动修复并学习规则、自主处理上游错误和自主合并，V1 的人工主路径不再适用。

## 独立实施者复核

审查者 `/root/ai_autonomy_review`，全新上下文，只读，不改文件、不再分派。输入为用户原始要求、第二轮自动化要求、V2 完整设计和关卡文件，没有要求其接受作者预设结论。

实际阅读：完整 design.md、design-gate.json；核对 `sync/docx.go`、`sync/online_recovery.go`、`markdown/resolution.go`，以及 `markdown/normalize_merge.go`、`conversion_rules.go` 相关实现。

原始结论：**nothing important left**。未发现需作者先解决、会改变实施计划的关键问题。

| 视角 | 审查依据和结论 |
| --- | --- |
| 用户意图与责任边界 | §1/§4/§7 将自动合并、修复、执行恢复动作设为正常路径，无常规逐项人工批准；外部权限/不可恢复证据的停止边界明确 |
| 规则热生效与旧任务 | §6.4 覆盖不可变 bundle、转换/规划/hash/验证全链路及 worker 加载；与当前 ConfigureConversionRules 启动快照、NormalizeForMerge 全局规则依赖相符，必要改造已列出 |
| 未知请求安全 | §7/§9.2 不因暂未见效果、新计划、规则隔离而重放未知 mutation；与 syncDoc 先核验已派发操作一致 |
| 自主合并与执行权限 | §4.2/§9.1 新增 AI origin、专用原子 admission，不借 HumanResolution/ExplicitResolution；现有人工路径差异已列入 T06/T07 |
| 格式学习与回退 | §5–6 定义 F3 后学习、有限 DSL、程序负例和不变量、自动窄规则发布、隔离及新鲜三方补偿；未把模型自评或 HTTP 成功当泛化证据 |

审查未运行测试、未验证真实模型或飞书服务；95 分关卡和无设计关键未知不能代替实现和真实验收。

## 作者源码核验与补充闭合

| ID | 观察或待落实约束 | 核验和处置 |
| --- | --- | --- |
| F01 | 当前规则保存后不会热生效，启动快照不可替换 | 成立。读取 conversion_rules.go 及 conversion_rules_settings_file.go；§2/§6.4/T04 明确改成显式固定 bundle 的 codec，而非只改 JSON 或临时切全局指针 |
| F02 | 自动语义决策不能直接冒用既有人工作用域 | 成立。核对 resolution.go/docx.go；新增 AI origin、policy、decision ledger 与独立 AI 规划/admission，普通语义自主选择仍受资源保护 |
| F03 | 现有 resolve 会先保存草稿 | 延续 V1 已确认事实。§9.1 保留原子 draft hash/generation/in-flight 比较及同事务 receipt，不直接包装旧 Resolve |
| F04 | 发布新规则后，已有未派发失败项可能一直固定旧包 | 作者边界自查。§6.4 增加自动扫描、仅无 in-flight/unknown 时新建绑定新包计划；新投影从原 XML/字节产生并保留旧快照，不能改旧证据 |
| F05 | 问题规则被隔离后，旧计划可能继续派发后续步骤 | 作者边界自查。§6.5 明确停止未派发及后续 mutation，已派发只按旧 artifact 核验，结果明确后才能补偿/重规划 |
| F06 | sidecar 设置与 worker store 无法跨数据库原子比较授权 | 作者边界自查。§9.1 明确 policy revision 持久化、worker 准入序列及设置变更确认屏障；未确认显示 pending，不能无限期用缓存授权 |

F04–F06 为复核后作者补充的可执行边界，作者已对照 §6.4/§6.5/§9.1/§11/R07–R08/T04/T07–T09 再自查，没有重新要求用户确认已明确的自动化方向。

## 验证边界和结论

本版有 44 类唯一场景、10 项需求验收、8 项模块边界、11 项开发任务。检查编号完整性、Markdown 链接/代码围栏、关卡格式及设计元数据；真实 endpoint/SK、模型质量、跨平台凭据及飞书回读仍待开发阶段验证。

结论：自动处理方向已明确；修订方案完成独立复核和作者补充边界核验，可据此细化开发文档。没有产品代码变更、真实 AI 调用或飞书写入，没有运行产品测试，没有创建提交或合并分支。

## 实施细化补充复核

用户随后要求完整思考实现。设计新增 §16，将单 writer、schema floor5、legacy证明、首修/学习先后、模拟ID、授权屏障和最小闭环明确化；没有改变默认自动化方向。该补充由 `/root/ai_implementation_review` 与完整实施文档一起复核，关键接口问题及定向闭合记录见 [development-review.md](development-review.md)。设计实际摘要与开发文档元数据绑定，不能使用旧设计摘要执行。
