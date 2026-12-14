package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"jingzhe-trader/internal/dataloader"
	"jingzhe-trader/internal/model"
	"jingzhe-trader/internal/observability"
	"jingzhe-trader/internal/risk"
	"jingzhe-trader/internal/screener"
	"jingzhe-trader/internal/signal"
	"jingzhe-trader/internal/store"
	"jingzhe-trader/internal/ticket"
)

// MarketGateOf 由配置构建大盘门槛口径（组合根与 CLI 手工试跑共用，同一份判据）。
// 只走 ConfigReader 的字符串读取：解析失败的坏值在装配期被启动自检拦下（malformed），
// 这里兜底的默认值是给"键缺失的旧库"用的——窗口越界同样按深度上限钳回，
// 宁可按默认深度算，也不让非法窗口把整条链炸在运行中。
func MarketGateOf(cfg ConfigReader) store.MarketGate {
	w, err := strconv.Atoi(strings.TrimSpace(cfg.GetString("screen.gate_ma_window")))
	if err != nil || w < 1 || w > store.MarketMAWindow {
		w = store.MarketMAWindow
	}
	enabled, err := strconv.ParseBool(strings.TrimSpace(cfg.GetString("screen.gate_enabled")))
	if err != nil {
		enabled = true
	}
	// 转强防抖天数（定参④）。**显式配置的 0/1 必须尊重**——那是"只看当日收盘"的历史
	// 口径回退开关（组长定参要求可回退）；只有读不出来或负值才兜底成默认档，
	// 上限钳到装配期同一个数，防的是"一个手滑的大数把转强永远锁死"。
	cd, err := strconv.Atoi(strings.TrimSpace(cfg.GetString("screen.gate_confirm_days")))
	if err != nil || cd < 0 {
		cd = gateConfirmDaysFallback
	}
	if cd > gateConfirmDaysMax {
		cd = gateConfirmDaysMax
	}
	return store.MarketGate{Enabled: enabled, Window: w, ConfirmDays: cd}
}

// 转强防抖天数的兜底与上限。fallback 与 config KeySpec 的 screen.gate_confirm_days
// 默认值同值（生产路径由 config.Load 物化，这里只服务局部构造的 Config：测试与 CLI 片段）；
// 上限与装配期校验（app.validateEnums）一致，防的是"一个手滑的大数把转强永远锁死"。
const (
	gateConfirmDaysFallback = 3
	gateConfirmDaysMax      = 10
)

// RankOutPolicyOf 卖出规则 4 的最小持有期口径（signal.rank_out_min_hold_days）。
// 读法与 MarketGateOf 一致：键缺失的旧库或坏值回落到"无保护"的旧口径——
// 保护是新行为，回落必须朝旧行为一侧倒，不能拿解析失败当"恰好也配了 10 天"。
func RankOutPolicyOf(cfg ConfigReader) signal.RankOutPolicy {
	n, err := strconv.Atoi(strings.TrimSpace(cfg.GetString("signal.rank_out_min_hold_days")))
	if err != nil || n < 0 {
		n = 0
	}
	return signal.RankOutPolicy{MinHoldDays: n}
}

// WeakExitPolicyOf 弱势期减仓口径（signal.weak_exit_*）。
//
// 与 MarketGateOf 同一条兜底纪律：键缺失/坏值回落到 KeySpec 默认档，装配期
// validateEnums 已把非法配置拦在启动之外；这里只服务"旧库没有新键"的场景。
// 组合根与 CLI 手工试跑共用这一份，手工复现不会与到点自动跑出两个口径。
func WeakExitPolicyOf(cfg ConfigReader) signal.WeakExitPolicy {
	enabled, err := strconv.ParseBool(strings.TrimSpace(cfg.GetString("signal.weak_exit_enabled")))
	if err != nil {
		enabled = true
	}
	drop, err := strconv.ParseFloat(strings.TrimSpace(cfg.GetString("signal.weak_exit_drop_pct")), 64)
	if err != nil || drop <= 0 || drop > 0.2 {
		drop = 0.03
	}
	reduce, err := strconv.ParseFloat(strings.TrimSpace(cfg.GetString("signal.weak_exit_reduce_pct")), 64)
	if err != nil || reduce <= 0 || reduce >= 1 {
		reduce = 0.5
	}
	return signal.WeakExitPolicy{Enabled: enabled, DropPct: drop, ReducePct: reduce}
}

// eveningPipeline 收盘后整链大方法：一条顺序流水线，任一步失败即整链失败（落 run_trace outcome=fail）。
//
// ① 行情同步 → ② 新鲜度门禁 → ③ 选股漏斗 → ④ 买卖决策 → ⑤ 写待买卖表。
// 只有 ①⑤ 写库：行情是缓存、指令单是结果；③④ 的中间产物全部在内存里传递，
// 每级进出计数写日志。
func eveningPipeline(ctx context.Context, rc *observability.RunCtx, d Deps) error {
	date := rc.TradeDate()
	if err := syncTodayBars(ctx, rc, d, date); err != nil {
		return fmt.Errorf("① 行情同步: %w", err)
	}
	if err := gateFreshness(ctx, d, date); err != nil {
		d.raiseU(rc, "DATA_STALE", "数据不新鲜，当日不出指令", err.Error())
		return fmt.Errorf("② 新鲜度门禁: %w", err)
	}
	rp, err := d.RiskParams(ctx, date)
	if err != nil {
		return fmt.Errorf("读取生效风控参数失败: %w", err)
	}
	// 收盘后先用当日收盘抬升持仓期间高点：这是移动止盈回撤基准的兜底更新
	// （盘中扫描每 5 分钟也抬一次；网络/行情缺失导致盘中没跑成时，这里补上）。
	if err := raiseHighWatermarks(ctx, d, date); err != nil {
		return fmt.Errorf("更新持仓期间高点: %w", err)
	}
	caps := WeakCapsOf(d.Config)
	rep, watch, budget, rp, err := screenCandidates(ctx, rc, d, date, rp, caps)
	if err != nil {
		return fmt.Errorf("③ 选股: %w", err)
	}
	cands := rep.Candidates
	// 弱势试探留痕：门槛被人为关闭（gate_enabled=false）且大盘仍弱势时，风控已在
	// ScreenBudget 里按同一份 caps 收缩到试探档，漏斗与决策链共用同一条单票上限线
	// （不收紧的话，"放开闸门"与"满仓接飞刀"是同一件事）。这里只负责让判定可归因。
	if budget.WeakRegime {
		note := fmt.Sprintf("%s；试探风控收紧：总仓≤%.0f%% 单票≤%.0f%%",
			budget.WeakNote, caps.TotalPct*100, caps.SinglePct*100)
		rc.Degrade("WEAK_REGIME", note)
		d.raiseWeakTrace(ctx, date, note)
		observability.S().Infow("弱势试探模式", "date", date, "note", note)
	}
	// 候选代码清单只建一次：涨跌停影子与财务影子都按候选原序对齐（摘要列的前 N 只
	// 就是漏斗前 N 只，彼此可比）。
	codes := make([]string, 0, len(cands))
	for _, c := range cands {
		codes = append(codes, c.TsCode)
	}
	// 阶段1 涨跌停影子（无条件观测，无开关）：当日封板价格截面只读一次，供下面两处共用——
	// 当日候选的收盘触板判定进快照载荷，上一交易日影子单的次日回收只出日志。
	//
	// 读失败就让两处一起缺席，并在日志里具名：拿空 map 继续会把"截面没读到"写成
	// N 只 no_row（交易所没供数），归因当场作废。缺席形态此时只有一行 WARN 可追。
	limitRows, limitRowsErr := d.Store.MarketRepo().LimitRowsFor(ctx, date)
	if limitRowsErr != nil {
		observability.S().Warnw("涨跌停影子当日截面读取失败，limit_brief 与 T+1 回收本日缺席（纯观测，不断链）",
			"date", date, "err", limitRowsErr.Error())
	}
	var limitBrief string
	if limitRowsErr == nil {
		// 键必须原样带后缀（map 键是 daily_bar.ts_code）：裁掉后缀全表都会记 no_row。
		// 顺序必须跟 cands 原序：摘要列的前 N 只就是漏斗前 N 只，这样才和板块影子可比。
		limitBrief = signal.LimitBrief(codes, signal.LimitDays(limitRows))
	}
	// 阶段2 财务因子影子（无条件观测，无开关）：只观测个股候选的 PIT 财务指标，只留痕。
	//
	// 只取 Kind=="" 的个股：ETF 没有财务指标口径，计进分母会把"不适用"混成 unknown。
	// d.Dataloader 为 nil 只发生在测试里（组合根恒注入）⇒ 不观测、载荷不写 fund 键，
	// 既有载荷形状逐字节不变。取数失败不打断整链（与 limit 观测同一纪律），
	// 缺口只数进摘要（failed），让"取数挂了"与"这批票都没公告"可区分。
	var fundObs *dataloader.FinaObservation
	if d.Dataloader != nil {
		stockCodes := make([]string, 0, len(codes))
		for _, c := range cands {
			if c.Kind == "" {
				stockCodes = append(stockCodes, c.TsCode)
			}
		}
		if len(stockCodes) > 0 {
			var ferr error
			fundObs, ferr = d.Dataloader.LatestFina(ctx, stockCodes, date)
			if ferr != nil {
				observability.S().Warnw("财务影子观测取数有缺口（纯观测，不断链）",
					"date", date, "err", ferr.Error())
			}
		}
	}
	// 候选快照先于决策落库：LLM 评审失败时当日仍然要有"当时选出了谁、评分多少"，
	// 否则归因只剩失败留痕，无法区分"没选出来"与"选了但没批"。
	//
	// 板块影子摘要与快照同批落库而不是另起一行：screen:topn 是"当日选股侧到底看见了什么"
	// 的唯一每日留痕点（每天必写、重跑覆盖、归因与 get_logs 都读它），另开一行就会出现
	// 第二个选股留痕点，两个口径迟早漂移。摘要本身在开关关闭时恒为空串 ⇒ 载荷不写该键。
	if err := writeScreenSnapshot(ctx, d, date, cands, rp, rep.SectorShadowBrief(), fundObs, limitBrief); err != nil {
		observability.S().Warnw("候选快照落库失败，当日归因将缺少成分",
			"date", date, "candidates", len(cands), "err", err.Error())
		rc.Degrade("SCREEN_SNAPSHOT_FAILED", "候选快照落库失败："+err.Error())
	}
	if limitRowsErr == nil {
		if err := recoverT1Shadow(ctx, d, date, limitRows); err != nil {
			observability.S().Warnw("T+1 影子回收未完成（纯观测，不断链）", "date", date, "err", err.Error())
		}
	}
	if limitRowsErr == nil {
		// 阶段3：财务影子排名的 T+1/T+5 回收。出场价与 T1回收 同源（当日 raw_close 截面），
		// 读失败时二者一起缺席，不发生"一边有回收一边没有"的半套口径。
		if err := recoverFundShadow(ctx, d, date, limitRows); err != nil {
			observability.S().Warnw("财务影子前瞻回收未完成（纯观测，不断链）", "date", date, "err", err.Error())
		}
	}
	if err := buildTickets(ctx, rc, d, date, cands, watch, rp); err != nil {
		return fmt.Errorf("④ 买卖决策: %w", err)
	}
	return nil
}

// recoverT1Shadow 用当日实际行情回收"上一交易日 TopN 影子单"，一次运行只出一行日志。
//
// 阶段1 纯观测（组长 20261124 派工 3-b）：不落库、不进 screen:topn 载荷、不加 subject、
// 不加配置键 —— 回收结论每天用当日数据现算，没有需要持久化的状态。
//
// 回收对象刻意取上一交易日的候选清单并按买向判：limit_brief 当日答的是"收盘那一刻买不买得到"，
// 这里答的是"次日真下单买不买得到"，同一批对象两问才可比（卖向影子是持仓单，不在本阶段范围）。
//
// "上一交易日"不自己算日历：取 trade_date < 当日 的最近一行快照，周末与节假日自然落到对的日子上，
// 而且那一行自带 trade_date，不必再查 trade_cal。
func recoverT1Shadow(ctx context.Context, d Deps, date string, todayLimits map[string]store.LimitRow) error {
	before, err := prevCalendarDate(date)
	if err != nil {
		return err
	}
	tr, ok, err := d.Store.TraceRepo().LatestBySubject(ctx, model.TraceScreenTopN(), before)
	if err != nil {
		return err
	}
	var snap model.ScreenSnapshot
	if ok && tr.Detail != "" {
		if err := json.Unmarshal([]byte(tr.Detail), &snap); err != nil {
			return fmt.Errorf("解析 %s 候选快照失败: %w", tr.TradeDate, err)
		}
	}
	prevDate := ""
	if ok {
		prevDate = tr.TradeDate
	}
	codes := make([]string, 0, len(snap.Candidates))
	for _, c := range snap.Candidates {
		codes = append(codes, c.TsCode)
	}
	bars, err := d.Store.MarketRepo().BarQuotesFor(ctx, date, codes)
	if err != nil {
		return err
	}
	var n, fillable, sealed, anomaly int
	var retSum float64
	for _, code := range codes {
		n++
		// 两张 map 都是缺失键 map：没键就是没这行/没这个档，交给 RecoverT1 落 unknown，
		// 不在这里填 0 冒充有效价（signal 侧注释已写明零值会被读成"0 元"）。
		// 五列三态与 raw_close 同日、同一次管线取（日期错配会静默把一字日读成可成交）。
		q := signal.T1Quote{}
		if b, ok := bars[code]; ok {
			q.Open, q.High, q.Low = fenOf(b.Open), fenOf(b.High), fenOf(b.Low)
		}
		if l, ok := todayLimits[code]; ok {
			q.RawClose = l.RawClose
			q.Up, q.Down = fenOf(l.UpLimit), fenOf(l.DownLimit)
		}
		out := signal.RecoverT1(model.DirBuy, q)
		if out.Fillable {
			fillable++
			retSum += out.RetPct
		}
		if out.Reason == signal.ReasonSealed {
			sealed++
		}
		if out.Anomaly {
			anomaly++
		}
	}
	// 平均收益只对有成交基准的（fillable）求：未回收成的没有 Entry，把 0 计入会稀释真实档。
	avgRetPct := 0.0
	if fillable > 0 {
		avgRetPct = retSum / float64(fillable)
	}
	observability.S().Infow("T1回收", "prev_date", prevDate, "n", n, "fillable", fillable,
		"sealed", sealed, "anomaly", anomaly, "avg_ret_pct", avgRetPct)
	return nil
}

// ===================== 阶段3 财务影子排名的前瞻回收（T+1/T+5）=====================

// fundRecoverLags 回收的两个前瞻窗口（**有快照的交易日**计数，见 recoverFundShadow）。
var fundRecoverLags = []int{1, 5}

// fundRecoverLookbackDays 回看自然日数：覆盖 5 个交易日 + 周末/长假余量。
const fundRecoverLookbackDays = 20

// fundShadowStat 单个前瞻窗口的回收结论（纯计算产物，日志行由调用方打）。
type fundShadowStat struct {
	Lag          int
	SnapDate     string // 回看窗内快照数不足 lag 时为空串
	Candidates   int
	Participants int
	K            int
	ShadowN      int     // 影子集合里有价可回收的只数
	FunnelN      int     // 漏斗集合里有价可回收的只数
	ShadowRetPct float64 // 等权平均理论收益（百分数，raw_close 口径）
	FunnelRetPct float64
	DiffPct      float64
}

// recoverFundShadow T+1/T+5 财务影子排名回收：对历史快照重算影子排名，
// 用 raw_close 口径算等权理论收益，与漏斗前 K 只对比，只出日志不落库。
//
// 纯观测（与 T1回收 同一纪律）：不加 subject、不进载荷、不落库、不加配置键。
// 回收对象取「严格早于当日的第 N 个 screen:topn 快照」——按有快照的交易日计数
// （缺快照日不占位、不按自然日倒推）；影子排名用载荷里的 fund 字段按预注册公式
// 重算，观察日与回收日同一口径。入场价=快照日 raw_close、出场价=当日 raw_close：
// 两端同口径、同一张 daily_bar，不用前复权 close（跨日因子漂移会把收益算歪）。
// 任一端缺价（停牌/未同步）的票不参与均值只计数；n=0 时收益记 0（计数让 0 可判读）。
// 理论收益不含费用与滑点：本阶段只比排名质量，费用判据按"现算 + 滑点单列"另行处理。
func recoverFundShadow(ctx context.Context, d Deps, date string, todayLimits map[string]store.LimitRow) error {
	stats, firstErr := fundShadowStats(ctx, d, date, todayLimits)
	for _, s := range stats {
		observability.S().Infow("财务影子回收", "lag", s.Lag, "snap_date", s.SnapDate,
			"candidates", s.Candidates, "participants", s.Participants, "k", s.K,
			"shadow_n", s.ShadowN, "funnel_n", s.FunnelN,
			"shadow_ret_pct", s.ShadowRetPct, "funnel_ret_pct", s.FunnelRetPct, "diff_pct", s.DiffPct)
	}
	return firstErr
}

// fundShadowStats 回收的计算段（与日志分离，便于用例直接断言数值）。
func fundShadowStats(ctx context.Context, d Deps, date string, todayLimits map[string]store.LimitRow) ([]fundShadowStat, error) {
	from, err := shiftYMD(date, -fundRecoverLookbackDays)
	if err != nil {
		return nil, err
	}
	to, err := shiftYMD(date, -1)
	if err != nil {
		return nil, err
	}
	snaps, err := d.Store.TraceRepo().ListScreenTopN(ctx, from, to)
	if err != nil {
		return nil, err
	}
	dates := make([]string, 0, len(snaps))
	for dt := range snaps {
		dates = append(dates, dt)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dates)))
	stats := make([]fundShadowStat, 0, len(fundRecoverLags))
	var firstErr error
	for _, lag := range fundRecoverLags {
		stat := fundShadowStat{Lag: lag}
		if lag <= len(dates) {
			sd := dates[lag-1]
			stat.SnapDate = sd
			entry, err := d.Store.MarketRepo().LimitRowsFor(ctx, sd)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
			} else {
				stat = fundShadowOne(snaps[sd], sd, lag, entry, todayLimits)
			}
		}
		stats = append(stats, stat)
	}
	return stats, firstErr
}

// fundShadowOne 单个快照的回收核算：影子前 K vs 漏斗前 K（候选载荷原序）。
// 可评分不足 2 只时不出对比（K=0，两集合都为空，n=0 可判读）。
func fundShadowOne(snap model.ScreenSnapshot, snapDate string, lag int,
	entry, exit map[string]store.LimitRow) fundShadowStat {
	stat := fundShadowStat{Lag: lag, SnapDate: snapDate, Candidates: len(snap.Candidates)}
	rank := screener.RankSnapshotFunds(snap.Candidates)
	stat.Participants = rank.Participants
	if rank.Participants < 2 {
		return stat
	}
	stat.K = rank.K
	shadow := make([]string, 0, rank.K)
	for _, it := range rank.Top {
		shadow = append(shadow, it.Code)
	}
	funnel := make([]string, 0, rank.K)
	for i := 0; i < rank.K && i < len(snap.Candidates); i++ {
		funnel = append(funnel, snap.Candidates[i].TsCode)
	}
	stat.ShadowN, stat.ShadowRetPct = rawReturnAvg(shadow, entry, exit)
	stat.FunnelN, stat.FunnelRetPct = rawReturnAvg(funnel, entry, exit)
	stat.DiffPct = stat.ShadowRetPct - stat.FunnelRetPct
	return stat
}

// rawReturnAvg 等权平均理论收益（百分数）：任一端缺价（无行或 raw_close<=0）的票
// 不参与均值，只落出 n——"n=0"是唯一能说明 0 收益来自没样本的字段。
func rawReturnAvg(codes []string, entry, exit map[string]store.LimitRow) (int, float64) {
	var n int
	var sum float64
	for _, code := range codes {
		e, okE := entry[code]
		x, okX := exit[code]
		if !okE || !okX || e.RawClose <= 0 || x.RawClose <= 0 {
			continue
		}
		sum += (float64(x.RawClose) - float64(e.RawClose)) / float64(e.RawClose) * 100
		n++
	}
	if n == 0 {
		return 0, 0
	}
	return n, sum / float64(n)
}

// shiftYMD 日期加减自然日（YYYYMMDD）。
func shiftYMD(date string, days int) (string, error) {
	t, err := time.Parse("20060102", date)
	if err != nil {
		return "", fmt.Errorf("日期 %s 不是 YYYYMMDD: %w", date, err)
	}
	return t.AddDate(0, 0, days).Format("20060102"), nil
}

// fenOf 把 store 读法的三态指针（nil=库里 NULL=unknown）收成 signal 侧的零值表示。
//
// 塌成 0 这件事只能发生在**消费侧边界**，不能提前发生在上层，否则库里"NULL"与"0 元"就分不开了：
// store 一路给的是 *model.Fen（BarQuote/LimitRow 同口径），signal 的 T1Quote/LimitDay 用 0 表示
// "没有这个档位"（与 signal 自己的 fenOrZero 同一约定），这一行就是两个约定唯一的接缝。
func fenOf(v *model.Fen) model.Fen {
	if v == nil {
		return 0
	}
	return *v
}

// prevCalendarDate 当日往前一个自然日。只要"严格早于当日"这个边界，真正的上一交易日
// 由 LatestBySubject 的 trade_date DESC 取行决定，所以这里不需要交易日判据。
func prevCalendarDate(date string) (string, error) {
	t, err := time.Parse("20060102", date)
	if err != nil {
		return "", fmt.Errorf("日期 %s 不是 YYYYMMDD: %w", date, err)
	}
	return t.AddDate(0, 0, -1).Format("20060102"), nil
}

// writeScreenSnapshot 把进入决策链的整批候选写成 screen:topn 一行。
//
// 只写归因需要的字段：代码、评分、因子、行业、收盘价与当晚资金口径。
// 失败不阻断交易（诊断缺行不能反过来让当日无单），但必须降级留痕。
//
// sectorShadowBrief 是 B2 板块影子摘要（report 未开启该观测时为空串）：走载荷末尾的
// omitempty 独立字段，既不动 candidates 里的任何既有键，也不动键序 ⇒ 关闭观测的日子
// detail 与本参数出现前逐字节相同，逐日 diff 仍然可比。
//
// limitBrief 是阶段1 涨跌停影子摘要（signal.LimitBrief 产出）。与上一个参数不同，它**没有开关**：
// 正常跑完必为非空串（当日 0 触板也是"涨跌停影子 0/候选 M 只"那句），所以键缺席只有两个来源——
// 写这行的二进制没接线，或当日截面读失败（调用点已具名 WARN）。空串只用于旧数据回放与读失败日。
// writeScreenSnapshot 落当日候选快照。funds 是财务影子的观测结果（阶段2/3，纯观测）：
// nil = 未观测（无个股候选 / Dataloader 缺席），此时载荷不写任何 fund 键、与旧形状逐字节相同；
// 非 nil = 观测过，恒写 fund_brief 与 fund_rank_brief 两句（0/N 也写），与「没算过」在数据面上可分。
// 两个键按此序追加在载荷末尾：接力重建（去掉尾部键后与未观测载荷逐字节相同）是验收硬项。
// limitBrief 必须留在参数末位：接线锁（pipeline_limit_brief_wiring_test.go）按最后一个实参认它。
func writeScreenSnapshot(ctx context.Context, d Deps, date string, cands []model.Candidate, rp risk.RiskParams,
	sectorShadowBrief string, funds *dataloader.FinaObservation, limitBrief string) error {
	snap := model.ScreenSnapshot{
		TradeDate:     date,
		TotalAssetFen: int64(rp.TotalAsset),
		SlotFen:       int64(rp.SingleCapFen()),
		Candidates:    make([]model.CandidateSnapshot, 0, len(cands)),

		SectorShadowBrief: sectorShadowBrief,
		LimitBrief:        limitBrief,
	}
	var fundRank screener.FundRank
	if funds != nil {
		codes := candidateCodes(cands)
		snap.FundBrief = screener.FinaBrief(codes, funds.ByCode, funds.Failed)
		// 阶段3 影子打分排名：与 fund_brief 同一份观测、同一份候选原序，只附加不改动。
		fundRank = screener.RankFunds(codes, funds.ByCode, funds.Failed)
		snap.FundRankBrief = fundRank.Brief()
	}
	for _, c := range cands {
		cs := model.CandidateSnapshot{
			TsCode: c.TsCode, Name: c.Name, Industry: c.Industry, Kind: c.Kind,
			Rank: c.Rank, PoolSize: c.PoolSize, Score: c.Score,
			Momentum: c.Factors.Momentum, Value: c.Factors.Value,
			LowVol: c.Factors.LowVol, Liquidity: c.Factors.Liquidity,
			CloseFen: int64(c.Close), Mom: c.Mom, SectorMom: c.SectorMom,
		}
		if funds != nil {
			if rec, ok := funds.ByCode[c.TsCode]; ok {
				// 只写取到的记录：缺键 = 该票当日不可得，宁缺勿写零值（unknown 不得压成已知）。
				cs.Fund = &rec
			}
		}
		snap.Candidates = append(snap.Candidates, cs)
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return fmt.Errorf("序列化候选快照失败: %w", err)
	}
	if err := d.Store.TraceRepo().Write(ctx, model.RunTrace{
		TradeDate: date, Subject: model.TraceScreenTopN(), Outcome: model.TraceOK,
		Detail: string(raw), At: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		return err
	}
	if funds != nil {
		// 影子排名的一次一行日志：与载荷同一份计算结果，不重新算第二遍（两处口径会漂移）。
		top := make([]string, 0, len(fundRank.Top))
		for _, it := range fundRank.Top {
			top = append(top, it.Code)
		}
		observability.S().Infow("财务影子排名", "date", date,
			"participants", fundRank.Participants, "partial", fundRank.Partial,
			"unknown", fundRank.Unknown, "failed", fundRank.Failed,
			"k", fundRank.K, "overlap", fundRank.Overlap, "shadow_top", strings.Join(top, ","))
	}
	return nil
}

// candidateCodes 候选原序的代码清单（摘要与影子排名共用同一份顺序，不各建一份）。
func candidateCodes(cands []model.Candidate) []string {
	codes := make([]string, 0, len(cands))
	for _, c := range cands {
		codes = append(codes, c.TsCode)
	}
	return codes
}

// raiseHighWatermarks 用当日收盘价抬升每个持仓的期间最高价（只升不降）。
//
// 移动止盈的回撤基准就是这个列，而它此前只在买入成交时写入 —— 不补这一手，
// "自高点回撤"永远从买入价起算，移动止盈形同虚设。
func raiseHighWatermarks(ctx context.Context, d Deps, date string) error {
	pos, err := d.Store.TradeRepo().ListPositions(ctx)
	if err != nil {
		return fmt.Errorf("读取持仓失败: %w", err)
	}
	for _, p := range pos {
		if p.TotalQty <= 0 {
			continue
		}
		bar, err := d.Store.ScreenRepo().LatestBarAt(ctx, p.TsCode, date)
		if err != nil {
			// 无日线由 Assets 按成本价回退并留痕；这里不能把整条收盘流水线掐掉。
			if errors.Is(err, sql.ErrNoRows) {
				observability.S().Warnw("持仓无可用日线，跳过期间高点更新",
					"ts_code", p.TsCode, "date", date)
				continue
			}
			return fmt.Errorf("读取持仓 %s 收盘价失败: %w", p.TsCode, err)
		}
		if err := d.Store.TradeRepo().RaiseHighPrice(ctx, p.TsCode, bar.RawClose); err != nil {
			return err
		}
	}
	return nil
}

// syncTodayBars 刷新在市股票清单 + 拉取当日行情，并把选股窗口内的缺口一并补齐。
//
// 回补天数由选股器给出（它是最深消费者）：以前固定回补 10 天而因子窗口要 20 根，
// 新库永远凑不满窗口。每补一天 = 每个接口一次调用（返回全市场），不是逐只调用。
func syncTodayBars(ctx context.Context, rc *observability.RunCtx, d Deps, date string) error {
	// 日历必须在日线之前：SyncDaily 靠日历挑"回补哪几天"，空日历会让它算出 0 个日期，
	// 于是一行日线都不写却照样返回成功。
	if err := renewCalendar(ctx, d, date); err != nil {
		return fmt.Errorf("交易日历补齐失败: %w", err)
	}
	if err := d.Dataloader.SyncStockBasics(ctx); err != nil {
		return fmt.Errorf("股票清单同步失败: %w", err)
	}
	rc.Declare("rows", "daily_bar", -1)
	if err := d.Dataloader.SyncDaily(ctx, date, d.Screener.SyncBackDays()); err != nil {
		return err
	}
	n, err := d.Store.MarketRepo().CountBar(ctx, date)
	if err != nil {
		return fmt.Errorf("核对日线行数失败: %w", err)
	}
	rc.Actual("daily_bar", n)
	return nil
}

// gateFreshness 数据新鲜度门禁。不新鲜返回 error → 整链中止，当日不出任何指令。
//
// 这是"下游不得跑在上游之前"的唯一收口点：行情没出全时以前会让选股在旧数据上
// degraded 定稿，而调度器把 degraded 视作当日已完成，后续不再重跑。
func gateFreshness(ctx context.Context, d Deps, date string) error {
	rep, err := d.Freshness.Check(ctx, date)
	if err != nil {
		return fmt.Errorf("门禁执行失败: %w", err)
	}
	if !rep.Fresh {
		return fmt.Errorf("数据不新鲜: %s", rep.String())
	}
	return nil
}

// screenCandidates 跑选股漏斗（全程内存），返回漏斗报告（买入候选在 rep.Candidates 里）、
// 排名保留带（TopN+buffer，仅供卖出规则 4 滞回）、本轮大盘口径与**生效后的**风控参数
// （弱势收缩发生在 ScreenBudget 内，调用方拿到的 rp 与漏斗用的是同一份）。
//
// 返回整个 rep 而不是只返回候选切片，是为了给观测侧留一个取数入口（B2 板块影子摘要
// rep.SectorShadowBrief）；决策链照旧只读 rep.Candidates，rep 里的其它字段一概不参与下单。
//
// 关闸日保留带退回 nil：那是"买入停摆"的口径，卖出侧维持既有的淘汰/大盘恶化行为，
// 不让保留带改动从未生效过的路径。
func screenCandidates(ctx context.Context, rc *observability.RunCtx, d Deps, date string,
	rp risk.RiskParams, caps WeakCaps) (rep *screener.Report, watch []model.Candidate, _ screener.Budget, _ risk.RiskParams, err error) {
	budget, rp, err := ScreenBudget(ctx, d.Store, d.Ledger, date, rp, MarketGateOf(d.Config), caps)
	if err != nil {
		return nil, nil, budget, rp, err
	}
	rep, err = d.Screener.Run(ctx, date, budget)
	if err != nil {
		return nil, nil, budget, rp, err
	}
	rc.Declare("rows", "candidates", candidateExpect(rep))
	rc.Actual("candidates", len(rep.Candidates))
	// 每一级漏斗的存量都写进运行日志：期望 0，因此不会因"筛空"被判缺失。
	for _, st := range rep.Stages {
		key := "screen_" + st.Slug
		rc.Declare("rows", key, 0)
		rc.Actual(key, st.Out)
	}
	if rep.Empty {
		rc.Degrade("SCREEN_EMPTY", emptyReason(rep))
	}
	// 估值覆盖率是读侧事实：低于告警线时，PE/PB 筛选可能把"数据没同步"误判成
	// "估值不合格"。单列降级，日报里能直接看到，不必从候选数量反推。
	if rep.ValuationSparse {
		note := fmt.Sprintf("估值截面覆盖 %d/%d（%.1f%%），低于 80%% 告警线：PE/PB 筛选可能大面积误杀",
			rep.ValuationCovered, rep.ValuationTotal, rep.ValuationCoverage*100)
		rc.Degrade("VALUATION_SPARSE", note)
		observability.S().Warnw("估值截面覆盖不足", "date", date, "covered", rep.ValuationCovered,
			"total", rep.ValuationTotal, "coverage", rep.ValuationCoverage)
	}
	watch = rep.Watch
	if rep.RegimeClosed {
		// 关闸日候选为空是"整体退出"口径（规则 5 大盘恶化本就覆盖），
		// 保留带不参与——不能让缓冲把"停摆退出"变成"部分保留"。
		watch = nil
	}
	return rep, watch, budget, rp, nil
}

// candidateExpect 候选产出物的期望数量。
//
// 关闸当日候选必为 0，那是规则的结论而不是缺产出——按 -1 断言会让每个关闸日稳定
// 产出一条 ARTIFACT_MISSING，紧跟在同一句"（非故障）"后面进同一封邮件。
// 开闸时仍要求至少 1：漏斗正常执行却一只都没选出来，才是要被拦住的情况。
func candidateExpect(rep *screener.Report) int {
	if rep.RegimeClosed {
		return 0
	}
	return -1
}

// emptyReason 候选为空的人话原因：区分"大盘闸门关闭"（设计内、非故障）与
// "漏斗某级把票筛光"。日报/计划邮件直接引用这句，用户不必去翻日志。
func emptyReason(rep *screener.Report) string {
	if rep.RegimeClosed {
		return "大盘在 " + rep.RegimeMALabel() + " 下方，当日按规则关闭买入漏斗（非故障）；" + rep.ShadowBrief()
	}
	// 非关闸：报出最后一级把池子筛到 0 的环节。
	var last string
	for _, st := range rep.Stages {
		if st.Out == 0 {
			last = st.Name
			break
		}
	}
	// 整手窗口筛光是设计内结果（B1 + 组长 20261104 批复）：小账户 + 弱势档的
	// [单笔下限, 单票上限] 只有约 293 元宽，100 股步距下存在一只都下不了单的合法日子。
	// 这句必须与 screener.raiseEmptyAlert 的 partial 分级同口径，否则 trace 说"设计内"
	// 而邮件说"筛光候选"，读的人仍会当成故障。
	if n := rep.LotWindowDrops(); n > 0 {
		if last != "" {
			return "漏斗在「" + last + "」按整手窗口筛掉候选（设计内：打分样本 " + itoa(rep.ScoredTotal) +
				" 只里有 " + itoa(n) + " 只没有任何整手倍数落进 [单笔下限, 单票上限]，非数据故障，无需介入）"
		}
		return "候选 0 条（设计内：整手窗口淘汰 " + itoa(n) + " 只，非数据故障，无需介入）"
	}
	if last != "" {
		return "漏斗在「" + last + "」筛光候选（打分样本 " + itoa(rep.ScoredTotal) + " 只）"
	}
	return "候选 0 条（打分样本 " + itoa(rep.ScoredTotal) + " 只）"
}

// itoa 小整型转串（避免为一处拼接引入 strconv 依赖）。
func itoa(n int) string { return fmt.Sprintf("%d", n) }

// ScreenBudget 组装选股漏斗的资金与大盘口径：
// 单笔预算 = 可用现金 / 计划持仓数，再收口到风控单票上限；门槛开启且大盘跌破均线时当日关闭买入漏斗。
//
// 返回第二个值是**本轮生效的风控参数**：弱势判定要收缩风控，而漏斗必须和决策链用同一条
// 单票上限线，所以收缩在这里一次完成、把结果交回调用方，而不是"漏斗用旧口径选完、
// 决策链再按新口径把高价股全部否决"（那正是 20260930/20261008 的实跑形态）。
//
// 现金是这道闸门必需 inputs：拿不到就失败——那等于在最该保守的时候默认放行买入。
// 指数口径则随 gate 分两种：gate.Enabled 时读不到/算不出均线同样失败（历史行为，
// 拿不到基准就把"大盘恶化"判成"没恶化"是静默放行）；gate 关闭时指数只参与弱势
// 判定（detectWeakRegime，best-effort 永不失败），不再把数据问题升级成整链停摆——
// 那正是这次要修的故障模式。
//
// 调度器与 `jingzhe run task screen` 共用这一个实现：两边各写一套判据，
// 手工复现出的漏斗就与到点自动跑的不一致（历史上 CLI 那套把 MarketOK 写死为 true）。
func ScreenBudget(ctx context.Context, st *store.Store, led *ticket.Ledger,
	date string, rp risk.RiskParams, gate store.MarketGate, caps WeakCaps) (screener.Budget, risk.RiskParams, error) {
	b := screener.Budget{Slots: rp.MaxPositions, MAWindow: gate.Window}
	ast, err := led.Assets(ctx, date)
	if err != nil {
		return b, rp, fmt.Errorf("读取账户现金失败，可用资金筛无法判定: %w", err)
	}
	b.Cash = ast.Cash
	if !gate.Enabled {
		b.MarketOK = true
		// 门槛被人为关闭不等于大盘变好：弱势判定照常做，只是不再据此关闸，
		// 而是收缩到试探风控后让漏斗与决策链一起用它。指数读不到也算弱势——数据未知时宁缩量不满仓。
		b.WeakRegime, b.WeakNote = detectWeakRegime(ctx, st, date, gate)
		if b.WeakRegime {
			rp = risk.WeakParams(rp, caps.TotalPct, caps.SinglePct)
		}
	} else {
		idx, err := st.ScreenRepo().LatestMarketIndex(ctx, date, gate.Window)
		if err != nil {
			return b, rp, err
		}
		if idx.MA <= 0 {
			return b, rp, fmt.Errorf("大盘指数 %s 在 %s 前不足 %d 根日线，MA%d 不可算",
				store.MarketIndex, date, gate.Window, gate.Window)
		}
		b.MarketOK = idx.Close >= idx.MA
	}
	// 单票上限按生效后的 rp 算：弱势收缩在上一步已经落进 rp。
	b.CapFen = rp.SingleCapFen()
	// 单笔下限同批注入（20261104 策略 B1）：漏斗的"可用资金"这一级要判的是整手金额能否
	// 落进 [下限, 上限]，而不只是"一手买得起"。下限算式只在 risk 里有一份，这里传值
	// 而不是让 screener 再抄一遍——两处各抄就会漂移，症状是"候选进来了却被风控全斩"。
	b.MinFen = rp.MinAmountFloor()
	return b, rp, nil
}

// detectWeakRegime 门槛关闭时的大盘弱势判定（best-effort，永不返回 error）：
//
// 与闸门开启路径的判据相反是刻意的——那时"读不到指数"必须整链失败（拿不到基准
// 就把恶化判成没恶化是静默放行），而这里闸门已开、弱势只影响仓位收缩幅度，
// 数据不可用就按最保守的"弱势"处理并把这个原因写进 note 供归因。
//
// 定参④（2026-11-03）把"站上均线"与"认定转强"拆成两件事：
//   - 转弱**快**：当日收盘跌破均线立刻收缩到试探档（下面的 < 分支，一天都不等）；
//   - 转强**慢**：当日收盘站上均线还不够，要连续 gate.ConfirmDays 日都站上各自的
//     当日均线才放开常规档。单日反抽就把单票上限从 10% 放回 40%、总仓从 20% 放回 90%，
//     是本轮复盘里唯一还没被定价的风险（11-02 那根 0.0044 元的上影线已经证明一次
//     瞬时高点能把退出规则骗到位，均线侧同理）。
//
// gate.ConfirmDays ≤ 1 时退化为"只看当日"，与加防抖之前的历史口径逐字一致（回退档）。
func detectWeakRegime(ctx context.Context, st *store.Store, date string, gate store.MarketGate) (bool, string) {
	window := gate.Window
	if window < 1 || window > store.MarketMAWindow {
		window = store.MarketMAWindow
	}
	idx, err := st.ScreenRepo().LatestMarketIndex(ctx, date, window)
	if err != nil {
		return true, fmt.Sprintf("指数 %s 数据不可读（%v），按弱势降级", store.MarketIndex, err)
	}
	if idx.MA <= 0 {
		return true, fmt.Sprintf("指数 %s 在 %s 前不足 %d 根日线，均线不可算，按弱势降级", store.MarketIndex, date, window)
	}
	if idx.Close < idx.MA {
		return true, fmt.Sprintf("指数 %s 收盘在 MA%d 下方", store.MarketIndex, window)
	}
	if gate.ConfirmDays <= 1 {
		return false, "" // 回退档：站上均线即转强，历史口径
	}
	closes, err := st.ScreenRepo().MarketIndexCloses(ctx, date, window+gate.ConfirmDays-1)
	if err != nil {
		return true, fmt.Sprintf("指数 %s 转强确认序列不可读（%v），按弱势降级", store.MarketIndex, err)
	}
	strong, note := screener.ConfirmStrengthen(closes, window, gate.ConfirmDays)
	if !strong {
		return true, fmt.Sprintf("指数 %s 收盘已站上 MA%d，但转强未获连续 %d 日确认：%s",
			store.MarketIndex, window, gate.ConfirmDays, note)
	}
	return false, ""
}

// gateOffCapsOf 弱势试探的两个仓位上限（占总资产比例），读取口径与 MarketGateOf 一致：
// 键缺失或坏值回落到 risk 包的弱势默认档，越界值钳回物理熔断——本函数只可能比配置更严。
func gateOffCapsOf(cfg ConfigReader) (total, single float64) {
	total, err := strconv.ParseFloat(strings.TrimSpace(cfg.GetString("screen.gate_off_max_total_pct")), 64)
	if err != nil || total <= 0 {
		total = risk.WeakMaxTotalPctDefault
	}
	if total > risk.CircuitMaxTotalPct {
		total = risk.CircuitMaxTotalPct
	}
	single, err = strconv.ParseFloat(strings.TrimSpace(cfg.GetString("screen.gate_off_max_single_pct")), 64)
	if err != nil || single <= 0 {
		single = risk.WeakMaxSinglePctDefault
	}
	if single > risk.CircuitMaxSinglePct {
		single = risk.CircuitMaxSinglePct
	}
	return total, single
}

// WeakCaps 弱势试探的两个上限（占总资产比例），成对传递避免两个裸 float 参数搞混顺序。
type WeakCaps struct {
	TotalPct  float64
	SinglePct float64
}

// WeakCapsOf 读出弱势上限的结构化形态（判据全在 gateOffCapsOf 里，这里只做封装）。
func WeakCapsOf(cfg ConfigReader) WeakCaps {
	total, single := gateOffCapsOf(cfg)
	return WeakCaps{TotalPct: total, SinglePct: single}
}

// raiseWeakTrace 弱势判定单独落一条 alert:WEAK_REGIME 轨迹（与 alert:SCREEN_EMPTY
// 同口径的一行一事，工程 20260924 建议）：
//
// rc.Degrade 只把原因附在整条 job 行的 detail 里，试探模式跑上几周后想按日期捞
// "哪天判了弱势、为什么"，单独一行才可查。写失败不影响交易链路——诊断缺行
// 不能反过来把当日决策一起掐掉，但必须留日志，否则等于什么都没发生。
func (d Deps) raiseWeakTrace(ctx context.Context, date, detail string) {
	trace := model.RunTrace{
		TradeDate: date, Subject: model.TraceAlert("WEAK_REGIME"),
		Outcome: model.TracePartial,
		Detail:  date + " 门槛关闭且大盘弱势，进入小仓位试探模式：" + detail,
		At:      time.Now().UTC().Format(time.RFC3339),
	}
	if err := d.Store.TraceRepo().Write(ctx, trace); err != nil {
		observability.S().Errorw("写 WEAK_REGIME 轨迹失败", "date", date, "err", err.Error())
	}
}

// shouldSkipBuyReview 满仓短路判定：没有新仓名额且候选全部已持有 → 不值得花
// LLM 评审费。任一候选未持有（可能是加仓，也可能是换仓对象）都必须照常评审，
// 不能因为"持仓数满了"就把决策权跳过去——那会把加仓/换仓也一起静默取消。
func shouldSkipBuyReview(cands []model.Candidate, positions []model.Position, maxPositions int) bool {
	if len(cands) == 0 || maxPositions <= 0 {
		return false
	}
	held := make(map[string]bool, len(positions))
	count := 0
	for _, p := range positions {
		if p.TotalQty <= 0 {
			continue
		}
		held[p.TsCode] = true
		count++
	}
	if count < maxPositions {
		return false
	}
	for _, c := range cands {
		if !held[c.TsCode] {
			return false
		}
	}
	return true
}

// buildTickets 由候选与持仓生成买卖决策并写入待买卖表（drafted，等 17:00 发邮件）。
//
// 买入决策权在 LLM 评审员手里，因此 llm.enabled=false 不是"少一道终审"，而是"当日不可能有买单"——
// 这一点必须显式告警，否则人会以为流水线跑通了却什么都没买到。
func buildTickets(ctx context.Context, rc *observability.RunCtx, d Deps, date string,
	cands, watch []model.Candidate, rp risk.RiskParams) error {
	positions, err := d.Store.TradeRepo().ListPositions(ctx)
	if err != nil {
		return fmt.Errorf("读取持仓用于满仓短路判定失败: %w", err)
	}
	skipBuy := shouldSkipBuyReview(cands, positions, rp.MaxPositions)
	if !skipBuy && !d.Decider.Enabled() {
		d.raiseU(rc, "LLM_DISABLED", "买入决策未启用，当日不会有任何买单",
			"llm.enabled=false 或 api_key/model 缺失；风控参数不会替代决策者")
	}
	var rep *signal.Report
	if skipBuy {
		note := fmt.Sprintf("LLM_SKIPPED_NO_SLOT 持仓数已达上限 %d 且候选均已持有，跳过 LLM 买入评审，本轮只执行卖出规则",
			rp.MaxPositions)
		rep, err = d.Signal.GenerateWithoutBuy(ctx, date, cands, watch, rp, note)
	} else {
		rep, err = d.Signal.Generate(ctx, date, cands, watch, rp, d.Decider)
	}
	if err != nil {
		return err
	}
	if rep.BuyReviewSkipped {
		rc.Degrade("LLM_SKIPPED_NO_SLOT", fmt.Sprintf(
			"持仓已满（%d 只）且候选均已持有，跳过 LLM 买入评审，只跑卖出规则", rp.MaxPositions))
	}
	// 空 band 是"无榜"不是"跌出"：本轮规则 4 不判定，关闸日由规则 5 兜底。
	// 单独落一条降级，避免"当天没卖"与"规则没跑"在 run_trace 里看起来一样。
	if rep.RankBandEmpty {
		rc.Degrade("RANK_BAND_EMPTY", "当日无有效个股排名保留带（空池），规则4本轮不适用")
	}
	rc.Declare("rows", "pending_tickets", 0) // 期望 0：评审后决定都不买是正常结果，不是缺产出
	rc.Actual("pending_tickets", rep.Tickets)
	rc.Declare("rows", "llm_declined", 0) // 期望 0：评审否决是正常工作结果，不是缺失
	rc.Actual("llm_declined", rep.Declined)
	for _, n := range rep.Notes {
		observability.S().Infow("决策阶段提示", "date", date, "note", n)
	}
	observability.S().Infow("买卖决策完成", "date", date, "candidates", rep.Candidates,
		"approved", rep.Approved, "declined", rep.Declined, "review_failed", rep.Failed,
		"sell", rep.SellSignals, "rejected", rep.Rejected,
		"tickets", rep.Tickets, "skipped_existing", rep.Skipped)
	if rep.Failed > 0 {
		msg := fmt.Sprintf("%d 只候选评审未问出结果，明细见当日轨迹的 llm:* 失败行", rep.Failed)
		d.raiseU(rc, "LLM_FAILED", "买入评审部分失败，当日这些标的不建仓", msg)
		rc.Degrade("LLM_FAILED", msg)
	}
	if rep.Rejected > 0 && rep.Tickets == 0 && rep.Approved+rep.SellSignals > 0 {
		// 否决全部来自设计内运行期开关时，"0 买单"是当日结论而不是故障：只落降级
		// （outcome=partial，进日报「今日结论」），不占 urgent/M6 紧急通道。
		// 11-03 那次是 weak_buy_enabled=false 拒掉唯一批准的买单，照样发了 M6——
		// 紧急通道被常态产出占用，真故障来时会被告警疲劳吞掉（与 SOP 红线⑥
		// "盘中 data_fresh=false 不报警"同一类误报）。口径由组长 20261104 定。
		if gates, ok := designGateRules(rep.Rejections); ok {
			rc.Degrade("ALL_REJECTED", fmt.Sprintf(
				"否决 %d 条，全部来自设计内开关 %s（政策否决，非故障；回退键见 risk 规则名）",
				rep.Rejected, strings.Join(gates, "/")))
		} else {
			d.raiseU(rc, "ALL_REJECTED", "有决策但全被风控否决", fmt.Sprintf("否决 %d 条", rep.Rejected))
			rc.Degrade("ALL_REJECTED", fmt.Sprintf("否决 %d 条", rep.Rejected))
		}
	}
	// 有候选却 0 指令：候选非空说明漏斗正常，是"评审全否/风控全拒"这类要交代的结论。
	// 满仓短路时"没评审"是已知结论，不能再走这条降级去暗示评审过程跑过。
	// 单列一条降级让日报/计划邮件能引用（不重复：ALL_REJECTED 已覆盖"有决策被全拒"）。
	if len(cands) > 0 && rep.Tickets == 0 && rep.Rejected == 0 && !rep.BuyReviewSkipped {
		rc.Degrade("NO_TICKET_FROM_CANDIDATES",
			fmt.Sprintf("有 %d 只候选但当日 0 指令（模型否决 %d、未问出 %d）",
				len(cands), rep.Declined, rep.Failed))
	}
	return nil
}

// designGateRules 判这批否决是不是**全部**出自设计内运行期开关，返回命中的规则名。
//
// 只有 weak_buy_disabled（弱势买入闸）与 friction_gate（摩擦闸）算"政策说不买"：
// 它们是组长定参时**故意**让买入链空转的开关，每天照样被拒是预期产出。
// 其余规则名（额度上限、现金不足、一手买不起、行业上限、非法价格…）说明账户结构或
// 数据出了问题，必须仍走 urgent——宁可多报一封，不可把真故障收进静默分支。
// 空清单一律返回 false：没有否决记录就没有"全为设计内"可判，不改变原 urgent 行为。
func designGateRules(rs []signal.Rejection) ([]string, bool) {
	if len(rs) == 0 {
		return nil, false
	}
	known := [...]string{risk.RuleBuysBlocked, risk.RuleFrictionGate}
	seen := make(map[string]bool, len(rs))
	for _, r := range rs {
		hit := false
		for _, name := range known {
			if r.Rule == name {
				hit = true
				break
			}
		}
		if !hit {
			return nil, false
		}
		seen[r.Rule] = true
	}
	// 按固定顺序输出，不用 map 遍历：降级文案要可复现，测试才能断言。
	var out []string
	for _, name := range known {
		if seen[name] {
			out = append(out, name)
		}
	}
	return out, true
}
