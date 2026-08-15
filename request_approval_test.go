package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"
)

func reqTestApp(t *testing.T) *app {
	t.Helper()
	os.Setenv("DB_PATH", t.TempDir()+"/app.db")
	a, err := newApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.db.Close() })
	return a
}

func reqSend(a *app, method, path, body string) *httptest.ResponseRecorder {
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

func respID(t *testing.T, rr *httptest.ResponseRecorder) int {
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

func reqCreateStaff(t *testing.T, a *app, name, status string) int {
	t.Helper()
	rr := reqSend(a, http.MethodPost, "/api/staff", fmt.Sprintf(`{"name":"%s","status":"%s","actor":"admin"}`, name, status))
	if rr.Code != 201 {
		t.Fatalf("create staff: %d %s", rr.Code, rr.Body.String())
	}
	return respID(t, rr)
}

func reqCreateItem(t *testing.T, a *app, name string, stock int) int {
	t.Helper()
	rr := reqSend(a, http.MethodPost, "/api/items", fmt.Sprintf(`{"name":"%s","actor":"admin","payload":{"stock":%d,"category":"办公文具"}}`, name, stock))
	if rr.Code != 201 {
		t.Fatalf("create item: %d %s", rr.Code, rr.Body.String())
	}
	return respID(t, rr)
}

func reqCreateRequest(t *testing.T, a *app, applicant string, staffID, itemID, qty int) int {
	t.Helper()
	body := fmt.Sprintf(`{"actor":"%s","staff_id":%d,"applicant":"%s","item_id":%d,"quantity":%d}`, applicant, staffID, applicant, itemID, qty)
	rr := reqSend(a, http.MethodPost, "/api/requests", body)
	if rr.Code != 201 {
		t.Fatalf("create request: %d %s", rr.Code, rr.Body.String())
	}
	return respID(t, rr)
}

func TestRequestApprovalDecrementsStockAndWritesLog(t *testing.T) {
	a := reqTestApp(t)
	staff := reqCreateStaff(t, a, "张三", "active")
	item := reqCreateItem(t, a, "A4纸", 10)
	requestID := reqCreateRequest(t, a, "u1001", staff, item, 3)

	dup := reqSend(a, http.MethodPost, "/api/requests", fmt.Sprintf(`{"actor":"u1001","staff_id":%d,"applicant":"u1001","item_id":%d,"quantity":1}`, staff, item))
	if dup.Code != 400 || !bytes.Contains(dup.Body.Bytes(), []byte("pending request already exists")) {
		t.Fatalf("duplicate pending should fail: %d %s", dup.Code, dup.Body.String())
	}

	rr := reqSend(a, http.MethodPost, fmt.Sprintf("/api/requests/%d/approve", requestID), `{"role":"warehouse_manager","actor":"keeper","approval_remark":"同意领用"}`)
	if rr.Code != 200 {
		t.Fatalf("approve: %d %s", rr.Code, rr.Body.String())
	}

	rr = reqSend(a, http.MethodGet, fmt.Sprintf("/api/items/%d", item), "")
	var itemRes struct {
		Data struct {
			Payload map[string]any `json:"payload"`
		} `json:"data"`
	}
	json.Unmarshal(rr.Body.Bytes(), &itemRes)
	if got := int(itemRes.Data.Payload["stock"].(float64)); got != 7 {
		t.Fatalf("stock after approval: want 7 got %d", got)
	}

	rr = reqSend(a, http.MethodGet, fmt.Sprintf("/api/requests/%d", requestID), "")
	var detail struct {
		Data struct {
			Status           string           `json:"status"`
			ApprovalInfo     map[string]any   `json:"approval_info"`
			InventoryChanges []map[string]any `json:"inventory_changes"`
		} `json:"data"`
	}
	json.Unmarshal(rr.Body.Bytes(), &detail)
	if detail.Data.Status != "approved" || detail.Data.ApprovalInfo["approver"] != "keeper" || detail.Data.ApprovalInfo["approval_remark"] != "同意领用" {
		t.Fatalf("approval detail not populated: %+v", detail.Data)
	}
	if len(detail.Data.InventoryChanges) != 1 {
		t.Fatalf("inventory changes: want 1 got %d", len(detail.Data.InventoryChanges))
	}
	payload := detail.Data.InventoryChanges[0]["payload"].(map[string]any)
	if int(payload["change"].(float64)) != -3 || int(payload["after_stock"].(float64)) != 7 {
		t.Fatalf("stock log payload wrong: %+v", payload)
	}
}

func TestRejectRequiresReasonAndStoresApprovalInfo(t *testing.T) {
	a := reqTestApp(t)
	staff := reqCreateStaff(t, a, "李四", "enabled")
	item := reqCreateItem(t, a, "签字笔", 8)
	requestID := reqCreateRequest(t, a, "u2001", staff, item, 2)

	rr := reqSend(a, http.MethodPost, fmt.Sprintf("/api/requests/%d/reject", requestID), `{"role":"admin","actor":"boss"}`)
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("reject_reason")) {
		t.Fatalf("reject without reason should fail: %d %s", rr.Code, rr.Body.String())
	}
	rr = reqSend(a, http.MethodPost, fmt.Sprintf("/api/requests/%d/reject", requestID), `{"role":"admin","actor":"boss","reject_reason":"超出预算"}`)
	if rr.Code != 200 {
		t.Fatalf("reject: %d %s", rr.Code, rr.Body.String())
	}

	rr = reqSend(a, http.MethodGet, fmt.Sprintf("/api/requests/%d", requestID), "")
	if !bytes.Contains(rr.Body.Bytes(), []byte("rejected")) || !bytes.Contains(rr.Body.Bytes(), []byte("超出预算")) {
		t.Fatalf("reject detail missing info: %s", rr.Body.String())
	}
}

func TestCancelOnlyApplicantPendingRequest(t *testing.T) {
	a := reqTestApp(t)
	staff := reqCreateStaff(t, a, "王五", "active")
	item := reqCreateItem(t, a, "胶带", 6)
	requestID := reqCreateRequest(t, a, "u3001", staff, item, 1)

	rr := reqSend(a, http.MethodPost, fmt.Sprintf("/api/requests/%d/cancel", requestID), `{"actor":"other","cancel_note":"不要了"}`)
	if rr.Code != 403 {
		t.Fatalf("other cancel should be forbidden: %d %s", rr.Code, rr.Body.String())
	}
	rr = reqSend(a, http.MethodPost, fmt.Sprintf("/api/requests/%d/cancel", requestID), `{"actor":"u3001","cancel_note":"重复提交"}`)
	if rr.Code != 200 {
		t.Fatalf("cancel: %d %s", rr.Code, rr.Body.String())
	}
	rr = reqSend(a, http.MethodPost, fmt.Sprintf("/api/requests/%d/approve", requestID), `{"role":"admin","actor":"boss"}`)
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("request must be pending")) {
		t.Fatalf("approve canceled should fail: %d %s", rr.Code, rr.Body.String())
	}
	rr = reqSend(a, http.MethodGet, fmt.Sprintf("/api/requests/%d", requestID), "")
	if !bytes.Contains(rr.Body.Bytes(), []byte("canceled")) || !bytes.Contains(rr.Body.Bytes(), []byte("重复提交")) {
		t.Fatalf("cancel detail missing note: %s", rr.Body.String())
	}
}

func TestRequestListFilters(t *testing.T) {
	a := reqTestApp(t)
	staff1 := reqCreateStaff(t, a, "赵六", "active")
	staff2 := reqCreateStaff(t, a, "钱七", "active")
	item1 := reqCreateItem(t, a, "回形针", 20)
	item2 := reqCreateItem(t, a, "文件夹", 20)
	reqCreateRequest(t, a, "u4001", staff1, item1, 1)
	reqCreateRequest(t, a, "u4002", staff2, item2, 2)

	today := time.Now().Format("2006-01-02")
	cases := []string{
		"/api/requests?applicant=u4001",
		fmt.Sprintf("/api/requests?item_id=%d", item2),
		"/api/requests?status=pending",
		"/api/requests?application_date=" + today,
	}
	for _, path := range cases {
		rr := reqSend(a, http.MethodGet, path, "")
		if rr.Code != 200 {
			t.Fatalf("%s: %d %s", path, rr.Code, rr.Body.String())
		}
		if !bytes.Contains(rr.Body.Bytes(), []byte(`"code":0`)) || !bytes.Contains(rr.Body.Bytes(), []byte(`"items"`)) {
			t.Fatalf("response structure mismatch for %s: %s", path, rr.Body.String())
		}
	}
}

func TestRequestCreateValidation(t *testing.T) {
	a := reqTestApp(t)
	disabled := reqCreateStaff(t, a, "停用员工", "disabled")
	active := reqCreateStaff(t, a, "启用员工", "active")
	item := reqCreateItem(t, a, "便签", 5)

	rr := reqSend(a, http.MethodPost, "/api/requests", fmt.Sprintf(`{"actor":"u5001","staff_id":%d,"item_id":%d,"quantity":1}`, disabled, item))
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("staff must be enabled")) {
		t.Fatalf("disabled staff validation: %d %s", rr.Code, rr.Body.String())
	}
	rr = reqSend(a, http.MethodPost, "/api/requests", fmt.Sprintf(`{"actor":"u5002","staff_id":%d,"item_id":%d,"quantity":0}`, active, item))
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("quantity must be positive")) {
		t.Fatalf("quantity validation: %d %s", rr.Code, rr.Body.String())
	}
	rr = reqSend(a, http.MethodDelete, fmt.Sprintf("/api/items/%d?actor=admin", item), "")
	if rr.Code != 200 {
		t.Fatalf("archive item: %d %s", rr.Code, rr.Body.String())
	}
	rr = reqSend(a, http.MethodPost, "/api/requests", fmt.Sprintf(`{"actor":"u5002","staff_id":%d,"item_id":%d,"quantity":1}`, active, item))
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("item not found or archived")) {
		t.Fatalf("archived item validation: %d %s", rr.Code, rr.Body.String())
	}
}

func TestCancelRejectsStaffIdAsActor(t *testing.T) {
	a := reqTestApp(t)
	staff := reqCreateStaff(t, a, "孙八", "active")
	item := reqCreateItem(t, a, "胶棒", 6)
	requestID := reqCreateRequest(t, a, "u6001", staff, item, 1)

	// A numeric staff id must not impersonate the applicant account.
	rr := reqSend(a, http.MethodPost, fmt.Sprintf("/api/requests/%d/cancel", requestID), fmt.Sprintf(`{"actor":"%s","cancel_note":"冒充"}`, strconv.Itoa(staff)))
	if rr.Code != 403 {
		t.Fatalf("cancel by staff id should be forbidden: %d %s", rr.Code, rr.Body.String())
	}
	// The real applicant account can still cancel.
	rr = reqSend(a, http.MethodPost, fmt.Sprintf("/api/requests/%d/cancel", requestID), `{"actor":"u6001","cancel_note":"重复提交"}`)
	if rr.Code != 200 {
		t.Fatalf("cancel by applicant: %d %s", rr.Code, rr.Body.String())
	}
}

func TestCancelRequiresNote(t *testing.T) {
	a := reqTestApp(t)
	staff := reqCreateStaff(t, a, "周九", "active")
	item := reqCreateItem(t, a, "剪刀", 4)
	requestID := reqCreateRequest(t, a, "u7001", staff, item, 1)

	rr := reqSend(a, http.MethodPost, fmt.Sprintf("/api/requests/%d/cancel", requestID), `{"actor":"u7001"}`)
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("cancel_note is required")) {
		t.Fatalf("cancel without note should fail: %d %s", rr.Code, rr.Body.String())
	}
	// State unchanged, the applicant may still cancel with a note.
	rr = reqSend(a, http.MethodPost, fmt.Sprintf("/api/requests/%d/cancel", requestID), `{"actor":"u7001","cancel_note":"不需要了"}`)
	if rr.Code != 200 {
		t.Fatalf("cancel with note: %d %s", rr.Code, rr.Body.String())
	}
	rr = reqSend(a, http.MethodGet, fmt.Sprintf("/api/requests/%d", requestID), "")
	if !bytes.Contains(rr.Body.Bytes(), []byte("不需要了")) {
		t.Fatalf("cancel note not stored: %s", rr.Body.String())
	}
}

func requestTotal(t *testing.T, rr *httptest.ResponseRecorder) int {
	t.Helper()
	var res struct {
		Data struct {
			Total int `json:"total"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	return res.Data.Total
}

func TestRequestListFilterByStaffNameAndItem(t *testing.T) {
	a := reqTestApp(t)
	staff1 := reqCreateStaff(t, a, "赵六", "active")
	staff2 := reqCreateStaff(t, a, "钱七", "active")
	item1 := reqCreateItem(t, a, "回形针", 20)
	item2 := reqCreateItem(t, a, "文件夹", 20)
	reqCreateRequest(t, a, "u8001", staff1, item1, 1)
	reqCreateRequest(t, a, "u8002", staff2, item2, 2)

	// applicant filter by staff display name.
	rr := reqSend(a, http.MethodGet, "/api/requests?applicant=赵六", "")
	if rr.Code != 200 || requestTotal(t, rr) != 1 || !bytes.Contains(rr.Body.Bytes(), []byte("u8001")) || bytes.Contains(rr.Body.Bytes(), []byte("u8002")) {
		t.Fatalf("filter by staff name failed: %d %s", rr.Code, rr.Body.String())
	}

	// item filters by item name substring only.
	rr = reqSend(a, http.MethodGet, "/api/requests?item=文件夹", "")
	if rr.Code != 200 || requestTotal(t, rr) != 1 || !bytes.Contains(rr.Body.Bytes(), []byte("u8002")) {
		t.Fatalf("filter by item name failed: %d %s", rr.Code, rr.Body.String())
	}
	// item no longer matches by numeric id (convention unified with item_id).
	rr = reqSend(a, http.MethodGet, fmt.Sprintf("/api/requests?item=%d", item1), "")
	if rr.Code != 200 || requestTotal(t, rr) != 0 {
		t.Fatalf("item should filter by name not id: %d %s", rr.Code, rr.Body.String())
	}
	// item_id filters by exact id.
	rr = reqSend(a, http.MethodGet, fmt.Sprintf("/api/requests?item_id=%d", item1), "")
	if rr.Code != 200 || requestTotal(t, rr) != 1 || !bytes.Contains(rr.Body.Bytes(), []byte("u8001")) {
		t.Fatalf("filter by item_id failed: %d %s", rr.Code, rr.Body.String())
	}
}

func TestConcurrentApproveDoesNotDoubleDecrement(t *testing.T) {
	a := reqTestApp(t)
	a.db.SetMaxOpenConns(8)
	staff := reqCreateStaff(t, a, "郑十一", "active")
	item := reqCreateItem(t, a, "订书机", 10)
	requestID := reqCreateRequest(t, a, "u9001", staff, item, 3)

	const n = 8
	var wg sync.WaitGroup
	codes := make([]int, n)
	barrier := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-barrier
			rr := reqSend(a, http.MethodPost, fmt.Sprintf("/api/requests/%d/approve", requestID), `{"role":"warehouse_manager","actor":"keeper","approval_remark":"ok"}`)
			codes[i] = rr.Code
		}(i)
	}
	close(barrier)
	wg.Wait()

	ok := 0
	for _, c := range codes {
		if c == 200 {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("expected exactly one successful approve, got %d (codes=%v)", ok, codes)
	}

	rr := reqSend(a, http.MethodGet, fmt.Sprintf("/api/items/%d", item), "")
	var itemRes struct {
		Data struct {
			Payload map[string]any `json:"payload"`
		} `json:"data"`
	}
	json.Unmarshal(rr.Body.Bytes(), &itemRes)
	if got := int(itemRes.Data.Payload["stock"].(float64)); got != 7 {
		t.Fatalf("stock after concurrent approve: want 7 got %d", got)
	}

	rr = reqSend(a, http.MethodGet, fmt.Sprintf("/api/requests/%d", requestID), "")
	var detail struct {
		Data struct {
			Status           string           `json:"status"`
			InventoryChanges []map[string]any `json:"inventory_changes"`
		} `json:"data"`
	}
	json.Unmarshal(rr.Body.Bytes(), &detail)
	if detail.Data.Status != "approved" {
		t.Fatalf("status: want approved got %s", detail.Data.Status)
	}
	if len(detail.Data.InventoryChanges) != 1 {
		t.Fatalf("inventory changes: want 1 got %d", len(detail.Data.InventoryChanges))
	}
}
