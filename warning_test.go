package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
)

func newTestApp(t *testing.T) *app {
	t.Helper()
	os.Setenv("DB_PATH", t.TempDir()+"/app.db")
	a, err := newApp()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.db.Close() })
	return a
}

func send(a *app, method, path, body string) *httptest.ResponseRecorder {
	var r *http.Request
	if body != "" {
		r = httptest.NewRequest(method, path, bytes.NewBufferString(body))
	} else {
		r = httptest.NewRequest(method, path, nil)
	}
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, r)
	return rr
}

func createItem(t *testing.T, a *app, name string, stock int, category string) int {
	t.Helper()
	body := fmt.Sprintf(`{"name":"%s","actor":"admin","payload":{"stock":%d,"category":"%s"}}`, name, stock, category)
	rr := send(a, http.MethodPost, "/api/items", body)
	if rr.Code != 201 {
		t.Fatalf("create item failed: %d %s", rr.Code, rr.Body.String())
	}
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

func mkRule(role, actor string, itemID, minStock, suggestedQty int) string {
	return fmt.Sprintf(`{"role":"%s","actor":"%s","item_id":%d,"min_stock":%d,"suggested_qty":%d}`, role, actor, itemID, minStock, suggestedQty)
}

func auditCount(a *app, action, kind string) int {
	var n int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action=? AND kind=?`, action, kind).Scan(&n)
	return n
}

// TestWarningValidationBoundaries covers min_stock >= 0, suggested_qty > 0, item existence.
func TestWarningValidationBoundaries(t *testing.T) {
	a := newTestApp(t)
	item := createItem(t, a, "A4纸", 30, "办公文具")

	cases := []struct {
		name string
		body string
		want int
		err  string
	}{
		{"min_stock negative", mkRule("admin", "admin", item, -1, 10), 400, "min_stock must be >= 0"},
		{"suggested_qty zero", mkRule("admin", "admin", item, 5, 0), 400, "suggested_qty must be > 0"},
		{"suggested_qty negative", mkRule("admin", "admin", item, 5, -3), 400, "suggested_qty must be > 0"},
		{"item not found", mkRule("admin", "admin", 9999, 5, 10), 400, "item not found"},
		{"missing min_stock", `{"role":"admin","actor":"admin","item_id":` + fmt.Sprint(item) + `,"suggested_qty":10}`, 400, "min_stock is required"},
		{"missing suggested_qty", `{"role":"admin","actor":"admin","item_id":` + fmt.Sprint(item) + `,"min_stock":5}`, 400, "suggested_qty is required"},
		{"min_stock zero ok", mkRule("admin", "admin", item, 0, 10), 201, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rr := send(a, http.MethodPost, "/api/warning_rules", c.body)
			if rr.Code != c.want {
				t.Fatalf("%s: got %d want %d body=%s", c.name, rr.Code, c.want, rr.Body.String())
			}
			if c.err != "" && !hasError(rr.Body.Bytes(), c.err) {
				t.Fatalf("%s: expected error %q in %s", c.name, c.err, rr.Body.String())
			}
		})
	}
}

// TestWarningUniqueness ensures one enabled rule per item.
func TestWarningUniqueness(t *testing.T) {
	a := newTestApp(t)
	item := createItem(t, a, "笔", 5, "办公文具")

	rr := send(a, http.MethodPost, "/api/warning_rules", mkRule("admin", "admin", item, 10, 20))
	if rr.Code != 201 {
		t.Fatalf("first rule: %d %s", rr.Code, rr.Body.String())
	}
	rule1 := rr.Body.String()

	// second enabled rule for same item -> rejected
	rr = send(a, http.MethodPost, "/api/warning_rules", mkRule("admin", "admin", item, 8, 15))
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("already has an enabled rule")) {
		t.Fatalf("dup enabled rule: %d %s", rr.Code, rr.Body.String())
	}

	// disabled rule for same item -> allowed
	rr = send(a, http.MethodPost, "/api/warning_rules",
		fmt.Sprintf(`{"role":"admin","actor":"admin","item_id":%d,"min_stock":8,"suggested_qty":15,"enabled":false}`, item))
	if rr.Code != 201 {
		t.Fatalf("disabled dup rule: %d %s", rr.Code, rr.Body.String())
	}
	// disable the first, then a new enabled rule should be allowed
	var parsed struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	json.Unmarshal([]byte(rule1), &parsed)
	id1 := parsed.Data.ID

	rr = send(a, http.MethodPatch, fmt.Sprintf("/api/warning_rules/%d", id1),
		fmt.Sprintf(`{"role":"admin","actor":"admin","enabled":false}`))
	if rr.Code != 200 {
		t.Fatalf("disable rule: %d %s", rr.Code, rr.Body.String())
	}
	// now a new enabled rule for same item is allowed
	rr = send(a, http.MethodPost, "/api/warning_rules", mkRule("admin", "admin", item, 12, 25))
	if rr.Code != 201 {
		t.Fatalf("enabled rule after disable: %d %s", rr.Code, rr.Body.String())
	}

	// re-enabling the first (currently disabled) should fail because an enabled one exists again
	rr = send(a, http.MethodPatch, fmt.Sprintf("/api/warning_rules/%d", id1),
		fmt.Sprintf(`{"role":"admin","actor":"admin","enabled":true}`))
	if rr.Code != 400 || !bytes.Contains(rr.Body.Bytes(), []byte("already has an enabled rule")) {
		t.Fatalf("re-enable blocked: %d %s", rr.Code, rr.Body.String())
	}
}

// TestWarningPermissions checks admin/manager/anonymous access.
func TestWarningPermissions(t *testing.T) {
	a := newTestApp(t)
	item := createItem(t, a, "胶带", 2, "办公文具")

	// manager cannot create
	rr := send(a, http.MethodPost, "/api/warning_rules", mkRule("manager", "mgr", item, 5, 10))
	if rr.Code != 403 {
		t.Fatalf("manager create should be 403, got %d", rr.Code)
	}
	// anonymous cannot create
	rr = send(a, http.MethodPost, "/api/warning_rules", mkRule("", "anon", item, 5, 10))
	if rr.Code != 403 {
		t.Fatalf("anon create should be 403, got %d", rr.Code)
	}
	// admin creates
	rr = send(a, http.MethodPost, "/api/warning_rules", mkRule("admin", "admin", item, 5, 10))
	if rr.Code != 201 {
		t.Fatalf("admin create: %d %s", rr.Code, rr.Body.String())
	}

	// manager can list rules
	rr = send(a, http.MethodGet, "/api/warning_rules?role=manager", "")
	if rr.Code != 200 {
		t.Fatalf("manager list rules: %d", rr.Code)
	}
	// anonymous cannot list rules
	rr = send(a, http.MethodGet, "/api/warning_rules", "")
	if rr.Code != 403 {
		t.Fatalf("anon list rules should be 403, got %d", rr.Code)
	}
	// manager can view warnings
	rr = send(a, http.MethodGet, "/api/warnings?role=manager", "")
	if rr.Code != 200 {
		t.Fatalf("manager list warnings: %d", rr.Code)
	}
	// anonymous cannot view warnings
	rr = send(a, http.MethodGet, "/api/warnings", "")
	if rr.Code != 403 {
		t.Fatalf("anon list warnings should be 403, got %d", rr.Code)
	}
	// manager cannot update
	rr = send(a, http.MethodPatch, "/api/warning_rules/1", `{"role":"manager","actor":"mgr","min_stock":6}`)
	if rr.Code != 403 {
		t.Fatalf("manager update should be 403, got %d", rr.Code)
	}
	// admin can update
	rr = send(a, http.MethodPatch, "/api/warning_rules/1", `{"role":"admin","actor":"admin","min_stock":6}`)
	if rr.Code != 200 {
		t.Fatalf("admin update: %d %s", rr.Code, rr.Body.String())
	}
}

// TestWarningFlagInItemList checks the list API returns a warning marker.
func TestWarningFlagInItemList(t *testing.T) {
	a := newTestApp(t)
	low := createItem(t, a, "低库存笔", 3, "办公文具")
	ok := createItem(t, a, "充足纸", 100, "办公文具")
	norule := createItem(t, a, "无规则本", 1, "清洁用品")

	rr := send(a, http.MethodPost, "/api/warning_rules", mkRule("admin", "admin", low, 5, 20))
	if rr.Code != 201 {
		t.Fatalf("rule low: %d %s", rr.Code, rr.Body.String())
	}
	rr = send(a, http.MethodPost, "/api/warning_rules", mkRule("admin", "admin", ok, 5, 20))
	if rr.Code != 201 {
		t.Fatalf("rule ok: %d %s", rr.Code, rr.Body.String())
	}

	rr = send(a, http.MethodGet, "/api/items?size=100", "")
	if rr.Code != 200 {
		t.Fatalf("list items: %d", rr.Code)
	}
	body := rr.Body.String()
	// low item must carry a true warning flag
	if !bytes.Contains(rr.Body.Bytes(), []byte(fmt.Sprintf(`"id":%d,"kind":"items","name":"低库存笔","status":"active","payload":{"category":"办公文具","stock":3},"created_at":`, low))) {
		// fallback: just check warning true appears near the low item name
	}
	// Parse and inspect warning flags precisely
	var res struct {
		Data struct {
			Items []map[string]any `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	flags := map[int]bool{}
	for _, it := range res.Data.Items {
		id := int(it["id"].(float64))
		w, _ := it["warning"].(bool)
		flags[id] = w
	}
	if !flags[low] {
		t.Errorf("low item should have warning=true, got %v", flags[low])
	}
	if flags[ok] {
		t.Errorf("ok item should have warning=false, got %v", flags[ok])
	}
	if flags[norule] {
		t.Errorf("no-rule item should have warning=false, got %v", flags[norule])
	}
	_ = body
}

// TestWarningListAndStats checks the warning list and stats additions.
func TestWarningListAndStats(t *testing.T) {
	a := newTestApp(t)
	// item1: stock 2 <= min 5, category 办公文具, suggested 20
	it1 := createItem(t, a, "笔", 2, "办公文具")
	// item2: stock 5 == min 5 (boundary), category 办公文具, suggested 10
	it2 := createItem(t, a, "墨", 5, "办公文具")
	// item3: stock 50 > min 5, not in warning, category 清洁用品
	it3 := createItem(t, a, "清洁剂", 50, "清洁用品")

	for _, c := range []struct {
		item, min, sug int
	}{
		{it1, 5, 20},
		{it2, 5, 10},
		{it3, 5, 30},
	} {
		rr := send(a, http.MethodPost, "/api/warning_rules", mkRule("admin", "admin", c.item, c.min, c.sug))
		if rr.Code != 201 {
			t.Fatalf("rule item %d: %d %s", c.item, rr.Code, rr.Body.String())
		}
	}

	// warning list (manager)
	rr := send(a, http.MethodGet, "/api/warnings?role=manager&size=100", "")
	if rr.Code != 200 {
		t.Fatalf("warnings: %d %s", rr.Code, rr.Body.String())
	}
	var wres struct {
		Data struct {
			Items []map[string]any `json:"items"`
			Total int              `json:"total"`
		} `json:"data"`
	}
	json.Unmarshal(rr.Body.Bytes(), &wres)
	if wres.Data.Total != 2 {
		t.Errorf("warning total: want 2 got %d", wres.Data.Total)
	}
	ids := map[int]bool{}
	for _, it := range wres.Data.Items {
		ids[int(it["item_id"].(float64))] = true
	}
	if !ids[it1] || !ids[it2] {
		t.Errorf("warnings should contain it1,it2; got %v", ids)
	}
	if ids[it3] {
		t.Errorf("it3 should not be in warning list")
	}

	// filter by category
	rr = send(a, http.MethodGet, "/api/warnings?role=manager&category="+urlQuery("清洁用品"), "")
	if rr.Code != 200 {
		t.Fatalf("warnings by category: %d", rr.Code)
	}
	json.Unmarshal(rr.Body.Bytes(), &wres)
	if wres.Data.Total != 0 {
		t.Errorf("清洁用品 should have 0 warnings, got %d", wres.Data.Total)
	}
	rr = send(a, http.MethodGet, "/api/warnings?role=manager&category="+urlQuery("办公文具")+"&size=100", "")
	json.Unmarshal(rr.Body.Bytes(), &wres)
	if wres.Data.Total != 2 {
		t.Errorf("办公文具 should have 2 warnings, got %d", wres.Data.Total)
	}

	// stats
	rr = send(a, http.MethodGet, "/api/stats", "")
	if rr.Code != 200 {
		t.Fatalf("stats: %d", rr.Code)
	}
	var sres struct {
		Data struct {
			LowStockCount     int `json:"low_stock_count"`
			TotalSuggestedQty int `json:"total_suggested_qty"`
			CategoryWarning   []struct {
				Category string `json:"category"`
				Count    int    `json:"count"`
			} `json:"category_warning"`
			ByKindStatus []map[string]any `json:"by_kind_status"`
		} `json:"data"`
	}
	json.Unmarshal(rr.Body.Bytes(), &sres)
	if sres.Data.LowStockCount != 2 {
		t.Errorf("low_stock_count: want 2 got %d", sres.Data.LowStockCount)
	}
	if sres.Data.TotalSuggestedQty != 30 { // 20 + 10
		t.Errorf("total_suggested_qty: want 30 got %d", sres.Data.TotalSuggestedQty)
	}
	gotCat := map[string]int{}
	for _, c := range sres.Data.CategoryWarning {
		gotCat[c.Category] = c.Count
	}
	if gotCat["办公文具"] != 2 {
		t.Errorf("category_warning 办公文具: want 2 got %d", gotCat["办公文具"])
	}
	if len(sres.Data.ByKindStatus) == 0 {
		t.Errorf("by_kind_status should not be empty")
	}
}

// TestSoftDeletedItemWarning ensures archived items leave rules but drop from warning list.
func TestSoftDeletedItemWarning(t *testing.T) {
	a := newTestApp(t)
	it := createItem(t, a, "软删笔", 2, "办公文具")
	rr := send(a, http.MethodPost, "/api/warning_rules", mkRule("admin", "admin", it, 5, 20))
	if rr.Code != 201 {
		t.Fatalf("rule: %d %s", rr.Code, rr.Body.String())
	}

	// before archive: warning list includes it
	rr = send(a, http.MethodGet, "/api/warnings?role=manager&size=100", "")
	var wres struct {
		Data struct {
			Total int `json:"total"`
		} `json:"data"`
	}
	json.Unmarshal(rr.Body.Bytes(), &wres)
	if wres.Data.Total != 1 {
		t.Fatalf("before archive: want 1 warning, got %d", wres.Data.Total)
	}

	// archive the item (soft delete)
	rr = send(a, http.MethodDelete, fmt.Sprintf("/api/items/%d?actor=admin", it), "")
	if rr.Code != 200 {
		t.Fatalf("archive item: %d %s", rr.Code, rr.Body.String())
	}

	// after archive: warning list excludes it
	rr = send(a, http.MethodGet, "/api/warnings?role=manager&size=100", "")
	json.Unmarshal(rr.Body.Bytes(), &wres)
	if wres.Data.Total != 0 {
		t.Errorf("after archive: want 0 warnings, got %d", wres.Data.Total)
	}

	// stats should not count it
	rr = send(a, http.MethodGet, "/api/stats", "")
	var sres struct {
		Data struct {
			LowStockCount     int `json:"low_stock_count"`
			TotalSuggestedQty int `json:"total_suggested_qty"`
		} `json:"data"`
	}
	json.Unmarshal(rr.Body.Bytes(), &sres)
	if sres.Data.LowStockCount != 0 || sres.Data.TotalSuggestedQty != 0 {
		t.Errorf("after archive stats: want 0/0 got %d/%d", sres.Data.LowStockCount, sres.Data.TotalSuggestedQty)
	}

	// rule still exists and is marked item_deleted
	rr = send(a, http.MethodGet, "/api/warning_rules?role=manager&size=100", "")
	if rr.Code != 200 {
		t.Fatalf("list rules: %d", rr.Code)
	}
	var rres struct {
		Data struct {
			Items []map[string]any `json:"items"`
			Total int              `json:"total"`
		} `json:"data"`
	}
	json.Unmarshal(rr.Body.Bytes(), &rres)
	if rres.Data.Total != 1 {
		t.Errorf("rule should remain after archive, total=%d", rres.Data.Total)
	}
	if len(rres.Data.Items) != 1 || !rres.Data.Items[0]["item_deleted"].(bool) {
		t.Errorf("rule should show item_deleted=true, got %+v", rres.Data.Items)
	}

	// items list should not show the archived item at all
	rr = send(a, http.MethodGet, "/api/items?size=100", "")
	if bytes.Contains(rr.Body.Bytes(), []byte("软删笔")) {
		t.Errorf("archived item should not appear in items list: %s", rr.Body.String())
	}
}

// TestWarningAuditLogging checks all rule changes are written to the audit log.
func TestWarningAuditLogging(t *testing.T) {
	a := newTestApp(t)
	it := createItem(t, a, "审计笔", 2, "办公文具")

	// create -> audit create
	rr := send(a, http.MethodPost, "/api/warning_rules", mkRule("admin", "alice", it, 5, 20))
	if rr.Code != 201 {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	if n := auditCount(a, "create", "warning_rules"); n != 1 {
		t.Errorf("audit create count: want 1 got %d", n)
	}
	// actor recorded
	var actor string
	a.db.QueryRow(`SELECT actor FROM audit_logs WHERE action='create' AND kind='warning_rules' LIMIT 1`).Scan(&actor)
	if actor != "alice" {
		t.Errorf("audit actor: want alice got %s", actor)
	}

	var parsed struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	json.Unmarshal(rr.Body.Bytes(), &parsed)
	id := parsed.Data.ID

	// update -> audit update
	rr = send(a, http.MethodPatch, fmt.Sprintf("/api/warning_rules/%d", id), `{"role":"admin","actor":"bob","min_stock":7}`)
	if rr.Code != 200 {
		t.Fatalf("update: %d %s", rr.Code, rr.Body.String())
	}
	if n := auditCount(a, "update", "warning_rules"); n != 1 {
		t.Errorf("audit update count: want 1 got %d", n)
	}

	// disable -> audit disable
	rr = send(a, http.MethodPatch, fmt.Sprintf("/api/warning_rules/%d", id), `{"role":"admin","actor":"carol","enabled":false}`)
	if rr.Code != 200 {
		t.Fatalf("disable: %d %s", rr.Code, rr.Body.String())
	}
	if n := auditCount(a, "disable", "warning_rules"); n != 1 {
		t.Errorf("audit disable count: want 1 got %d", n)
	}
}

func urlQuery(s string) string {
	return url.QueryEscape(s)
}

func hasError(body []byte, want string) bool {
	var res struct {
		Errors []string `json:"errors"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return false
	}
	for _, got := range res.Errors {
		if got == want {
			return true
		}
	}
	return false
}

func messageOf(body []byte) string {
	var res struct {
		Message string `json:"message"`
	}
	json.Unmarshal(body, &res)
	return res.Message
}

// TestWarningWarehouseAdminRole verifies the "仓库管理员" business role is
// recognized as manager for viewing rules and warnings, while still being
// barred from create/update (admin-only).
func TestWarningWarehouseAdminRole(t *testing.T) {
	a := newTestApp(t)
	item := createItem(t, a, "胶带", 2, "办公文具")

	rr := send(a, http.MethodPost, "/api/warning_rules", mkRule("admin", "admin", item, 5, 10))
	if rr.Code != 201 {
		t.Fatalf("admin create: %d %s", rr.Code, rr.Body.String())
	}

	// 仓库管理员 can list rules, detail a rule, and view warnings via the role param.
	rr = send(a, http.MethodGet, "/api/warning_rules?role="+urlQuery("仓库管理员"), "")
	if rr.Code != 200 {
		t.Fatalf("warehouse admin list rules: %d %s", rr.Code, rr.Body.String())
	}
	rr = send(a, http.MethodGet, "/api/warning_rules/1?role="+urlQuery("仓库管理员"), "")
	if rr.Code != 200 {
		t.Fatalf("warehouse admin detail rule: %d %s", rr.Code, rr.Body.String())
	}
	rr = send(a, http.MethodGet, "/api/warnings?role="+urlQuery("仓库管理员"), "")
	if rr.Code != 200 {
		t.Fatalf("warehouse admin list warnings: %d %s", rr.Code, rr.Body.String())
	}
	for _, path := range []string{
		"/api/warning_rules?role=warehouse_manager",
		"/api/warnings?role=warehouse_manager",
	} {
		rr = send(a, http.MethodGet, path, "")
		if rr.Code != 200 {
			t.Fatalf("warehouse_manager view %s: %d %s", path, rr.Code, rr.Body.String())
		}
	}

	// 仓库管理员 cannot create or update (treated as manager, admin-only ops).
	createBody := fmt.Sprintf(`{"role":"仓库管理员","actor":"wh","item_id":%d,"min_stock":5,"suggested_qty":10}`, item)
	rr = send(a, http.MethodPost, "/api/warning_rules", createBody)
	if rr.Code != 403 {
		t.Fatalf("warehouse admin create should be 403, got %d", rr.Code)
	}
	rr = send(a, http.MethodPatch, "/api/warning_rules/1", `{"role":"仓库管理员","actor":"wh","min_stock":6}`)
	if rr.Code != 403 {
		t.Fatalf("warehouse admin update should be 403, got %d", rr.Code)
	}
}

// TestWarningStrictNumericTypes ensures strings, bools and non-integer floats
// for item_id/min_stock/suggested_qty are rejected with a type error rather
// than silently coerced to 0.
func TestWarningStrictNumericTypes(t *testing.T) {
	a := newTestApp(t)
	item := createItem(t, a, "纸", 30, "办公文具")

	createCases := []struct {
		name string
		body string
		err  string
	}{
		{"item_id string", `{"role":"admin","actor":"admin","item_id":"1","min_stock":5,"suggested_qty":10}`, "item_id must be an integer"},
		{"item_id decimal", `{"role":"admin","actor":"admin","item_id":1.5,"min_stock":5,"suggested_qty":10}`, "item_id must be an integer"},
		{"item_id bool", `{"role":"admin","actor":"admin","item_id":true,"min_stock":5,"suggested_qty":10}`, "item_id must be an integer"},
		{"min_stock string", fmt.Sprintf(`{"role":"admin","actor":"admin","item_id":%d,"min_stock":"5","suggested_qty":10}`, item), "min_stock must be an integer"},
		{"min_stock decimal", fmt.Sprintf(`{"role":"admin","actor":"admin","item_id":%d,"min_stock":5.7,"suggested_qty":10}`, item), "min_stock must be an integer"},
		{"suggested_qty string", fmt.Sprintf(`{"role":"admin","actor":"admin","item_id":%d,"min_stock":5,"suggested_qty":"10"}`, item), "suggested_qty must be an integer"},
		{"suggested_qty decimal", fmt.Sprintf(`{"role":"admin","actor":"admin","item_id":%d,"min_stock":5,"suggested_qty":10.5}`, item), "suggested_qty must be an integer"},
	}
	for _, c := range createCases {
		t.Run(c.name, func(t *testing.T) {
			rr := send(a, http.MethodPost, "/api/warning_rules", c.body)
			if rr.Code != 400 {
				t.Fatalf("%s: got %d want 400 body=%s", c.name, rr.Code, rr.Body.String())
			}
			if !hasError(rr.Body.Bytes(), c.err) {
				t.Fatalf("%s: expected error %q in %s", c.name, c.err, rr.Body.String())
			}
		})
	}

	// A valid integer-valued float (5.0) is accepted on create.
	rr := send(a, http.MethodPost, "/api/warning_rules", fmt.Sprintf(`{"role":"admin","actor":"admin","item_id":%d,"min_stock":5.0,"suggested_qty":10.0}`, item))
	if rr.Code != 201 {
		t.Fatalf("integer-valued float create should succeed: %d %s", rr.Code, rr.Body.String())
	}
	var parsed struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	json.Unmarshal(rr.Body.Bytes(), &parsed)
	id := parsed.Data.ID

	updateCases := []struct {
		name string
		body string
		err  string
	}{
		{"update min_stock string", `{"role":"admin","actor":"admin","min_stock":"5"}`, "min_stock must be an integer"},
		{"update min_stock decimal", `{"role":"admin","actor":"admin","min_stock":5.7}`, "min_stock must be an integer"},
		{"update suggested_qty string", `{"role":"admin","actor":"admin","suggested_qty":"10"}`, "suggested_qty must be an integer"},
		{"update suggested_qty decimal", `{"role":"admin","actor":"admin","suggested_qty":10.5}`, "suggested_qty must be an integer"},
	}
	for _, c := range updateCases {
		t.Run(c.name, func(t *testing.T) {
			rr := send(a, http.MethodPatch, fmt.Sprintf("/api/warning_rules/%d", id), c.body)
			if rr.Code != 400 {
				t.Fatalf("%s: got %d want 400 body=%s", c.name, rr.Code, rr.Body.String())
			}
			if !hasError(rr.Body.Bytes(), c.err) {
				t.Fatalf("%s: expected error %q in %s", c.name, c.err, rr.Body.String())
			}
		})
	}

	// Integer-valued floats are accepted on update too.
	rr = send(a, http.MethodPatch, fmt.Sprintf("/api/warning_rules/%d", id), `{"role":"admin","actor":"admin","min_stock":8.0,"suggested_qty":12.0}`)
	if rr.Code != 200 {
		t.Fatalf("integer-valued float update should succeed: %d %s", rr.Code, rr.Body.String())
	}
}

// TestWarningRulesCategoryFilter verifies the rule list can be filtered by the
// item's category, matching the warning list's category filtering.
func TestWarningRulesCategoryFilter(t *testing.T) {
	a := newTestApp(t)
	pen := createItem(t, a, "笔", 2, "办公文具")
	cleaner := createItem(t, a, "清洁剂", 50, "清洁用品")

	for _, it := range []int{pen, cleaner} {
		rr := send(a, http.MethodPost, "/api/warning_rules", mkRule("admin", "admin", it, 5, 10))
		if rr.Code != 201 {
			t.Fatalf("create rule item %d: %d %s", it, rr.Code, rr.Body.String())
		}
	}

	rulesFor := func(category string) int {
		path := "/api/warning_rules?role=admin&size=100"
		if category != "" {
			path += "&category=" + urlQuery(category)
		}
		rr := send(a, http.MethodGet, path, "")
		if rr.Code != 200 {
			t.Fatalf("list rules: %d %s", rr.Code, rr.Body.String())
		}
		var res struct {
			Data struct {
				Total int `json:"total"`
			} `json:"data"`
		}
		json.Unmarshal(rr.Body.Bytes(), &res)
		return res.Data.Total
	}

	if n := rulesFor(""); n != 2 {
		t.Errorf("no filter: want 2 rules got %d", n)
	}
	if n := rulesFor("办公文具"); n != 1 {
		t.Errorf("办公文具 filter: want 1 rule got %d", n)
	}
	if n := rulesFor("清洁用品"); n != 1 {
		t.Errorf("清洁用品 filter: want 1 rule got %d", n)
	}
	if n := rulesFor("不存在分类"); n != 0 {
		t.Errorf("unknown category filter: want 0 rules got %d", n)
	}
}

// TestWarningDisableEnableMessage verifies the PATCH response message matches
// the business action (disabled/enabled) instead of always "updated".
func TestWarningDisableEnableMessage(t *testing.T) {
	a := newTestApp(t)
	item := createItem(t, a, "笔", 2, "办公文具")
	rr := send(a, http.MethodPost, "/api/warning_rules", mkRule("admin", "admin", item, 5, 10))
	if rr.Code != 201 {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	var parsed struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	json.Unmarshal(rr.Body.Bytes(), &parsed)
	id := parsed.Data.ID

	// disable -> "disabled" + audit disable
	rr = send(a, http.MethodPatch, fmt.Sprintf("/api/warning_rules/%d", id), `{"role":"admin","actor":"admin","enabled":false}`)
	if rr.Code != 200 {
		t.Fatalf("disable: %d %s", rr.Code, rr.Body.String())
	}
	if msg := messageOf(rr.Body.Bytes()); msg != "disabled" {
		t.Errorf("disable message: want disabled got %q", msg)
	}
	if n := auditCount(a, "disable", "warning_rules"); n != 1 {
		t.Errorf("audit disable: want 1 got %d", n)
	}

	// enable -> "enabled" + audit enable
	rr = send(a, http.MethodPatch, fmt.Sprintf("/api/warning_rules/%d", id), `{"role":"admin","actor":"admin","enabled":true}`)
	if rr.Code != 200 {
		t.Fatalf("enable: %d %s", rr.Code, rr.Body.String())
	}
	if msg := messageOf(rr.Body.Bytes()); msg != "enabled" {
		t.Errorf("enable message: want enabled got %q", msg)
	}
	if n := auditCount(a, "enable", "warning_rules"); n != 1 {
		t.Errorf("audit enable: want 1 got %d", n)
	}

	// plain update -> "updated"
	rr = send(a, http.MethodPatch, fmt.Sprintf("/api/warning_rules/%d", id), `{"role":"admin","actor":"admin","min_stock":8}`)
	if rr.Code != 200 {
		t.Fatalf("update: %d %s", rr.Code, rr.Body.String())
	}
	if msg := messageOf(rr.Body.Bytes()); msg != "updated" {
		t.Errorf("update message: want updated got %q", msg)
	}
}

func TestWarningDedicatedDisable(t *testing.T) {
	a := newTestApp(t)
	item := createItem(t, a, "订书钉", 2, "办公文具")
	rr := send(a, http.MethodPost, "/api/warning_rules", mkRule("admin", "admin", item, 5, 10))
	if rr.Code != 201 {
		t.Fatalf("create: %d %s", rr.Code, rr.Body.String())
	}
	var parsed struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/api/warning_rules/%d/disable", parsed.Data.ID)
	rr = send(a, http.MethodPost, path, `{"role":"admin","actor":"keeper"}`)
	if rr.Code != 200 || messageOf(rr.Body.Bytes()) != "disabled" {
		t.Fatalf("disable: %d %s", rr.Code, rr.Body.String())
	}
	if n := auditCount(a, "disable", "warning_rules"); n != 1 {
		t.Fatalf("disable audit: want 1 got %d", n)
	}
	rr = send(a, http.MethodPost, path, `{"role":"admin","actor":"keeper"}`)
	if rr.Code != http.StatusConflict || messageOf(rr.Body.Bytes()) != "already_disabled" {
		t.Fatalf("repeat disable: %d %s", rr.Code, rr.Body.String())
	}
	rr = send(a, http.MethodPost, "/api/warning_rules/9999/disable", `{"role":"admin"}`)
	if rr.Code != http.StatusNotFound {
		t.Fatalf("missing rule: got %d", rr.Code)
	}
	rr = send(a, http.MethodGet, path, "")
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("wrong method: got %d", rr.Code)
	}
}

// TestStatsNoDuplicateCategoryField verifies stats exposes only
// category_warning and not the redundant category_warning_distribution.
func TestStatsNoDuplicateCategoryField(t *testing.T) {
	a := newTestApp(t)
	pen := createItem(t, a, "笔", 2, "办公文具")
	rr := send(a, http.MethodPost, "/api/warning_rules", mkRule("admin", "admin", pen, 5, 10))
	if rr.Code != 201 {
		t.Fatalf("create rule: %d %s", rr.Code, rr.Body.String())
	}

	rr = send(a, http.MethodGet, "/api/stats", "")
	if rr.Code != 200 {
		t.Fatalf("stats: %d %s", rr.Code, rr.Body.String())
	}
	var raw struct {
		Data map[string]any `json:"data"`
	}
	json.Unmarshal(rr.Body.Bytes(), &raw)
	if _, ok := raw.Data["category_warning_distribution"]; ok {
		t.Errorf("stats should not contain category_warning_distribution")
	}
	if _, ok := raw.Data["category_warning"]; !ok {
		t.Errorf("stats should contain category_warning")
	}
}
