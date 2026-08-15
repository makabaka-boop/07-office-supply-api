package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

func countTestApp(t *testing.T) *app {
	t.Helper()
	os.Setenv("DB_PATH", t.TempDir()+"/app.db")
	a, err := newApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.db.Close() })
	return a
}

func countSend(a *app, method, path, body string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, path, nil)
	} else {
		r = httptest.NewRequest(method, path, bytes.NewBufferString(body))
	}
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, r)
	return rr
}

func countID(t *testing.T, rr *httptest.ResponseRecorder) int {
	t.Helper()
	var res struct {
		Data struct {
			ID int `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	return res.Data.ID
}

func countCreateItem(t *testing.T, a *app, name string, stock int) int {
	t.Helper()
	rr := countSend(a, http.MethodPost, "/api/items", fmt.Sprintf(`{"name":"%s","actor":"admin","payload":{"stock":%d,"category":"办公文具"}}`, name, stock))
	if rr.Code != 201 {
		t.Fatalf("create item: %d %s", rr.Code, rr.Body.String())
	}
	return countID(t, rr)
}

func countCreateBatch(t *testing.T, a *app, owner, date string) int {
	t.Helper()
	rr := countSend(a, http.MethodPost, "/api/count_batches", fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","owner":"%s","count_date":"%s","remark":"月度盘点"}`, owner, date))
	if rr.Code != 201 {
		t.Fatalf("create batch: %d %s", rr.Code, rr.Body.String())
	}
	return countID(t, rr)
}

func TestCountBatchCreateListDetailAndFilters(t *testing.T) {
	a := countTestApp(t)
	id := countCreateBatch(t, a, "keeper", "2026-08-15")

	rr := countSend(a, http.MethodGet, "/api/count_batches?owner=keeper&count_date=2026-08-15&status=draft", "")
	if rr.Code != 200 || !bytes.Contains(rr.Body.Bytes(), []byte(`"total":1`)) {
		t.Fatalf("list filter: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodGet, fmt.Sprintf("/api/count_batches/%d", id), "")
	if rr.Code != 200 || !bytes.Contains(rr.Body.Bytes(), []byte(`"status":"draft"`)) || !bytes.Contains(rr.Body.Bytes(), []byte(`"details":[]`)) {
		t.Fatalf("detail: %d %s", rr.Code, rr.Body.String())
	}
}

func TestCountBatchRoleBoundaryAndStrictDetailValidation(t *testing.T) {
	a := countTestApp(t)
	item := countCreateItem(t, a, "直尺", 10)

	rr := countSend(a, http.MethodPost, "/api/count_batches", `{"role":"admin","actor":"admin","owner":"admin","count_date":"2026-08-15"}`)
	if rr.Code != 403 {
		t.Fatalf("admin should not create count batch: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodPost, "/api/count_batches", `{"role":"仓库管理员","actor":"keeper","owner":"keeper","count_date":"2026-08-15"}`)
	if rr.Code != 201 {
		t.Fatalf("warehouse admin create batch: %d %s", rr.Code, rr.Body.String())
	}
	batch := countID(t, rr)

	rr = countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), `{"role":"warehouse_manager","actor":"keeper","item_id":"1","actual_stock":1.5}`)
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("item_id must be integer")) || !bytes.Contains(rr.Body.Bytes(), []byte("actual_stock must be integer")) {
		t.Fatalf("strict validation failed: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"admin","actor":"admin","item_id":%d,"actual_stock":9}`, item))
	if rr.Code != 403 {
		t.Fatalf("admin should not add detail: %d %s", rr.Code, rr.Body.String())
	}
}

func TestCountDetailValidationAndSystemDifference(t *testing.T) {
	a := countTestApp(t)
	item := countCreateItem(t, a, "A4纸", 10)
	batch := countCreateBatch(t, a, "keeper", "2026-08-15")

	rr := countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":-1}`, item))
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("actual_stock must be")) {
		t.Fatalf("actual stock validation: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), `{"role":"warehouse_manager","actor":"keeper","item_id":9999,"actual_stock":1}`)
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("item not found")) {
		t.Fatalf("item validation: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":7,"difference":999,"handling_note":"少 3"}`, item))
	if rr.Code != 201 {
		t.Fatalf("add detail: %d %s", rr.Code, rr.Body.String())
	}
	if !bytes.Contains(rr.Body.Bytes(), []byte(`"book_stock":10`)) || !bytes.Contains(rr.Body.Bytes(), []byte(`"difference":-3`)) {
		t.Fatalf("difference should be system calculated: %s", rr.Body.String())
	}
}

func TestDraftCountDetailCanBeUpdatedAndDeleted(t *testing.T) {
	a := countTestApp(t)
	item := countCreateItem(t, a, "档案袋", 10)
	batch := countCreateBatch(t, a, "keeper", "2026-08-15")

	rr := countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":7}`, item))
	if rr.Code != 201 {
		t.Fatalf("add detail: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodPatch, fmt.Sprintf("/api/count_batches/%d/details/1", batch), `{"role":"warehouse_manager","actor":"keeper","actual_stock":9,"handling_note":"修正录入"}`)
	if rr.Code != 200 || !bytes.Contains(rr.Body.Bytes(), []byte(`"actual_stock":9`)) || !bytes.Contains(rr.Body.Bytes(), []byte(`"difference":-1`)) {
		t.Fatalf("update detail: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":8}`, item))
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("already has count detail")) {
		t.Fatalf("duplicate detail should fail: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodDelete, fmt.Sprintf("/api/count_batches/%d/details/1?role=warehouse_manager", batch), "")
	if rr.Code != 200 {
		t.Fatalf("delete detail: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodGet, fmt.Sprintf("/api/count_batches/%d", batch), "")
	if !bytes.Contains(rr.Body.Bytes(), []byte(`"details":[]`)) {
		t.Fatalf("detail should be deleted: %s", rr.Body.String())
	}
}

func TestConfirmCountBatchUpdatesStockLogsAndStats(t *testing.T) {
	a := countTestApp(t)
	item1 := countCreateItem(t, a, "笔", 10)
	item2 := countCreateItem(t, a, "本", 5)
	batch := countCreateBatch(t, a, "keeper", "2026-08-15")
	countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":7,"handling_note":"少 3"}`, item1))
	countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":5}`, item2))

	rr := countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/confirm", batch), `{"role":"warehouse_manager","actor":"keeper"}`)
	if rr.Code != 200 {
		t.Fatalf("confirm: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodGet, fmt.Sprintf("/api/items/%d", item1), "")
	if !bytes.Contains(rr.Body.Bytes(), []byte(`"stock":7`)) {
		t.Fatalf("item stock should update: %s", rr.Body.String())
	}
	rr = countSend(a, http.MethodGet, "/api/stock_logs?size=100", "")
	if !bytes.Contains(rr.Body.Bytes(), []byte(`"batch_id"`)) || !bytes.Contains(rr.Body.Bytes(), []byte(`"difference":-3`)) {
		t.Fatalf("stock log missing: %s", rr.Body.String())
	}
	rr = countSend(a, http.MethodGet, "/api/stats", "")
	if !bytes.Contains(rr.Body.Bytes(), []byte(`"latest_count_difference_qty":3`)) || !bytes.Contains(rr.Body.Bytes(), []byte(`"latest_count_difference_item_count":1`)) {
		t.Fatalf("stats missing latest count diff: %s", rr.Body.String())
	}
}

func TestConfirmCountBatchRecomputesCurrentBookStock(t *testing.T) {
	a := countTestApp(t)
	item := countCreateItem(t, a, "墨盒", 10)
	batch := countCreateBatch(t, a, "keeper", "2026-08-15")
	countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":7,"handling_note":"确认时重算"}`, item))

	rr := countSend(a, http.MethodPatch, fmt.Sprintf("/api/items/%d", item), `{"name":"墨盒","status":"active","actor":"admin","payload":{"stock":8,"category":"办公文具"}}`)
	if rr.Code != 200 {
		t.Fatalf("change item stock before confirm: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/confirm", batch), `{"role":"warehouse_manager","actor":"keeper"}`)
	if rr.Code != 200 {
		t.Fatalf("confirm: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodGet, "/api/stock_logs?size=100", "")
	if !bytes.Contains(rr.Body.Bytes(), []byte(`"book_stock":8`)) || !bytes.Contains(rr.Body.Bytes(), []byte(`"difference":-1`)) {
		t.Fatalf("stock log should use current book stock: %s", rr.Body.String())
	}
	rr = countSend(a, http.MethodGet, fmt.Sprintf("/api/count_batches/%d", batch), "")
	if !bytes.Contains(rr.Body.Bytes(), []byte(`"book_stock":8`)) || !bytes.Contains(rr.Body.Bytes(), []byte(`"difference":-1`)) {
		t.Fatalf("confirmed detail should be recomputed: %s", rr.Body.String())
	}
}

func TestConfirmedCountBatchCannotBeEdited(t *testing.T) {
	a := countTestApp(t)
	item := countCreateItem(t, a, "订书钉", 4)
	batch := countCreateBatch(t, a, "keeper", "2026-08-15")
	countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":6}`, item))
	rr := countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/confirm", batch), `{"role":"warehouse_manager","actor":"keeper"}`)
	if rr.Code != 200 {
		t.Fatalf("confirm: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodPatch, fmt.Sprintf("/api/count_batches/%d", batch), `{"role":"warehouse_manager","actor":"keeper","remark":"改备注"}`)
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("confirmed batch cannot be edited")) {
		t.Fatalf("confirmed update should fail: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":6}`, item))
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("confirmed batch cannot be edited")) {
		t.Fatalf("confirmed add detail should fail: %d %s", rr.Code, rr.Body.String())
	}
}

func TestVoidCountBatchRequiresReasonAndAudits(t *testing.T) {
	a := countTestApp(t)
	batch := countCreateBatch(t, a, "keeper", "2026-08-15")
	rr := countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/void", batch), `{"role":"warehouse_manager","actor":"keeper"}`)
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("reason is required")) {
		t.Fatalf("void reason validation: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/void", batch), `{"role":"warehouse_manager","actor":"keeper","reason":"重复批次"}`)
	if rr.Code != 200 {
		t.Fatalf("void: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodGet, fmt.Sprintf("/api/count_batches/%d", batch), "")
	if !bytes.Contains(rr.Body.Bytes(), []byte(`"status":"voided"`)) || !bytes.Contains(rr.Body.Bytes(), []byte("重复批次")) {
		t.Fatalf("void detail missing: %s", rr.Body.String())
	}
	var n int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='void_count_batch' AND kind='count_batches'`).Scan(&n)
	if n != 1 {
		t.Fatalf("void audit count: want 1 got %d", n)
	}
}
