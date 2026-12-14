package attribution

// 个股路径黄金值回归（20261215 ETF 死分支清理验收硬项）。
//
// 黄金值来源：清理前在基线 437d6c5 上用临时探针实测采集（见 handoff 的
// 「数值不变证据」）。netReturn 曾经有基金档参数，清理后签名回到三参；
// 个股算法的输出必须与清理前逐位一致。

import (
	"math"
	"testing"

	"jingzhe-trader/internal/model"
)

// TestStockPathNetReturnGolden 个股档净收益公式：清理前实测值（15 位小数）。
func TestStockPathNetReturnGolden(t *testing.T) {
	cases := []struct {
		entry, exit, amount model.Fen
		want                float64
	}{
		{1000, 1100, 300000, 0.095386734907805},
		{2000, 1900, 500000, -0.052916554280177},
		{612, 630, 612000, 0.026706677159081},
		{3512, 3793, 120000, 0.070284617908539},
	}
	for _, c := range cases {
		got := netReturn(c.entry, c.exit, c.amount)
		if math.Abs(got-c.want) > 1e-12 {
			t.Errorf("netReturn(%d,%d,%d)=%.15f，期望 %.15f",
				c.entry, c.exit, c.amount, got, c.want)
		}
	}
}
