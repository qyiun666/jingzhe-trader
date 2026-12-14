package signal

// 个股路径黄金值回归（20261215 ETF 死分支清理验收硬项）。
//
// 黄金值来源：清理前在基线 437d6c5 上用临时探针实测采集（见 handoff 的
// 「数值不变证据」）。六条卖出规则的 rule 取值与理由文案都是个股路径 trace
// 的一部分，清理只允许删 ETF 豁免分支，不允许改动这些字面。

import (
	"testing"

	"jingzhe-trader/internal/model"
	"jingzhe-trader/internal/risk"
)

// TestStockPathSellReasonsGolden 六条规则各取一次触发形态，理由逐字比对。
func TestStockPathSellReasonsGolden(t *testing.T) {
	p := risk.DefaultParams(model.FromFloat(11737.83))

	base := func() HoldingCtx {
		return HoldingCtx{
			Pos: model.Position{TsCode: "601328.SH", TotalQty: 1000,
				CostPrice: model.FromFloat(6.12), HighPrice: model.FromFloat(6.63)},
			LastClose: model.FromFloat(6.29), LastDate: "20261103",
			InTopN: true, DaysHeld: 12,
			RankOut: RankOutPolicy{WatchTopN: 30},
		}
	}
	// 高点 6.30：移动止盈不武装，让位给排名淘汰/大盘恶化/弱势减仓。
	quiet := func() HoldingCtx {
		h := base()
		h.Pos.HighPrice = model.FromFloat(6.30)
		return h
	}

	cases := []struct {
		name       string
		ctx        HoldingCtx
		indexClose model.Fen
		indexMA    model.Fen
		wantRule   string
		wantReason string
		wantQty    model.Qty
	}{
		{
			name: "止损",
			ctx: func() HoldingCtx {
				h := base()
				h.LastClose = model.FromFloat(5.5)
				return h
			}(),
			wantRule:   RuleStopLoss,
			wantReason: "止损：现价 5.50 跌破止损线 5.63（成本 6.12，浮亏 10.1%，止损线 8%）",
		},
		{
			name:       "移动止盈",
			ctx:        base(),
			wantRule:   RuleTrailingStop,
			wantReason: "移动止盈：现价 6.29 自高点 6.63 回撤 5.1%（超过 5%，武装线 8.00%）",
		},
		{
			name: "止盈",
			ctx: func() HoldingCtx {
				h := base()
				h.LastClose = model.FromFloat(7.1)
				return h
			}(),
			wantRule:   RuleTakeProfit,
			wantReason: "止盈：现价 7.10 达到止盈线 7.03（成本 6.12，浮盈 16.0%，止盈线 15%）",
		},
		{
			name: "排名淘汰",
			ctx: func() HoldingCtx {
				h := quiet()
				h.InTopN = false
				return h
			}(),
			wantRule:   RuleRankOut,
			wantReason: "排名淘汰：未进入当日候选池 Top30 保留带（已持有 12 个交易日，持仓成本 6.12）",
		},
		{
			name: "大盘恶化",
			ctx: func() HoldingCtx {
				h := quiet()
				h.MarketBad = true
				h.IndexBelowMA = true
				return h
			}(),
			indexClose: model.FromFloat(3500),
			indexMA:    model.FromFloat(3600),
			wantRule:   RuleMarketBad,
			wantReason: "大盘恶化：指数收盘 3500.00 元跌破 MA60 3600.00 元",
		},
		{
			name: "弱势减仓",
			ctx: func() HoldingCtx {
				h := quiet()
				h.IndexBelowMA = true
				h.IndexRet5 = -0.05
				h.WeakExit = WeakExitPolicy{Enabled: true, DropPct: 0.03, ReducePct: 0.5}
				return h
			}(),
			wantRule:   RuleWeakExit,
			wantReason: "弱势减仓：指数 5 日跌幅 5.0%（≥3.0%）且收盘在均线下方，减仓 500 股（持仓 1000 股，只减不清）",
			wantQty:    500,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sig := EvalSell("20261103", c.ctx, p, c.indexClose, c.indexMA)
			if sig == nil {
				t.Fatalf("应触发 %s，实际 nil", c.wantRule)
			}
			if sig.Rule != c.wantRule {
				t.Errorf("Rule=%q，期望 %q", sig.Rule, c.wantRule)
			}
			if sig.Reason != c.wantReason {
				t.Errorf("理由文案漂移：\n实际 %q\n期望 %q", sig.Reason, c.wantReason)
			}
			if sig.Qty != c.wantQty {
				t.Errorf("Qty=%d，期望 %d", sig.Qty, c.wantQty)
			}
		})
	}
}
