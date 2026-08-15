package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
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

func TestCountRoleRestriction(t *testing.T) {
	a := countTestApp(t)
	for _, role := range []string{"admin", "manager", "staff"} {
		rr := countSend(a, http.MethodPost, "/api/count_batches", fmt.Sprintf(`{"role":%q,"actor":"x","owner":"keeper","count_date":"2026-08-15"}`, role))
		if rr.Code != 403 || !bytes.Contains(rr.Body.Bytes(), []byte("warehouse manager role required")) {
			t.Fatalf("role %s should be forbidden: %d %s", role, rr.Code, rr.Body.String())
		}
	}
	rr := countSend(a, http.MethodPost, "/api/count_batches", `{"role":"warehouse_manager","actor":"keeper","owner":"keeper","count_date":"2026-08-15"}`)
	if rr.Code != 201 {
		t.Fatalf("warehouse_manager should create batch: %d %s", rr.Code, rr.Body.String())
	}
}

func TestCountDetailStrictTypeValidation(t *testing.T) {
	a := countTestApp(t)
	item := countCreateItem(t, a, "A4纸", 10)
	batch := countCreateBatch(t, a, "keeper", "2026-08-15")
	base := fmt.Sprintf("/api/count_batches/%d/details", batch)
	cases := []struct {
		body string
		msg  string
	}{
		{fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":7.5}`, item), "actual_stock must be a non-negative integer"},
		{fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":"7"}`, item), "actual_stock must be a non-negative integer"},
		{`{"role":"warehouse_manager","actor":"keeper","item_id":"5","actual_stock":7}`, "item_id must be a positive integer"},
		{`{"role":"warehouse_manager","actor":"keeper","item_id":5.5,"actual_stock":7}`, "item_id must be a positive integer"},
	}
	for _, c := range cases {
		rr := countSend(a, http.MethodPost, base, c.body)
		if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte(c.msg)) {
			t.Fatalf("expected 400 %q: %d %s", c.msg, rr.Code, rr.Body.String())
		}
	}
}

func TestConfirmRecomputesBookStock(t *testing.T) {
	a := countTestApp(t)
	item := countCreateItem(t, a, "笔", 10)
	batch := countCreateBatch(t, a, "keeper", "2026-08-15")
	rr := countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":7}`, item))
	if rr.Code != 201 || !bytes.Contains(rr.Body.Bytes(), []byte(`"difference":-3`)) {
		t.Fatalf("add detail: %d %s", rr.Code, rr.Body.String())
	}
	// stock changes between detail entry and confirmation
	rr = countSend(a, http.MethodPatch, fmt.Sprintf("/api/items/%d", item), `{"name":"笔","actor":"admin","payload":{"stock":12}}`)
	if rr.Code != 200 {
		t.Fatalf("adjust item: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/confirm", batch), `{"role":"warehouse_manager","actor":"keeper"}`)
	if rr.Code != 200 {
		t.Fatalf("confirm: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodGet, fmt.Sprintf("/api/items/%d", item), "")
	if !bytes.Contains(rr.Body.Bytes(), []byte(`"stock":7`)) {
		t.Fatalf("item stock should be actual 7: %s", rr.Body.String())
	}
	// stock log difference must reflect confirm-time book stock (12), not the
	// stale book stock (10) captured at detail entry.
	rr = countSend(a, http.MethodGet, "/api/stock_logs?size=100", "")
	if !bytes.Contains(rr.Body.Bytes(), []byte(`"book_stock":12`)) || !bytes.Contains(rr.Body.Bytes(), []byte(`"difference":-5`)) {
		t.Fatalf("stock log should reflect recomputed book stock: %s", rr.Body.String())
	}
}

func TestConfirmCountBatchConcurrentDoesNotDoubleApply(t *testing.T) {
	a := countTestApp(t)
	item := countCreateItem(t, a, "笔", 10)
	batch := countCreateBatch(t, a, "keeper", "2026-08-15")
	countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":7}`, item))

	const n = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	codes := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			rr := countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/confirm", batch), `{"role":"warehouse_manager","actor":"keeper"}`)
			codes[i] = rr.Code
		}(i)
	}
	close(start)
	wg.Wait()

	success := 0
	for _, c := range codes {
		if c == 200 {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("expected exactly 1 successful confirm, got %d: %v", success, codes)
	}
	rr := countSend(a, http.MethodGet, fmt.Sprintf("/api/items/%d", item), "")
	if !bytes.Contains(rr.Body.Bytes(), []byte(`"stock":7`)) {
		t.Fatalf("item stock should be 7: %s", rr.Body.String())
	}
	var logs int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM records WHERE kind='stock_logs'`).Scan(&logs)
	if logs != 1 {
		t.Fatalf("expected 1 stock log, got %d", logs)
	}
	var audits int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='confirm_count_batch'`).Scan(&audits)
	if audits != 1 {
		t.Fatalf("expected 1 confirm audit log, got %d", audits)
	}
}

func TestUpdateAndDeleteCountDetail(t *testing.T) {
	a := countTestApp(t)
	item1 := countCreateItem(t, a, "笔", 10)
	item2 := countCreateItem(t, a, "本", 5)
	batch := countCreateBatch(t, a, "keeper", "2026-08-15")
	rr := countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":7}`, item1))
	did := countID(t, rr)
	countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":5}`, item2))

	// modify first detail: actual 7 -> 12, difference recomputed to +2
	rr = countSend(a, http.MethodPatch, fmt.Sprintf("/api/count_batches/%d/details/%d", batch, did), `{"role":"warehouse_manager","actor":"keeper","actual_stock":12,"handling_note":"多 2"}`)
	if rr.Code != 200 || !bytes.Contains(rr.Body.Bytes(), []byte(`"difference":2`)) || !bytes.Contains(rr.Body.Bytes(), []byte(`"actual_stock":12`)) {
		t.Fatalf("update detail: %d %s", rr.Code, rr.Body.String())
	}

	// delete first detail
	rr = countSend(a, http.MethodDelete, fmt.Sprintf("/api/count_batches/%d/details/%d?role=warehouse_manager&actor=keeper", batch, did), "")
	if rr.Code != 200 {
		t.Fatalf("delete detail: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodGet, fmt.Sprintf("/api/count_batches/%d", batch), "")
	if bytes.Contains(rr.Body.Bytes(), []byte(fmt.Sprintf(`"item_id":%d`, item1))) {
		t.Fatalf("detail should be deleted: %s", rr.Body.String())
	}

	// re-adding a detail must not reuse the deleted id
	rr = countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":3}`, item1))
	newID := countID(t, rr)
	if newID == did {
		t.Fatalf("new detail id should not reuse deleted id: new=%d deleted=%d", newID, did)
	}

	// Duplicate items are rejected so a batch cannot contain conflicting details.
	rr = countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":4}`, item1))
	if rr.Code != http.StatusConflict || !bytes.Contains(rr.Body.Bytes(), []byte("detail_already_exists")) {
		t.Fatalf("duplicate item detail: %d %s", rr.Code, rr.Body.String())
	}

	// Deleting the highest id must not allow that id to be reused.
	rr = countSend(a, http.MethodDelete, fmt.Sprintf("/api/count_batches/%d/details/%d?role=warehouse_manager&actor=keeper", batch, newID), "")
	if rr.Code != 200 {
		t.Fatalf("delete highest detail: %d %s", rr.Code, rr.Body.String())
	}
	rr = countSend(a, http.MethodPost, fmt.Sprintf("/api/count_batches/%d/details", batch), fmt.Sprintf(`{"role":"warehouse_manager","actor":"keeper","item_id":%d,"actual_stock":3}`, item1))
	if newest := countID(t, rr); newest <= newID {
		t.Fatalf("detail ids must increase after deleting highest id: old=%d new=%d", newID, newest)
	}
}
