// Package dataloader 数据接入编排（L3）：日历/日线/财务同步 + 校验 + 新鲜度门禁。
//
// 依赖方向：dataloader 依赖 store（仓储）、tushare/quote（适配层）、
// model、market、observability；不直接触网（网络只在适配层）。
package dataloader

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"
	"jingzhe-trader/internal/market"
	"jingzhe-trader/internal/model"
	"jingzhe-trader/internal/observability"
	"jingzhe-trader/internal/store"
	"jingzhe-trader/internal/tushare"
)

// SyncStockBasics 同步在市股票清单（名称/行业/上市日/ST）：1 次调用返回全市场。
//
// 板块筛与资格筛都读 stock_basic，退市与行业变更只能靠这里带上；
// 曾经它挂在财务慢路径里，那条链路删掉后本表没有任何刷新方，会永久冻结。
func (d *Dataloader) SyncStockBasics(ctx context.Context) error {
	rows, err := d.tushare.StockBasic(ctx)
	if err != nil {
		return d.alertTushare(ctx, "stock_basic", err)
	}
	rc := d.store.MarketRepo()
	for i := range rows {
		if err := rc.UpsertStockBasic(ctx, rows[i]); err != nil {
			return err
		}
	}
	observability.L().Info("股票基础信息同步完成", zap.Int("rows", len(rows)))
	return nil
}

// Dataloader 数据接入编排器。
type Dataloader struct {
	store   *store.Store
	tushare *tushare.Client
}

// New 构造数据接入器。
func New(s *store.Store, tcli *tushare.Client) *Dataloader {
	return &Dataloader{store: s, tushare: tcli}
}

// SyncCalendar 同步交易日历：只拉滚动窗（今天往前 calLookback、往后 calLookahead）。
// 全项目最深的日历回看是 20 个交易日与当季起点，未来只需 ≥60 个开市日，
// 把 1990 年以来的每一天都存下来（32,310 行）没有任何读者，还会让 TradeDateList 每次读全表。
// 跨上交所/深交所/北交所合并，避免单交易所口径缺口。
func (d *Dataloader) SyncCalendar(ctx context.Context) error {
	const (
		calLookback  = -3 * 365 // 往前 3 年（覆盖季度起点与历史复现）
		calLookahead = 2 * 365  // 往后 2 年
	)
	rc := d.store.MarketRepo()
	now := time.Now().In(market.Loc)
	from := now.AddDate(0, 0, calLookback).Format("20060102")
	to := now.AddDate(0, 0, calLookahead).Format("20060102")
	exchanges := []string{"SSE", "SZSE", "BSE"}
	total := 0
	for _, ex := range exchanges {
		rows, err := d.tushare.TradeCal(ctx, ex, from, to)
		if err != nil {
			return d.alertTushare(ctx, "trade_cal", err)
		}
		for _, r := range rows {
			if err := rc.UpsertCal(ctx, store.CalRow{CalDate: r.CalDate, IsOpen: r.IsOpen}); err != nil {
				return err
			}
		}
		total += len(rows)
	}
	trimmed, err := rc.TrimCal(ctx, from, to)
	if err != nil {
		return err
	}
	observability.L().Info("交易日历同步完成",
		zap.String("from", from), zap.String("to", to),
		zap.Int("exchanges", len(exchanges)), zap.Int("rows", total), zap.Int("trimmed_out_of_window", trimmed))

	// 前向补齐：Tushare trade_cal 只给到约 2027 年，远期为空。真实行不足未来开市日阈值时按工作日补齐。
	added, err := d.fillForwardCalendar(ctx)
	if err != nil {
		return fmt.Errorf("前向补齐交易日历失败: %w", err)
	}
	if added > 0 {
		observability.L().Info("交易日历前向补齐完成", zap.Int("added", added))
	}
	return nil
}

// fillForwardCalendar 只在真实日历余量不足时，从真实最大日期的次日起按工作日（周一~周五）
// 补齐到 forwardOpenDays 个未来开市日，并把旧的合成行（synthetic=1）整批清掉重建。
//
// 刻意不是一路造到 2099：合成行不含节假日，造得越远，把休市日误判成交易日的时间窗越长，
// 而调度与门禁只需要"未来 ≥30 个开市日"（阈值 30，这里留 2 倍余量）。
func (d *Dataloader) fillForwardCalendar(ctx context.Context) (int, error) {
	const forwardOpenDays = 60
	rc := d.store.MarketRepo()
	if _, err := rc.DeleteSyntheticCal(ctx); err != nil {
		return 0, err
	}
	today := time.Now().In(market.Loc).Format("20060102")
	future, err := rc.CountFutureTradeDays(ctx, today)
	if err != nil {
		return 0, err
	}
	need := forwardOpenDays - future
	if need <= 0 {
		return 0, nil
	}
	maxDate, err := rc.MaxCalDate(ctx)
	if err != nil {
		return 0, err
	}
	cur, perr := time.ParseInLocation("20060102", maxDate, market.Loc)
	if perr != nil {
		cur = time.Now().In(market.Loc)
	}
	added := 0
	for added < need {
		cur = cur.AddDate(0, 0, 1)
		wd := cur.Weekday()
		if wd == time.Saturday || wd == time.Sunday {
			continue
		}
		if err := rc.UpsertCal(ctx, store.CalRow{
			CalDate: cur.Format("20060102"),
			IsOpen:  true,
			// 合成行必须可识别：它不含节假日，真实日历续上以后要整批清掉重建。
			Synthetic: true,
		}); err != nil {
			return added, err
		}
		added++
	}
	return added, nil
}

// SyncDaily 同步指定交易日个股日线，并自动回补前 backDays 个交易日以修复缺口。
//
// backDays 是**个股因子窗口**口径；大盘指数的均线窗口更深，由 syncIndexWindow
// 单独用一次区间调用保证，两者不互相放大。
func (d *Dataloader) SyncDaily(ctx context.Context, tradeDate string, backDays int) error {
	rc := d.store.MarketRepo()
	days, err := rc.TradeDateList(ctx)
	if err != nil {
		return err
	}
	dates := pickBackDates(days, tradeDate, backDays)
	if len(dates) == 0 {
		return fmt.Errorf("日历里 %s 及之前没有任何交易日（日历行数 %d），先跑 calendar 再同步日线",
			tradeDate, len(days))
	}
	observability.L().Info("日线同步开始",
		zap.String("target", tradeDate), zap.Int("back_days", backDays), zap.Int("total", len(dates)))
	for _, dt := range dates {
		if err := d.syncOneDay(ctx, rc, dt); err != nil {
			return err
		}
		observability.L().Info("日线同步完成", zap.String("date", dt))
	}
	return d.syncIndexWindow(ctx, tradeDate)
}

// syncIndexWindow 保证大盘指数截至 tradeDate 凑得满均线窗口：单码一次区间调用。
//
// 均线窗口（60 交易日）比个股因子窗口（20）深三倍，把它折进逐日全市场回补就等于
// 每晚为了一根均线重拉 40 遍全市场。凑不满窗口时大盘门槛不可算，必须当场报错，
// 不能留下一库"看起来同步成功了但算不出均线"的数据。
func (d *Dataloader) syncIndexWindow(ctx context.Context, tradeDate string) error {
	rc := d.store.MarketRepo()
	need := store.MarketMAWindow
	days, err := rc.TradeDateList(ctx)
	if err != nil {
		return err
	}
	window := pickBackDates(days, tradeDate, need-1)
	if len(window) < need {
		return fmt.Errorf("日历里 %s 及之前只有 %d 个交易日 < 均线窗口 %d 根，先补齐 calendar 再同步日线",
			tradeDate, len(window), need)
	}
	start := window[0]
	rows, err := d.tushare.IndexDailyRange(ctx, store.MarketIndex, start, tradeDate)
	if err != nil {
		return d.alertTushare(ctx, "index_daily", err)
	}
	if len(rows) < need {
		return fmt.Errorf("指数 %s 区间 %s..%s 返回 %d 根 < 均线窗口 %d 根",
			store.MarketIndex, start, tradeDate, len(rows), need)
	}
	for i := range rows {
		b := rows[i]
		if err := rc.UpsertBar(ctx, model.Bar{TsCode: b.TsCode, TradeDate: b.TradeDate,
			Close: b.Close, VolLot: 0, RawClose: 0}); err != nil {
			return err
		}
	}
	observability.L().Info("大盘指数均线窗口补齐",
		zap.String("index", store.MarketIndex), zap.String("from", start),
		zap.String("to", tradeDate), zap.Int("rows", len(rows)))
	return nil
}

// pickBackDates 选取 tradeDate 及其之前最多 backDays 个已交易日（用于回补）。
//   - backDays==0：仅同步目标日当天（默认每日增量同步的正确语义）
//   - backDays>0 ：目标日 + 之前 backDays 个交易日，共 backDays+1 天
//   - backDays<0 ：全量回溯（截至目标日的全部已交易日，仅限一次性历史补数，慎用）
//
// 修复：原实现 backDays==0 时 start 保持 0 返回 1990 年至今全部日期，导致每次 daily
// 都重刷 35 年历史（数千次接口调用）。
func pickBackDates(days []string, tradeDate string, backDays int) []string {
	prior := make([]string, 0, len(days))
	for _, dd := range days {
		if dd <= tradeDate {
			prior = append(prior, dd)
		}
	}
	if len(prior) == 0 {
		return nil
	}
	if backDays < 0 {
		return prior // 全量回溯
	}
	count := backDays + 1 // 目标日 + backDays 个前置交易日
	if count > len(prior) {
		count = len(prior)
	}
	return prior[len(prior)-count:]
}

// syncOneDay 单交易日五接口快路径同步（各一次调用，全市场批量）：
// daily / daily_basic / adj_factor / suspend_d / stk_limit。
// stk_limit 只提供 daily_bar 的 up_limit/down_limit 两列，**失败一律降级为 unknown、
// 不打断本日与整链同步**（理由见下面调用处注释）。不拉 moneyflow：五因子模型不消费，
// 落库表已删除。
// 大盘指数不在这里：它的均线窗口比个股因子窗口深得多，由 syncIndexWindow 单码一次补齐。
func (d *Dataloader) syncOneDay(ctx context.Context, rc *store.MarketRepo, date string) error {
	bars, err := d.tushare.Daily(ctx, date)
	if err != nil {
		return d.alertTushare(ctx, "daily", err)
	}
	dbs, err := d.tushare.DailyBasic(ctx, date)
	if err != nil {
		return d.alertTushare(ctx, "daily_basic", err)
	}
	adjs, err := d.tushare.AdjFactor(ctx, date)
	if err != nil {
		return d.alertTushare(ctx, "adj_factor", err)
	}
	susp, err := d.tushare.Suspend(ctx, date)
	if err != nil {
		return d.alertTushare(ctx, "suspend_d", err)
	}

	// 涨跌停价：与上面四个接口的关键差别是**它的失败不能往上抛**。这五列只服务
	// "收盘封板"判定，取不到就让整列保持 NULL（unknown），下游走 unknown 分支；
	// 若把它当成 daily 同步失败返回，一根限价线的缺失会打断整条收盘链，
	// 连带估值截面与当日选股都不再更新 —— 那是把可降级的数据面升级成致命故障。
	// 失败面仍留痕（TUSHARE_LIMIT_SKIPPED 告警行），不静默。
	lims, lerr := d.tushare.StkLimit(ctx, date)
	if lerr != nil {
		d.raiseAlert(ctx, "TUSHARE_LIMIT_SKIPPED",
			fmt.Sprintf("涨跌停价按 unknown 处理（%s 本日限价列未填）", date), lerr.Error())
		lims = nil
	}
	limMap := make(map[string]tushare.StkLimitRow, len(lims))
	for _, l := range lims {
		limMap[l.TsCode] = l
	}

	// 复权因子映射（前复权口径只作用于 Close：Close = RawClose × AdjFactor；
	// 扩展价族 open/high/low 与 up_limit/down_limit 一律保持交易所真实价，不复权）
	adjMap := make(map[string]float64, len(adjs))
	for _, a := range adjs {
		adjMap[a.TsCode] = a.AdjFactor
	}

	var noAdj []string
	// unknown 计数面：这五列每一列都可能是"接口没给"或"库里没行"。不数出来的话，
	// 「整列 NULL（未填）」与「本来就无数据」在库里长得一样，事后无法归因。
	// limit_dropped 里含被 noAdj 跳过、因此没机会配对的代码，属预期非零。
	var (
		quoteMiss int // UPDATE 未命中：daily_bar 里没有这一行 → 绝不补建行
		limitHit  int // 本行拿到了 stk_limit 的限价
		ohlcNil   int // 本行至少一列 OHLC 缺失
	)
	for i := range bars {
		b := &bars[i]
		f := adjMap[b.TsCode]
		if f == 0 {
			// 缺复权因子就不能写：当日写原始价、历史写前复权价，同一根序列里
			// 会凭空出现一次"跳水"，而下游拿它算止损与涨跌幅。
			noAdj = append(noAdj, b.TsCode)
			continue
		}
		rawClose := b.Close
		b.Close = adjFen(rawClose, f)
		b.RawClose = rawClose
		if err := rc.UpsertBar(ctx, *b); err != nil {
			return err
		}
		lim, hasLim := limMap[b.TsCode]
		q := barQuoteOf(*b, lim, hasLim)
		if hasLim {
			limitHit++
		}
		if q.Open == nil || q.High == nil || q.Low == nil {
			ohlcNil++
		}
		// 存储失败照旧中断（那是库的问题，不是新数据源的问题）；数据源失败在
		// 上面已经降级成 lims=nil，走不到这里报错。
		hit, err := rc.UpdateBarQuote(ctx, b.TsCode, b.TradeDate, q)
		if err != nil {
			return err
		}
		if !hit {
			quoteMiss++
		}
	}
	observability.L().Info("扩展价族补齐完成",
		zap.String("date", date), zap.Int("bars", len(bars)),
		zap.Int("limit_hit", limitHit),
		zap.Int("limit_unknown", len(bars)-limitHit),
		zap.Int("limit_dropped", len(limMap)-limitHit),
		zap.Int("ohlc_unknown", ohlcNil), zap.Int("quote_miss", quoteMiss))
	// 缺复权因子按 unknown 降级：新股首日上游 adj_factor 晚于 daily 落库是常态，
	// 单票缺失不能阻断整条收盘链（估值/停牌/选股）。缺失比例超过阈值则视为上游
	// adj_factor 整体缺档，必须失败 —— 否则会静默丢掉全市场行情。
	const maxMissingAdjRatio = 0.05
	if len(noAdj) > 0 {
		ratio := float64(len(noAdj)) / float64(len(bars))
		if ratio > maxMissingAdjRatio {
			return fmt.Errorf("%s 有 %d/%d 只个股缺复权因子（前 5 只 %s），adj_factor 与 daily 不同日",
				date, len(noAdj), len(bars), strings.Join(firstN(noAdj, 5), ","))
		}
		observability.S().Warnw("部分个股缺复权因子，已按 unknown 跳过",
			"date", date, "missing", len(noAdj), "total", len(bars),
			"first", strings.Join(firstN(noAdj, 5), ","))
	}
	if err := rc.SaveValuation(ctx, date, dbs); err != nil {
		if errors.Is(err, store.ErrValuationSparse) {
			// 保留旧估值截面，不让残缺截面进入当日决策；门禁会因 val_date 不是当日
			// 而显式失败，这比"全员 PE=0 → 0 候选"更容易归因。
			observability.S().Warnw("估值截面覆盖不足，跳过写入并保留旧值",
				"date", date, "err", err.Error())
			d.raiseAlert(ctx, "VALUATION_SKIPPED",
				fmt.Sprintf("估值截面覆盖不足，%s 保留旧值", date), err.Error())
		} else {
			return err
		}
	}
	if err := rc.SaveSuspended(ctx, date, susp); err != nil {
		return err
	}
	return nil
}

// adjFen 按复权因子换算金额（分）。
func adjFen(raw model.Fen, f float64) model.Fen {
	return model.FromFloat(raw.Float() * f)
}

// fenPtr 价格三态：<=0 一律视为 unknown（nil → 库里 NULL）。
//
// 为什么不照写 0：daily 对停牌或无成交的代码会给 0 价，而 0 分在下游是一个合法价格，
// 写进去就再也分不出"跌停价 0.00 元"和"今天没有涨跌停价"。
func fenPtr(v model.Fen) *model.Fen {
	if v <= 0 {
		return nil
	}
	return &v
}

// noLimitUpSentinel 是 stk_limit 表达「本品种当日无价格涨跌幅限制」用的极值哨兵，
// 不是价格。实测三种量级：
//
//	9999999（99,999.99 元）—— 北交所新股 920xxx，同批 down_limit 给 0
//	10000000（100,000.00 元）—— 科创板 688827.SH，同批 down_limit 给 1
//	100000000（1,000,000.00 元）—— 创业板/主板新股，同批 down_limit 给 1
//
// 接口对"无限制"既不返回 NULL 也不返回 0，所以 fenPtr 的 `<=0` 挡不住它们：一旦原样
// 落库，"距涨停还有多少"会算出天文数字，"跌停价 0.01 元"更是凭空造出的语义。
// 归一放在写入侧（数据面一次真相），消费侧不许各自复制阈值。
var noLimitUpSentinel = map[model.Fen]bool{9999999: true, 10000000: true, 100000000: true}

// upLimitFen 上限价的三态：哨兵极值与 <=0 一律 unknown。
//
// 只在上限价这一侧认 9999999/10000000/100000000：它们是"没有上限"的编码，不会与真实
// 涨停价撞车（A 股真实涨停价的分值上限量级远低于 10^7）。
func upLimitFen(v model.Fen) *model.Fen {
	if noLimitUpSentinel[v] {
		return nil
	}
	return fenPtr(v)
}

// downLimitFen 下限价的三态：1 分（0.01 元）是"没有下限"的编码，不是价格。
//
// down_limit=1 与上面的极值上限价同批出现（新股无跌幅限制）。真实
// 跌停价到不了 0.01 元量级：面值退市边缘的个股也在 10 分以上，所以这一条不会吃掉真值。
// 0 与负数仍走 fenPtr 的 <=0 支路（既有行为不变）。
func downLimitFen(v model.Fen) *model.Fen {
	if v == 1 {
		return nil
	}
	return fenPtr(v)
}

// barQuoteOf 组装一条 daily_bar 扩展价族。OHLC 用**未复权**真实价（b.Open/High/Low
// 由 ToModelBar 原样透传，不参与 Close 的复权改写），限价按 hasLim 决定写值还是 unknown，
// 并且只在这两列上清洗"无涨跌幅限制"的哨兵极值（见 upLimitFen/downLimitFen）。
//
// 基准一致性判据：up_limit/down_limit 是交易所按 pre_close×(1±档) 公布的真实限价，
// 封板判定必须是真实价比真实价；若把 OHLC 复权而限价不复权，除权日会整批误判。
func barQuoteOf(b model.Bar, lim tushare.StkLimitRow, hasLim bool) store.BarQuote {
	q := store.BarQuote{Open: fenPtr(b.Open), High: fenPtr(b.High), Low: fenPtr(b.Low)}
	if hasLim {
		q.UpLimit = upLimitFen(lim.UpLimit)
		q.DownLimit = downLimitFen(lim.DownLimit)
	}
	return q
}

// firstN 取前 n 个元素（错误信息用：缺失面再大也不能把 detail 撑爆）。
func firstN(items []string, n int) []string {
	if len(items) <= n {
		return items
	}
	return items[:n]
}

// raiseAlert 落一条失败轨迹。写失败只记日志，不打断数据同步主流程。
func (d *Dataloader) raiseAlert(ctx context.Context, code, title, content string) {
	now := time.Now().In(market.Loc)
	err := d.store.TraceRepo().Write(ctx, model.RunTrace{
		TradeDate: now.Format("20060102"),
		Subject:   model.TraceAlert(code),
		Outcome:   model.TraceFail,
		Detail:    fmt.Sprintf("%s: %s", title, content),
		At:        now.UTC().Format(time.RFC3339),
	})
	if err != nil {
		observability.S().Errorw("写告警轨迹失败", "code", code, "err", err)
	}
}

// alertTushare 包装 Tushare 调用错误：若为永久错误（无权限/接口名错/积分不足），
// 直接落告警（含接口名+原因），不重试；并原样返回错误供上层决策。
func (d *Dataloader) alertTushare(ctx context.Context, apiName string, err error) error {
	var apiErr *tushare.APIError
	if errors.As(err, &apiErr) && apiErr.Kind == tushare.KindPermanent {
		d.raiseAlert(ctx, "TUSHARE_PERMANENT",
			fmt.Sprintf("Tushare 接口 %s 永久错误", apiName),
			fmt.Sprintf("接口=%s code=%d msg=%s", apiName, apiErr.Code, apiErr.Msg))
	}
	return err
}
