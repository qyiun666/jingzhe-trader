package dataloader

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"jingzhe-trader/internal/model"
	"jingzhe-trader/internal/store"
)

const missingAdjDate = "20260901"

// adjStubMissing 造 n 只票的完整交易日，其中前 missing 只没有 adj_factor
// （模拟新股首日上游 adj_factor 晚于 daily 落库）；第一只固定为 920097.BJ。
func adjStubMissing(n, missing int) ([]string, *quoteStub) {
	stub := &quoteStub{}
	codes := make([]string, n)
	for i := 0; i < n; i++ {
		if i == 0 {
			codes[i] = "920097.BJ"
		} else {
			codes[i] = fmt.Sprintf("600%03d.SH", i)
		}
		stub.daily = append(stub.daily, []interface{}{codes[i], missingAdjDate, 10.0, 1.0, 9.9, 10.1, 9.8})
		stub.basic = append(stub.basic, []interface{}{codes[i], 1.0, 10.0, 1.0, 10000.0})
		if i >= missing {
			stub.adj = append(stub.adj, []interface{}{codes[i], missingAdjDate, 1.0})
		}
		stub.limit = append(stub.limit, []interface{}{codes[i], missingAdjDate, 11.0, 9.0})
	}
	stub.suspend = [][]interface{}{{codes[n-1]}}
	return codes, stub
}

// TestSyncOneDaySingleMissingAdjDegrades 单个新股缺复权因子（新股首日现场）：
// 该票按 unknown 跳过（不写错误价的 bar、不更新 quote），其余票照常落库，
// 估值与停牌等后续步骤照常执行。
func TestSyncOneDaySingleMissingAdjDegrades(t *testing.T) {
	ctx := context.Background()
	codes, stub := adjStubMissing(30, 1)
	d, st := newQuoteDataloader(t, stub)
	rc := st.MarketRepo()
	if err := rc.UpsertStockBasic(ctx, model.StockBasic{
		TsCode: "600001.SH", Name: "测试股", Industry: "测试", ListStatus: "L"}); err != nil {
		t.Fatalf("造 stock_basic 失败: %v", err)
	}

	if err := d.syncOneDay(ctx, rc, missingAdjDate); err != nil {
		t.Fatalf("单票缺复权因子不应阻断整日: %v", err)
	}

	var n int
	if err := st.ReadDB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM daily_bar WHERE trade_date=?`, missingAdjDate).Scan(&n); err != nil {
		t.Fatalf("数行失败: %v", err)
	}
	if n != len(codes)-1 {
		t.Errorf("daily_bar %d 行，期望 %d（缺因子票被跳过）", n, len(codes)-1)
	}
	if _, ok := readBar(t, st, "920097.BJ", missingAdjDate); ok {
		t.Error("920097.BJ 缺复权因子却写进了 daily_bar（错误价 bar）")
	}
	row, ok := readBar(t, st, "600001.SH", missingAdjDate)
	if !ok {
		t.Fatal("600001.SH 未写入")
	}
	if row.Close != 1000 || row.RawClose != 1000 {
		t.Errorf("600001.SH close/raw_close = %d/%d，期望 1000/1000", row.Close, row.RawClose)
	}

	// 估值与停牌后续步骤照常执行。
	var valDate string
	if err := st.ReadDB().QueryRowContext(ctx,
		`SELECT val_date FROM stock_basic WHERE ts_code='600001.SH'`).Scan(&valDate); err != nil {
		t.Fatalf("读估值截面失败: %v", err)
	}
	if valDate != missingAdjDate {
		t.Errorf("val_date = %q，期望 %s（估值步骤被阻断）", valDate, missingAdjDate)
	}
	var susp string
	if err := st.ReadDB().QueryRowContext(ctx,
		`SELECT value FROM config_kv WHERE key=?`, "suspend:"+missingAdjDate).Scan(&susp); err != nil {
		t.Fatalf("读停牌集合失败: %v", err)
	}
	if susp != codes[len(codes)-1] {
		t.Errorf("停牌集合 = %q，期望 %q", susp, codes[len(codes)-1])
	}
}

// TestSyncDailySingleMissingAdjStillSyncsIndex 单票缺因子不阻断 SyncDaily 的最后一步：
// 收盘链的大盘指数均线窗口照常补齐。
func TestSyncDailySingleMissingAdjStillSyncsIndex(t *testing.T) {
	ctx := context.Background()
	_, stub := adjStubMissing(30, 1)
	base := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	for i := store.MarketMAWindow - 1; i >= 0; i-- {
		dt := base.AddDate(0, 0, -i).Format("20060102")
		stub.index = append(stub.index, []interface{}{store.MarketIndex, dt, 3992.54})
	}
	d, st := newQuoteDataloader(t, stub)
	rc := st.MarketRepo()
	for i := store.MarketMAWindow - 1; i >= 0; i-- {
		dt := base.AddDate(0, 0, -i).Format("20060102")
		if err := rc.UpsertCal(ctx, store.CalRow{CalDate: dt, IsOpen: true}); err != nil {
			t.Fatalf("写日历失败: %v", err)
		}
	}

	if err := d.SyncDaily(ctx, missingAdjDate, 0); err != nil {
		t.Fatalf("SyncDaily 因单票缺复权因子失败: %v", err)
	}
	if _, ok := readBar(t, st, "920097.BJ", missingAdjDate); ok {
		t.Error("920097.BJ 缺复权因子却写进了 daily_bar")
	}
	if _, ok := readBar(t, st, "600001.SH", missingAdjDate); !ok {
		t.Error("600001.SH 未写入")
	}
	var idxCount int
	if err := st.ReadDB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM daily_bar WHERE ts_code=?`, store.MarketIndex).Scan(&idxCount); err != nil {
		t.Fatalf("数指数行失败: %v", err)
	}
	if idxCount != store.MarketMAWindow {
		t.Errorf("指数日线 %d 行，期望 %d（指数步骤被阻断）", idxCount, store.MarketMAWindow)
	}
}

// TestSyncOneDayLargeMissingAdjStillFails 大面积缺复权因子（>5%）仍判失败：
// 上游 adj_factor 整体缺档时不得静默丢掉全市场。
func TestSyncOneDayLargeMissingAdjStillFails(t *testing.T) {
	ctx := context.Background()
	codes, stub := adjStubMissing(30, 10)
	d, st := newQuoteDataloader(t, stub)
	rc := st.MarketRepo()
	if err := rc.UpsertStockBasic(ctx, model.StockBasic{
		TsCode: "600010.SH", Name: "测试股", Industry: "测试", ListStatus: "L"}); err != nil {
		t.Fatalf("造 stock_basic 失败: %v", err)
	}

	err := d.syncOneDay(ctx, rc, missingAdjDate)
	if err == nil {
		t.Fatal("10/30 缺复权因子应返回错误，不能静默放行")
	}
	if !strings.Contains(err.Error(), "10/30") || !strings.Contains(err.Error(), "缺复权因子") {
		t.Errorf("错误信息未给缺失数量: %v", err)
	}
	if !strings.Contains(err.Error(), strings.Join(codes[:5], ",")) {
		t.Errorf("错误信息未列出前 5 只缺因子代码: %v", err)
	}
	var valDate sql.NullString
	if err := st.ReadDB().QueryRowContext(ctx,
		`SELECT val_date FROM stock_basic WHERE ts_code='600010.SH'`).Scan(&valDate); err != nil {
		t.Fatalf("读估值截面失败: %v", err)
	}
	if valDate.Valid {
		t.Errorf("失败后估值步骤不应写入，val_date = %q", valDate.String)
	}

	// adj_factor 全空（上游整列缺档）同样必须失败。
	_, stubAll := adjStubMissing(30, 30)
	dAll, stAll := newQuoteDataloader(t, stubAll)
	if err := dAll.syncOneDay(ctx, stAll.MarketRepo(), missingAdjDate); err == nil {
		t.Error("adj_factor 全空应返回错误")
	}
}

// TestSyncOneDayMissingAdjAtThresholdBoundary 缺失比例恰好 5%（20 只缺 1 只）视为可降级：
// 判据是严格大于阈值（>5%）才失败，边界点必须放行。
func TestSyncOneDayMissingAdjAtThresholdBoundary(t *testing.T) {
	ctx := context.Background()
	_, stub := adjStubMissing(20, 1)
	d, st := newQuoteDataloader(t, stub)
	if err := d.syncOneDay(ctx, st.MarketRepo(), missingAdjDate); err != nil {
		t.Fatalf("20 只缺 1 只（恰好 5%%）应降级放行，实际失败: %v", err)
	}
	var n int
	if err := st.ReadDB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM daily_bar WHERE trade_date=?`, missingAdjDate).Scan(&n); err != nil {
		t.Fatalf("数行失败: %v", err)
	}
	if n != 19 {
		t.Errorf("daily_bar %d 行，期望 19（缺因子票跳过）", n)
	}
}
