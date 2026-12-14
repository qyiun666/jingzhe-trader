package scheduler

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"jingzhe-trader/internal/dataloader"
	"jingzhe-trader/internal/model"
	"jingzhe-trader/internal/risk"
	"jingzhe-trader/internal/store"
)

func fptr(v float64) *float64 { return &v }

// TestWriteScreenSnapshotFinaTriState 财务影子的三态在**载荷面**上的可分性：
//
//	① funds=nil（未观测：无个股候选 / Dataloader 缺席）→ 无 fund_brief 键，载荷与旧形状逐字节相同
//	② 观测过但 0 有值                                  → 有键，值自证「0/N 有值」
//	③ 有 PIT 记录                                      → 有键 + 对应候选带 fund 对象（缺指标的键省略）
//
// 三格必须互不相同：键缺失是「没算过」的唯一表示，②不许塌回①，③的候选与②的候选
// 只允许在 fund 字段上有差别。
func TestWriteScreenSnapshotFinaTriState(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/fina_snap.db")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := context.Background()
	d := Deps{Store: st}
	rp := risk.DefaultParams(model.FromFloat(10000))
	cands := []model.Candidate{
		{TsCode: "600000.SH", Name: "甲", Industry: "银行", Rank: 1, PoolSize: 20,
			Score: 88.5, Factors: model.FactorScore{Momentum: 90, Value: 80, LowVol: 70, Liquidity: 60},
			Close: 1234, Mom: 0.08, SectorMom: 0.05},
		{TsCode: "600001.SH", Name: "乙", Industry: "银行", Rank: 2, PoolSize: 20,
			Score: 80, Factors: model.FactorScore{Momentum: 70}, Close: 2000},
	}
	const date = "20261201"

	write := func(t *testing.T, funds *dataloader.FinaObservation) string {
		t.Helper()
		if err := writeScreenSnapshot(ctx, d, date, cands, rp, "", funds, ""); err != nil {
			t.Fatalf("写快照失败: %v", err)
		}
		return topNDetail(t, st, date)
	}

	// ① 未观测：无键，且与旧形状逐字节相同（包含 candidates 里也不得出现 fund）。
	off := write(t, nil)
	if strings.Contains(off, "fund") {
		t.Errorf("未观测时载荷不得出现任何 fund 键: %s", off)
	}
	var legacy legacyScreenSnapshot
	if err := json.Unmarshal([]byte(off), &legacy); err != nil {
		t.Fatalf("未观测载荷按旧形状解析失败: %v", err)
	}
	remarshaled, err := json.Marshal(&legacy)
	if err != nil {
		t.Fatalf("旧形状重新序列化失败: %v", err)
	}
	if string(remarshaled) != off {
		t.Errorf("未观测 detail 与旧载荷不逐字节相同:\n实际=%s\n旧形状=%s", off, remarshaled)
	}

	// ② 观测过但 0 有值：键必须在，值自证分母。
	zero := write(t, &dataloader.FinaObservation{ByCode: map[string]model.FinaRecord{}})
	var m map[string]json.RawMessage
	if err := json.Unmarshal([]byte(zero), &m); err != nil {
		t.Fatalf("② 载荷解析失败: %v", err)
	}
	raw, ok := m["fund_brief"]
	if !ok {
		t.Fatalf("② 缺 fund_brief 键（「观测过但 0 有值」塌回了「没观测」）: %s", zero)
	}
	var zeroBrief string
	if err := json.Unmarshal(raw, &zeroBrief); err != nil {
		t.Fatalf("解析 ② 摘要失败: %v", err)
	}
	if !strings.Contains(zeroBrief, "0/2 有值") || strings.Contains(zeroBrief, "0.00%") {
		t.Errorf("② 摘要须报 0/2 且不得把 unknown 按 0 计: %q", zeroBrief)
	}
	// ② 的候选与 ① 完全同形（没有记录就不该有 fund 字段），且两个观测键按序追加在末尾：
	// 把 ② 末尾的 fund_brief / fund_rank_brief 段切掉后必须与 ① 逐字节相同。
	// 用「未观测载荷 + 两个尾部键」重建期望字节：既钉键序（fund_brief 在前），
	// 也钉其余内容（含 candidates）逐字节未动。
	if strings.Contains(zero, `"fund":`) {
		t.Errorf("② 无记录时候选不得带 fund 字段: %s", zero)
	}
	var zeroKeys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(zero), &zeroKeys); err != nil {
		t.Fatalf("② 载荷解析失败: %v", err)
	}
	rankRaw, hasRank := zeroKeys["fund_rank_brief"]
	if !hasRank {
		t.Fatalf("② 缺 fund_rank_brief 键（观测过就必须自证）: %s", zero)
	}
	var rankBrief string
	if err := json.Unmarshal(rankRaw, &rankBrief); err != nil {
		t.Fatalf("解析 ② 排名摘要失败: %v", err)
	}
	if !strings.Contains(rankBrief, "可评分 0/2") || !strings.Contains(rankBrief, "不排名") {
		t.Errorf("② 排名摘要须报可评分 0/2 且不排名: %q", rankBrief)
	}
	expect := off[:len(off)-1] + `,"fund_brief":` + string(zeroKeys["fund_brief"]) +
		`,"fund_rank_brief":` + string(rankRaw) + `}`
	if zero != expect {
		t.Errorf("② 既有内容被改动（应只在末尾按序追加 fund_brief、fund_rank_brief）:\n实际=%s\n期望=%s", zero, expect)
	}

	// ③ 有记录：候选带 fund，nil 指标省略，摘要带中位数。
	one := write(t, &dataloader.FinaObservation{ByCode: map[string]model.FinaRecord{
		"600000.SH": {AnnDate: "20261029", EndDate: "20260930", ROE: fptr(10.5), OrYoy: fptr(12.3)},
	}})
	var snap model.ScreenSnapshot
	if err := json.Unmarshal([]byte(one), &snap); err != nil {
		t.Fatalf("③ 载荷解析失败: %v", err)
	}
	if !strings.Contains(snap.FundBrief, "1/2 有值") || !strings.Contains(snap.FundBrief, "未知 1：600001.SH") {
		t.Errorf("③ 摘要未点名未知票: %q", snap.FundBrief)
	}
	if !strings.Contains(snap.FundBrief, "ROE中位 10.50%") || !strings.Contains(snap.FundBrief, "毛利中位 —") {
		t.Errorf("③ 中位数口径异常（nil 应按 — 不参与）: %q", snap.FundBrief)
	}
	if snap.FundBrief == zeroBrief {
		t.Error("② 与 ③ 摘要相同，0 有值与有记录不可分")
	}
	// ③ 的财务记录缺 GPM ⇒ 缺指标，不得参与影子排名（complete-case 预注册口径）。
	if !strings.Contains(snap.FundRankBrief, "可评分 0/2") || !strings.Contains(snap.FundRankBrief, "缺指标 1、unknown 1") {
		t.Errorf("③ 缺任一指标不得参与排名: %q", snap.FundRankBrief)
	}
	if len(snap.Candidates) != 2 {
		t.Fatalf("候选数 %d", len(snap.Candidates))
	}
	f := snap.Candidates[0].Fund
	if f == nil || f.AnnDate != "20261029" || f.EndDate != "20260930" ||
		f.ROE == nil || *f.ROE != 10.5 || f.OrYoy == nil || *f.OrYoy != 12.3 || f.GPM != nil {
		t.Errorf("③ 候选财务快照异常（PIT 日期/nil 指标落位错误）: %+v", f)
	}
	if snap.Candidates[1].Fund != nil {
		t.Errorf("③ 无记录的候选不得写 fund（unknown 被压成已知）: %+v", snap.Candidates[1].Fund)
	}
	// 候选顺序未被打乱（摘要点名与 candidates 可对照的前提）。
	if snap.Candidates[0].TsCode != "600000.SH" || snap.Candidates[1].TsCode != "600001.SH" {
		t.Errorf("候选顺序被打乱: %+v", snap.Candidates)
	}
}

// TestScreenSnapshotCallSiteDerivesFinaBrief 接线锁：调用 writeScreenSnapshot 的函数体内
// 必须真的发起 LatestFina 观测，且**倒数第二个实参**（funds 位）就是它的结果
// （直接调用或来自它赋值的局部变量）。limitBrief 保持末位，T13 锁不受影响。
//
// 变异对照（落地后逐条实测，任何一条没红就是锁失效）：
//
//	① funds 实参写成 nil                        → 必须红（fund_brief 键永远不出现）
//	② LatestFina 调了但结果没进实参              → 必须红
//	③ 观测整段删掉                              → 必须红（checked==0 与 selector 双兜底）
func TestScreenSnapshotCallSiteDerivesFinaBrief(t *testing.T) {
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
			callsWriter, finaTaken, finaIsFundsArg bool
			argCount                               int
			finaVars                               = map[string]bool{}
		)
		ast.Inspect(fd.Body, func(m ast.Node) bool {
			switch e := m.(type) {
			case *ast.CallExpr:
				if id, ok := e.Fun.(*ast.Ident); ok && id.Name == "writeScreenSnapshot" {
					callsWriter = true
					argCount = len(e.Args)
					if len(e.Args) >= 2 {
						finaIsFundsArg = isFinaArg(e.Args[len(e.Args)-2], finaVars)
					}
				} else if sel, ok := e.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "LatestFina" {
					finaTaken = true
				}
			case *ast.AssignStmt:
				call, ok := rhsCall(e.Rhs)
				if !ok {
					return true
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); !ok || sel.Sel.Name != "LatestFina" {
					return true
				}
				finaTaken = true
				for _, l := range e.Lhs {
					if id, ok := l.(*ast.Ident); ok {
						finaVars[id.Name] = true
					}
				}
			}
			return true
		})
		if !callsWriter {
			return true
		}
		checked++
		if !finaTaken {
			t.Errorf("%s 调用了 writeScreenSnapshot 却没发起 LatestFina ⇒ 财务影子永不观测", fd.Name.Name)
		}
		if !finaIsFundsArg {
			t.Errorf("%s 传给 writeScreenSnapshot 的第 %d 个实参（funds 位）不是 LatestFina 的结果 ⇒ 接线错位或被写成常量",
				fd.Name.Name, argCount-1)
		}
		return true
	})
	if checked == 0 {
		t.Fatal("pipeline.go 里找不到 writeScreenSnapshot 调用点：接线锁本身失效了（改名/搬走也要有人发现）")
	}
}

// isFinaArg funds 位实参是否来自 LatestFina：直接调用，或名字来自上面登记过的局部变量。
func isFinaArg(e ast.Expr, finaVars map[string]bool) bool {
	switch v := e.(type) {
	case *ast.CallExpr:
		sel, ok := v.Fun.(*ast.SelectorExpr)
		return ok && sel.Sel.Name == "LatestFina"
	case *ast.Ident:
		return finaVars[v.Name]
	}
	return false
}
