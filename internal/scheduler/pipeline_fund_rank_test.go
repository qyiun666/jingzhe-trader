package scheduler

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"math"
	"testing"

	"jingzhe-trader/internal/model"
	"jingzhe-trader/internal/store"
)

// TestFundRankBriefCallSiteLock 接线锁：载荷里的 fund_rank_brief 必须由
// screener.RankFunds 的结果调用 Brief() 得来，且写在 writeScreenSnapshot 内。
//
// 只测 writer 的载荷用例证明不了"这个键会不会出现"（11-10 的故障形态正是产出侧
// 齐备、接线处写成常量）；这里从生产函数体出发做结构断言。
//
// 变异对照（落地后逐条实测，任何一条没红就是锁失效）：
//
//	① snap.FundRankBrief = ""（写成常量）      → 必须红
//	② 排名不取 RankFunds 结果（自造 map / 只传 failed）→ 必须红
//	③ 删掉 snap.FundRankBrief 赋值              → 必须红（writer 内 checked==0）
func TestFundRankBriefCallSiteLock(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "pipeline.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("解析 pipeline.go 失败（接线锁不能空跑）: %v", err)
	}
	checked := 0
	ast.Inspect(file, func(n ast.Node) bool {
		fd, ok := n.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			return true
		}
		var (
			rankTaken, rankIsSource, found bool
			rankVars                       = map[string]bool{}
		)
		ast.Inspect(fd.Body, func(m ast.Node) bool {
			as, ok := m.(*ast.AssignStmt)
			if !ok {
				return true
			}
			// 登记：x := screener.RankFunds(...) 产出的变量。
			if call, ok := rhsCall(as.Rhs); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "RankFunds" {
					rankTaken = true
					for _, l := range as.Lhs {
						if id, ok := l.(*ast.Ident); ok {
							rankVars[id.Name] = true
						}
					}
				}
			}
			// 断言：snap.FundRankBrief = <RankFunds 结果>.Brief()
			for i, l := range as.Lhs {
				sel, ok := l.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "FundRankBrief" || i >= len(as.Rhs) {
					continue
				}
				found = true
				call, ok := as.Rhs[i].(*ast.CallExpr)
				if !ok {
					continue
				}
				inner, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || inner.Sel.Name != "Brief" {
					continue
				}
				if id, ok := inner.X.(*ast.Ident); ok && rankVars[id.Name] {
					rankIsSource = true
				}
			}
			return true
		})
		if !found {
			return true // 每只函数各算各的：只有真的写了这个字段才进入断言，checked 不相邻复用
		}
		checked++
		if !rankTaken {
			t.Errorf("%s 写了 FundRankBrief 却没调用 RankFunds ⇒ 排名来源不明", fd.Name.Name)
		}
		if !rankIsSource {
			t.Errorf("%s 的 fund_rank_brief 不是 RankFunds 结果的 Brief() ⇒ 接线错位或被写成常量", fd.Name.Name)
		}
		return true
	})
	if checked == 0 {
		t.Fatal("pipeline.go 里找不到 FundRankBrief 赋值点：接线锁本身失效了（改名/搬走也要有人发现）")
	}
}

// TestFundRecoverCallSiteLock 回收接线锁：收盘流水线必须真的调用 recoverFundShadow，
// 否则 T+1/T+5 回收永远只在单测里跑（11-10 故障形态的同类防线）。
//
// 变异：删掉 eveningPipeline 里的 recoverFundShadow 调用 → 必须红。
func TestFundRecoverCallSiteLock(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "pipeline.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("解析 pipeline.go 失败（接线锁不能空跑）: %v", err)
	}
	checked := 0
	called := false
	ast.Inspect(file, func(n ast.Node) bool {
		fd, ok := n.(*ast.FuncDecl)
		if !ok || fd.Body == nil || fd.Name.Name != "eveningPipeline" {
			return true
		}
		checked++
		ast.Inspect(fd.Body, func(m ast.Node) bool {
			if call, ok := m.(*ast.CallExpr); ok {
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "recoverFundShadow" {
					called = true
				}
			}
			return true
		})
		return true
	})
	if checked == 0 {
		t.Fatal("找不到 eveningPipeline：接线锁本身失效了")
	}
	if !called {
		t.Error("eveningPipeline 未调用 recoverFundShadow ⇒ T+1/T+5 回收永不运行")
	}
}

// ---------------------------------------------------------------- 回收计算

func seedFundSnap(t *testing.T, st *store.Store, date string, cands []model.CandidateSnapshot) {
	t.Helper()
	raw, err := json.Marshal(model.ScreenSnapshot{TradeDate: date, Candidates: cands})
	if err != nil {
		t.Fatalf("序列化快照 %s 失败: %v", date, err)
	}
	if err := st.TraceRepo().Write(context.Background(), model.RunTrace{
		TradeDate: date, Subject: model.TraceScreenTopN(), Outcome: model.TraceOK,
		Detail: string(raw), At: "2026-12-14T16:30:00Z",
	}); err != nil {
		t.Fatalf("写快照 %s 失败: %v", date, err)
	}
}

func seedFundBar(t *testing.T, st *store.Store, code, date string, rawClose int64) {
	t.Helper()
	if err := st.MarketRepo().UpsertBar(context.Background(), model.Bar{
		TsCode: code, TradeDate: date, Close: model.Fen(rawClose), RawClose: model.Fen(rawClose),
	}); err != nil {
		t.Fatalf("写日线 %s/%s 失败: %v", code, date, err)
	}
}

// fundRecoverFixture 六候选（A/B/C/E 可评分、D 缺指标、F 无记录），与 screener 侧
// 排名用例同型：影子前 4 = E,C,B,A；漏斗前 4 = A,B,C,D；重合 3。
func fundRecoverFixture() []model.CandidateSnapshot {
	full := func(roe, gpm, ory float64) *model.FinaRecord {
		return &model.FinaRecord{AnnDate: "20261029", EndDate: "20260930",
			ROE: fptr(roe), GPM: fptr(gpm), OrYoy: fptr(ory)}
	}
	return []model.CandidateSnapshot{
		{TsCode: "600000.SH", Fund: full(10, 30, 5)},
		{TsCode: "600001.SH", Fund: full(20, 20, 10)},
		{TsCode: "600002.SH", Fund: full(30, 10, 20)},
		{TsCode: "600003.SH", Fund: &model.FinaRecord{ROE: fptr(99)}},
		{TsCode: "600004.SH", Fund: full(40, 40, 0)},
		{TsCode: "600005.SH"},
	}
}

func TestFundShadowStats(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/fr.db")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	d := Deps{Store: st}

	// 六个快照（回看窗内）；lag=1 取最近的 20261210，lag=5 取 20261204。
	for _, dt := range []string{"20261203", "20261204", "20261205", "20261208", "20261209", "20261210"} {
		seedFundSnap(t, st, dt, fundRecoverFixture())
	}
	// 入场日收盘（raw_close）：lag1 与 lag5 给不同价，两个窗口的收益才能互相区分。
	for code, px := range map[string]int64{
		"600000.SH": 1000, "600001.SH": 2000, "600002.SH": 3000,
		"600003.SH": 4000, "600004.SH": 5000, "600005.SH": 6000,
	} {
		seedFundBar(t, st, code, "20261210", px)
	}
	for code, px := range map[string]int64{
		"600000.SH": 1000, "600001.SH": 2000, "600002.SH": 3300,
		"600003.SH": 4400, "600004.SH": 5000, "600005.SH": 6000,
	} {
		seedFundBar(t, st, code, "20261204", px)
	}
	// 今日收盘（出场价）。
	for code, px := range map[string]int64{
		"600000.SH": 1100, "600001.SH": 1900, "600002.SH": 3300,
		"600003.SH": 4400, "600004.SH": 4500, "600005.SH": 6000,
	} {
		seedFundBar(t, st, code, "20261214", px)
	}
	todayLimits, err := st.MarketRepo().LimitRowsFor(ctx, "20261214")
	if err != nil {
		t.Fatalf("读今日截面失败: %v", err)
	}

	stats, err := fundShadowStats(ctx, d, "20261214", todayLimits)
	if err != nil {
		t.Fatalf("回收计算失败: %v", err)
	}
	if len(stats) != 2 {
		t.Fatalf("应有两个前瞻窗口，实际 %d", len(stats))
	}
	// lag=1：影子 {E,C,B,A} 收益 (-10+10-5+10)/4=+1.25%；漏斗 {A,B,C,D} (10-5+10+10)/4=+6.25%。
	one := stats[0]
	if one.Lag != 1 || one.SnapDate != "20261210" || one.Candidates != 6 || one.Participants != 4 || one.K != 4 {
		t.Errorf("lag=1 基础字段错误: %+v", one)
	}
	if one.ShadowN != 4 || one.FunnelN != 4 {
		t.Errorf("lag=1 可回收只数错误: %+v", one)
	}
	if math.Abs(one.ShadowRetPct-1.25) > 1e-9 || math.Abs(one.FunnelRetPct-6.25) > 1e-9 ||
		math.Abs(one.DiffPct-(-5.0)) > 1e-9 {
		t.Errorf("lag=1 收益算错: %+v", one)
	}
	// lag=5：同集合，入场价换成 20261204 ⇒ A+10% B-5% C0% D0% E-10%；
	// 影子 {E,C,B,A} = (-10+0-5+10)/4 = -1.25%，漏斗 {A,B,C,D} = (10-5+0+0)/4 = +1.25%。
	five := stats[1]
	if five.Lag != 5 || five.SnapDate != "20261204" || five.K != 4 {
		t.Errorf("lag=5 基础字段错误: %+v", five)
	}
	if math.Abs(five.ShadowRetPct-(-1.25)) > 1e-9 || math.Abs(five.FunnelRetPct-1.25) > 1e-9 ||
		math.Abs(five.DiffPct-(-2.5)) > 1e-9 {
		t.Errorf("lag=5 收益算错: %+v", five)
	}
}

func TestFundShadowStatsBoundaries(t *testing.T) {
	// ① 快照不足 5 个：lag=5 行仍要出现（SnapDate 空、计数 0），不许静默少一行。
	st, err := store.Open(t.TempDir() + "/fr_edge.db")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	d := Deps{Store: st}
	seedFundSnap(t, st, "20261210", fundRecoverFixture())
	seedFundBar(t, st, "600000.SH", "20261210", 1000)
	seedFundBar(t, st, "600000.SH", "20261214", 1100)
	today, err := st.MarketRepo().LimitRowsFor(ctx, "20261214")
	if err != nil {
		t.Fatalf("读今日截面失败: %v", err)
	}
	stats, err := fundShadowStats(ctx, d, "20261214", today)
	if err != nil {
		t.Fatalf("回收计算失败: %v", err)
	}
	if len(stats) != 2 || stats[0].SnapDate != "20261210" {
		t.Fatalf("lag=1 应命中唯一快照: %+v", stats)
	}
	if five := stats[1]; five.Lag != 5 || five.SnapDate != "" || five.Candidates != 0 || five.DiffPct != 0 {
		t.Errorf("快照不足时 lag=5 应输出空行而非缺席: %+v", five)
	}

	// ② 全 unknown 快照：不做对比（K=0、两集合 n=0），但候选数必须如实报出。
	seedFundSnap(t, st, "20261215", []model.CandidateSnapshot{{TsCode: "600000.SH"}, {TsCode: "600001.SH"}})
	stats, err = fundShadowStats(ctx, d, "20261216", today)
	if err != nil {
		t.Fatalf("回收计算失败: %v", err)
	}
	one := stats[0]
	if one.SnapDate != "20261215" || one.Candidates != 2 || one.Participants != 0 || one.K != 0 ||
		one.ShadowN != 0 || one.FunnelN != 0 || one.DiffPct != 0 {
		t.Errorf("全 unknown 快照不应出对比: %+v", one)
	}

	// ③ 缺价：入场或出场缺任一端的票不参与均值，n 如实下降（0 收益与 n=0 可分）。
	st2, err := store.Open(t.TempDir() + "/fr_miss.db")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	d2 := Deps{Store: st2}
	seedFundSnap(t, st2, "20261210", fundRecoverFixture())
	for code, px := range map[string]int64{
		"600000.SH": 1000, "600001.SH": 2000, "600002.SH": 3000, "600004.SH": 5000,
	} {
		seedFundBar(t, st2, code, "20261210", px)
	}
	// 今日只有 A/C/E 三只有价：影子 E,C,B,A 里 B 缺价 ⇒ shadow_n=3；漏斗 A,B,C,D 里 B,D 缺价 ⇒ funnel_n=2。
	for code, px := range map[string]int64{
		"600000.SH": 1100, "600002.SH": 3300, "600004.SH": 4500,
	} {
		seedFundBar(t, st2, code, "20261214", px)
	}
	today2, err := st2.MarketRepo().LimitRowsFor(ctx, "20261214")
	if err != nil {
		t.Fatalf("读今日截面失败: %v", err)
	}
	stats, err = fundShadowStats(ctx, d2, "20261214", today2)
	if err != nil {
		t.Fatalf("回收计算失败: %v", err)
	}
	one = stats[0]
	if one.ShadowN != 3 || one.FunnelN != 2 {
		t.Errorf("缺价票应只计数不参与均值: %+v", one)
	}
	// 影子可回收部分: E-10%, C+10%, A+10% ⇒ +10/3%；漏斗: A+10%, C+10% ⇒ +10%。
	if math.Abs(one.ShadowRetPct-10.0/3.0) > 1e-9 || math.Abs(one.FunnelRetPct-10.0) > 1e-9 {
		t.Errorf("缺价后的均值算错: %+v", one)
	}
}
