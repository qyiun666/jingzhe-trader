package llm

// 个股路径黄金值回归（20261215 ETF 死分支清理验收硬项）。
//
// 黄金值来源：清理前在基线 437d6c5 上用临时探针实测采集的 prompt 全文 sha256
// 与字节长度（见 handoff 的「数值不变证据」）。prompt 正文直接进模型输入，
// 一个字的差异都可能改变评审结论，因此用全文哈希钉死，而不是抽样断言。

import (
	"crypto/sha256"
	"fmt"
	"testing"

	"jingzhe-trader/internal/model"
	"jingzhe-trader/internal/signal"
)

// TestStockPathPromptGolden 个股候选的四条证据 prompt + 决策 prompt + 头块：
// 全文 sha256 与字节长度都必须与清理前一致（探针 fixture 原样复刻）。
func TestStockPathPromptGolden(t *testing.T) {
	closes := make([]float64, 20)
	vols := make([]float64, 20)
	raws := make([]float64, 20)
	for i := range closes {
		closes[i] = 33.0 + float64(i)*0.11
		vols[i] = 120000 + float64(i)*1000
		raws[i] = closes[i] * 100
	}
	bars := signal.BarSeries{Closes: closes, Vols: vols, Raws: raws}
	ev, ok := signal.EvaluateRules(bars)
	c := model.Candidate{
		Rank: 3, PoolSize: 15, TsCode: "600036.SH", Name: "招商银行", Industry: "银行",
		Score: 61.5, Factors: model.FactorScore{Momentum: 55, Value: 48, LowVol: 72, Liquidity: 60},
		Close: 3512, CircMvW: 850000, PETtm: 6.8, PB: 0.92, TurnoverRate: 0.45,
		Mom: 0.032, SectorMom: 0.018, Reason: "动量前 10%，估值分位 30%",
	}
	it := signal.BuyRequest{
		TradeDate: "20261214", Candidate: c, Bars: bars, Rules: ev, RulesOK: ok,
		Budget: signal.BuyBudget{
			CashFen: 1173783, SlotFen: 120000, LotCostFen: 351200,
			Positions: 0, MaxPos: 2, MinAmountFen: 60000,
			RoundTripCostFen: 1122, MinNetReturnFen: 2244,
		},
	}
	texts := map[string]string{
		"tech":     evidenceUser(EvidencePrompts[0], []signal.BuyRequest{it}),
		"value":    evidenceUser(EvidencePrompts[1], []signal.BuyRequest{it}),
		"news":     evidenceUser(EvidencePrompts[2], []signal.BuyRequest{it}),
		"sector":   evidenceUser(EvidencePrompts[3], []signal.BuyRequest{it}),
		"decision": decisionUser([]signal.BuyRequest{it}, map[string][]string{"600036.SH": {"技术形态 positive：MA5 高于 MA20", "基本面 neutral：估值偏低但无财报"}}),
		"header":   headerBlock(it),
	}
	want := map[string]struct {
		sum string
		len int
	}{
		"header":   {"d0186ac68fce816620b159af537dff2200260b70923b5b14977da5557dbdcf6b", 603},
		"tech":     {"2644455764001d83dee67324a2eb5a1f3e82d0723a1be15483162b0c0b11e5a5", 1319},
		"value":    {"e03b97b0cb7a2a3e7c7648a82965fbf3eb53426e1330aa8814d5e0433df915af", 1368},
		"news":     {"70162381522cac39d29ab03581cbe5f3511f01e909856c78ff06411f503b45fb", 1512},
		"sector":   {"59e2a72d913cea41bfc5b4f90ef8dc03f3a59320513c7cbd9e20da0c67f18b6e", 1425},
		"decision": {"0716efbde67f473c48a287c19ee6a567cf35f1d0168dac2c984b15eabceb0f77", 1788},
	}
	for k, text := range texts {
		w := want[k]
		if got := len([]byte(text)); got != w.len {
			t.Errorf("%s 字节长度=%d，期望 %d", k, got, w.len)
		}
		if got := fmt.Sprintf("%x", sha256.Sum256([]byte(text))); got != w.sum {
			t.Errorf("%s prompt 全文哈希漂移：\n实际 %s\n期望 %s", k, got, w.sum)
		}
	}
}
