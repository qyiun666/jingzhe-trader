package risk

// 个股路径黄金值回归（20261215 ETF 死分支清理验收硬项）。
//
// 黄金值来源：清理前在基线 437d6c5 上用临时探针实测采集（探针源码与输出见
// scripts/handoff/20261215-策略-ETF死分支清理.md 的「数值不变证据」一节）。
// 本文件任何一条变红，都说明个股（Kind 零值）路径的费用算式、武装线推导
// 或风控否决文案发生了漂移——清理只允许删死分支，不允许改动这些输出。

import (
	"math"
	"testing"

	"jingzhe-trader/internal/model"
)

// TestStockPathCostGolden 个股档双边费用与摩擦率：清理前实测值逐分钉死。
func TestStockPathCostGolden(t *testing.T) {
	cases := []struct {
		amount    model.Fen
		buy, sell model.Fen
		roundTrip model.Fen
		friction  float64
	}{
		{60000, 501, 561, 1062, 0.0177},
		{120000, 501, 621, 1122, 0.00935},
		{300000, 503, 803, 1306, 0.004353333333},
		{500000, 505, 1005, 1510, 0.00302},
		{1200000, 512, 1712, 2224, 0.001853333333},
	}
	for _, c := range cases {
		if got := BuyFeeFen(c.amount); got != c.buy {
			t.Errorf("BuyFeeFen(%d)=%d，期望 %d", c.amount, got, c.buy)
		}
		if got := SellFeeFen(c.amount); got != c.sell {
			t.Errorf("SellFeeFen(%d)=%d，期望 %d", c.amount, got, c.sell)
		}
		if got := RoundTripCostFen(c.amount); got != c.roundTrip {
			t.Errorf("RoundTripCostFen(%d)=%d，期望 %d", c.amount, got, c.roundTrip)
		}
		if got := FrictionPct(c.amount); math.Abs(got-c.friction) > 1e-12 {
			t.Errorf("FrictionPct(%d)=%.15f，期望 %.15f", c.amount, got, c.friction)
		}
	}
}

// TestStockPathTrailingArmGolden 移动止盈武装线：600 元小单触发动态推导
// （0.08126…），其余名义额回到 8% 静态下限。清理前的实测值。
func TestStockPathTrailingArmGolden(t *testing.T) {
	p := DefaultParams(model.FromFloat(11737.83))
	cases := []struct {
		notional model.Fen
		arm      float64
	}{
		{60000, 0.081263157894737},
		{120000, 0.08},
		{300000, 0.08},
		{500000, 0.08},
		{1200000, 0.08},
	}
	for _, c := range cases {
		if got := p.TrailingArmPctFor(c.notional); math.Abs(got-c.arm) > 1e-12 {
			t.Errorf("TrailingArmPctFor(%d)=%.15f，期望 %.15f", c.notional, got, c.arm)
		}
	}
}

// TestStockPathManagerMessagesGolden 风控否决文案逐字钉死：摩擦闸的"个股档"
// 字面与行业上限句都是个股路径 trace 的一部分，清理不得碰。
func TestStockPathManagerMessagesGolden(t *testing.T) {
	// 摩擦闸（ExpectedExcessPct=0 ⇒ 一律拦）
	p := DefaultParams(model.FromFloat(11737.83))
	m := NewManager(p)
	got := m.CheckBatch([]BuyIntent{
		{TsCode: "600036.SH", Name: "招商银行", Industry: "银行",
			RefPrice: model.FromFloat(10), Confidence: 0.9, WantFen: model.FromFloat(4000)},
	}, AccountState{TotalAsset: model.FromFloat(11737.83), Cash: model.FromFloat(11737.83),
		HeldCodes: map[string]bool{}, HeldMV: map[string]model.Fen{}, HeldIndustry: map[string]string{}})
	if len(got) != 1 || got[0].Approved {
		t.Fatalf("摩擦闸用例应被拒，实际 %+v", got)
	}
	if got[0].RejectRule != RuleFrictionGate {
		t.Errorf("RejectRule=%q，期望 %q", got[0].RejectRule, RuleFrictionGate)
	}
	wantFriction := "摩擦闸：名义 4,000.00 元的双边摩擦 0.35% ≥ 预估持有期超额 0.00%" +
		"（个股档；后者取不到显著归因值时按 0，即一律拦；回退键 signal.expected_excess_pct）"
	if got[0].RejectMsg != wantFriction {
		t.Errorf("摩擦闸文案漂移：\n实际 %q\n期望 %q", got[0].RejectMsg, wantFriction)
	}

	// 行业上限
	p2 := DefaultParams(model.FromFloat(11737.83))
	p2.ExpectedExcessPct = 1
	p2.MaxPerIndustry = 1
	m2 := NewManager(p2)
	got2 := m2.CheckBatch([]BuyIntent{
		{TsCode: "600036.SH", Industry: "银行", RefPrice: model.FromFloat(10), Confidence: 0.9, WantFen: model.FromFloat(4000)},
	}, AccountState{TotalAsset: model.FromFloat(11737.83), Cash: model.FromFloat(11737.83),
		PositionCount: 1, HeldCodes: map[string]bool{"600000.SH": true},
		HeldMV:       map[string]model.Fen{"600000.SH": model.FromFloat(1000)},
		HeldIndustry: map[string]string{"600000.SH": "银行"}})
	if len(got2) != 1 || got2[0].Approved {
		t.Fatalf("行业上限用例应被拒，实际 %+v", got2)
	}
	if got2[0].RejectRule != RuleIndustryCap {
		t.Errorf("RejectRule=%q，期望 %q", got2[0].RejectRule, RuleIndustryCap)
	}
	wantIndustry := "同行业已持有 1 只，达到行业上限 1 只（银行）"
	if got2[0].RejectMsg != wantIndustry {
		t.Errorf("行业上限文案漂移：\n实际 %q\n期望 %q", got2[0].RejectMsg, wantIndustry)
	}
}
