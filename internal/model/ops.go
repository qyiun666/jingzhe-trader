package model

// ===================== 轨迹模型 =====================

// 轨迹结果三态。partial = 做成了但有已知缺失（原 degraded 语义）。
const (
	TraceOK      = "ok"
	TracePartial = "partial"
	TraceFail    = "fail"
)

// RunTrace 轨迹：一件事在一个交易日只留一行最终结果。
//
// Subject 是"这件事"的稳定标识，前缀区分来源，同一 subject 当日重复写入即覆盖：
//
//	job:<任务名> / mail:<邮件类型> / alert:<告警码> / llm:<标的>:<prompt_key> / screen:topn / portfolio:snapshot
//
// 每个字段的读者：TradeDate=当日轨迹查询与保留窗口；Subject=完成判定与去重判定；
// Outcome=调度器 shouldSkip 与 MCP/selfcheck 的唯一判据；Detail=失败时给人看的那一句；
// At=排序与冷却判定。不存尝试次数、耗时、产出物明细 —— 那些是过程，不是结果。
// 唯一的产出物明细是 screen:topn 的候选快照，见 TraceScreenTopN。
type RunTrace struct {
	ID        int64  `db:"id"`
	TradeDate string `db:"trade_date"`
	Subject   string `db:"subject"`
	Outcome   string `db:"outcome"`
	Detail    string `db:"detail"`
	At        string `db:"at"`
}

// Subject 构造函数：subject 是 run_trace 的查找键（完成判定、冷却、去重、回答缓存都按它查），
// 集中在这里拼，避免各调用方手拼前缀拼错后静默写出查不到的行。
func TraceJob(name string) string              { return "job:" + name }
func TraceMail(typ MailType) string            { return "mail:" + string(typ) }
func TraceAlert(code string) string            { return "alert:" + code }
func TraceLLM(tsCode, promptKey string) string { return "llm:" + tsCode + ":" + promptKey }

// TraceScreenTopN 每日候选快照的 subject（一天一行，重跑覆盖）。
// 这是"选股过程不落库"的唯一例外：归因需要当时 TopN 的 score/factors 才能
// 回答"高分候选后来是否真的更好"，而决策留痕只有裁决、没有候选截面。
func TraceScreenTopN() string { return "screen:topn" }

// TracePortfolioSnapshot 每日组合快照的 subject（一天一行，重跑覆盖）。
// M5 的组合 5/10/20 日涨跌只从这些快照现算；不建资产曲线表、不加邮件通道。
func TracePortfolioSnapshot() string { return "portfolio:snapshot" }

// PortfolioSnapshot 每日组合快照（run_trace.detail 的 JSON 载荷）。
// 资产为当日收盘口径；指数收盘用于计算相对 000300 的超额。
type PortfolioSnapshot struct {
	TradeDate      string `json:"trade_date"`
	TotalAssetFen  int64  `json:"total_asset_fen"`
	CashFen        int64  `json:"cash_fen"`
	MarketValueFen int64  `json:"market_value_fen"`
	PositionCount  int    `json:"position_count"`
	IndexCloseFen  int64  `json:"index_close_fen"` // 000300.SH 当日收盘（分）；缺失为 0
}

// ScreenSnapshot 每日候选快照（run_trace.detail 的 JSON 载荷）。
// 只存归因用得到的字段：代码、评分、因子、行业与当日资金口径；
// 不存理由/估值明细——那些在日志与 LLM 留痕里，重复存会撑大轨迹表。
//
// 新增字段一律**追加在末尾且带 omitempty**：JSON 的键序跟随结构体声明序，插入中间会让
// 同一天的 detail 逐字节漂移（归因与逐日 diff 都在比这句），omitempty 则保证开关关闭时
// 载荷与本字段出现前完全相同。
type ScreenSnapshot struct {
	TradeDate     string              `json:"trade_date"`
	TotalAssetFen int64               `json:"total_asset_fen"`
	SlotFen       int64               `json:"slot_fen"` // 当晚生效的单票上限（弱势档为收缩后的值）
	Candidates    []CandidateSnapshot `json:"candidates"`
	// SectorShadowBrief B2 板块影子清单摘要（screen.sector_shadow=true 且当日未关闸时才有内容）。
	// 独立字段、不参与任何决策与既有 candidates 的渲染；关闭开关时为空串 ⇒ 不写出该键。
	SectorShadowBrief string `json:"sector_shadow_brief,omitempty"`
	// LimitBrief 阶段1 涨跌停影子摘要（signal.LimitBrief 产出，只对当日候选做可成交性判定）。
	// 与上一个字段不同，它**没有开关**：无条件观测 ⇒ 算过就必是非空串（0 拦截也是「涨跌停影子
	// 0/候选 M 只」那句），所以这个键缺失只可能来自还没接线的旧二进制，不代表「当日 0 拦截」。
	// 空串在这里只用于接线前的旧数据回放，接线批（11-24）之后不应再出现。
	LimitBrief string `json:"limit_brief,omitempty"`
	// FundBrief 阶段2 财务因子影子摘要（screener.FinaBrief 产出，只对当日个股候选做 PIT 观测）。
	// 三态：未观测（未接线/旧二进制/当日无个股候选）⇒ 键不出现；观测过 ⇒ 恒非空，
	// 全 unknown 也写「财务影子 0/N 有值」，与「没算过」在数据面上可区分。
	// 与 limit_brief 同一纪律：纯观测，不改候选与任何决策。
	FundBrief string `json:"fund_brief,omitempty"`
	// FundRankBrief 财务影子排名的摘要（screener.FundRank.Brief 产出，阶段3 影子打分）。
	// 三态与 fund_brief 同款：未观测 ⇒ 键不出现；观测过 ⇒ 恒非空（可评分 0 只也写
	// 「财务影子排名 可评分 0/N…」）。排名口径 ex-ante 预注册、观察期不改：
	// 三项齐全才参与（complete-case）、单指标日内百分位等权平均、同分按 ts_code 升序。
	// 纯观测：候选、评分与指令单不受影响；排名可由 candidates 的 fund 字段按同一公式重算。
	FundRankBrief string `json:"fund_rank_brief,omitempty"`
}

// CandidateSnapshot 单只候选的快照。
type CandidateSnapshot struct {
	TsCode    string  `json:"ts_code"`
	Name      string  `json:"name"`
	Industry  string  `json:"industry"`
	Kind      string  `json:"kind"` // 历史字段：ETF 裁撤后恒为空串；无 omitempty，删字段会让历史载荷键序漂移
	Rank      int     `json:"rank"`
	PoolSize  int     `json:"pool_size"`
	Score     float64 `json:"score"`
	Momentum  float64 `json:"momentum"`
	Value     float64 `json:"value"`
	LowVol    float64 `json:"low_vol"`
	Liquidity float64 `json:"liquidity"`
	CloseFen  int64   `json:"close_fen"`
	Mom       float64 `json:"mom"`
	SectorMom float64 `json:"sector_mom"`
	// Fund 阶段2 财务因子影子的 point-in-time 快照：只取公告日 <= 当日的最新一期。
	// nil = 该票当日不可得（未观测/无公告/取数失败），不得写成 0 值记录把 unknown 压成已知。
	Fund *FinaRecord `json:"fund,omitempty"`
}

// FinaRecord 一只票在某个时点（asOf）可见的最新一期财务指标（point-in-time 口径）。
//
// 取数硬约束（组长 2026-11-18 阶段2 派工）：以公告日 ann_date 判定"当时可得"，
// 禁止拿报告期 end_date 冒充；缺失一律保持 nil（unknown），不得记 0——Tushare 对
// 不适用的指标（如银行无毛利率）返回 null，而 0 是一个真实的数值，两者必须可分。
// 三个指标沿用 fina_indicator 的原始百分数口径：ROE=净资产收益率%、GPM=毛利率%、
// OrYoy=营业收入同比增长率%。
type FinaRecord struct {
	AnnDate string   `json:"ann_date"`         // 公告日 YYYYMMDD（PIT 的可得时点）
	EndDate string   `json:"end_date"`         // 报告期 YYYYMMDD
	ROE     *float64 `json:"roe,omitempty"`    // 净资产收益率（%）
	GPM     *float64 `json:"gpm,omitempty"`    // 毛利率（%）
	OrYoy   *float64 `json:"or_yoy,omitempty"` // 营业收入同比（%）
}

// LLMCall 一条 prompt 对一只票的回答，存成一整行 run_trace（见 store.LLMRepo）：
// Subject=TraceLLM(标的,prompt_key)、Outcome=Status、Detail=其余字段序列化。
//
// 读者是决策链自己 —— 重跑当日先查这一行，ok 就直接复用，不再花第二次钱；
// Status 只有 TraceOK / TraceFail：失败行不算缓存命中，当天重跑会重试它，
// 否则一次网络抖动就把这只票当天锁死。
// Verdict 按 prompt 取值：证据行 positive / neutral / negative / unknown，
// 决策行（prompt_key='decision'）buy / skip。
type LLMCall struct {
	TradeDate  string
	TsCode     string
	PromptKey  string
	Verdict    string
	Confidence float64
	WeightPct  float64 // 仅决策行：模型批的仓位比例（占总资产）
	Rationale  string
	Status     string // = run_trace.outcome
	Error      string
	CreatedAt  string // = run_trace.at
}
