package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestHealthCreateList(t *testing.T) {
	os.Setenv("DB_PATH", t.TempDir()+"/app.db")
	a, err := newApp()
	if err != nil {
		t.Fatal(err)
	}
	defer a.db.Close()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	if rr.Code != 200 {
		t.Fatalf("health=%d", rr.Code)
	}
	body := bytes.NewBufferString(`{"name":"A4打印纸","actor":"tester","payload":{"stock":30}}`)
	req = httptest.NewRequest(http.MethodPost, "/api/items", body)
	rr = httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	if rr.Code != 201 {
		t.Fatalf("create=%d %s", rr.Code, rr.Body.String())
	}
	req = httptest.NewRequest(http.MethodGet, "/api/items?q=A4", nil)
	rr = httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	if rr.Code != 200 || !bytes.Contains(rr.Body.Bytes(), []byte("A4打印纸")) {
		t.Fatalf("list failed: %d %s", rr.Code, rr.Body.String())
	}
}

func TestWarningRulesRoleCategoryDisableAndStats(t *testing.T) {
	a := testApp(t)
	defer a.db.Close()

	itemID := createTestItem(t, a, "A4打印纸", `{"stock":2,"category":"办公文具"}`)
	ruleID := createWarningRule(t, a, fmt.Sprintf(`{"role":"仓库管理员","actor":"wh1","item_id":%d,"min_stock":5,"suggested_qty":20,"enabled":true}`, itemID))

	rr := serve(a, http.MethodGet, "/api/warning_rules?role=%E4%BB%93%E5%BA%93%E7%AE%A1%E7%90%86%E5%91%98&category=%E5%8A%9E%E5%85%AC%E6%96%87%E5%85%B7", "")
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"category":"办公文具"`) {
		t.Fatalf("category rule list failed: %d %s", rr.Code, rr.Body.String())
	}

	rr = serve(a, http.MethodGet, "/api/warnings?role=warehouse_admin&category=%E5%8A%9E%E5%85%AC%E6%96%87%E5%85%B7", "")
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"suggested_qty":20`) {
		t.Fatalf("warehouse warning list failed: %d %s", rr.Code, rr.Body.String())
	}

	rr = serve(a, http.MethodPost, fmt.Sprintf("/api/warning_rules/%d/disable?role=warehouse_admin", ruleID), "")
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"message":"disabled"`) {
		t.Fatalf("disable failed: %d %s", rr.Code, rr.Body.String())
	}

	rr = serve(a, http.MethodGet, "/api/stats", "")
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"category_warning":`) || strings.Contains(rr.Body.String(), `"category_warning_distribution":`) {
		t.Fatalf("stats duplicate field not fixed: %d %s", rr.Code, rr.Body.String())
	}
}

func TestWarningRuleStrictIntegerValidation(t *testing.T) {
	a := testApp(t)
	defer a.db.Close()

	itemID := createTestItem(t, a, "签字笔", `{"stock":8,"category":"办公文具"}`)
	rr := serve(a, http.MethodPost, "/api/warning_rules", `{"role":"admin","item_id":"1","min_stock":1.5,"suggested_qty":"20"}`)
	if rr.Code != 400 ||
		!strings.Contains(rr.Body.String(), "item_id must be integer") ||
		!strings.Contains(rr.Body.String(), "min_stock must be integer") ||
		!strings.Contains(rr.Body.String(), "suggested_qty must be integer") {
		t.Fatalf("create validation failed: %d %s", rr.Code, rr.Body.String())
	}

	ruleID := createWarningRule(t, a, fmt.Sprintf(`{"role":"admin","item_id":%d,"min_stock":5,"suggested_qty":20}`, itemID))
	rr = serve(a, http.MethodPatch, fmt.Sprintf("/api/warning_rules/%d", ruleID), `{"role":"admin","item_id":1.2,"min_stock":"3","suggested_qty":4.5}`)
	if rr.Code != 400 ||
		!strings.Contains(rr.Body.String(), "item_id must be integer") ||
		!strings.Contains(rr.Body.String(), "min_stock must be integer") ||
		!strings.Contains(rr.Body.String(), "suggested_qty must be integer") {
		t.Fatalf("update validation failed: %d %s", rr.Code, rr.Body.String())
	}
}

func testApp(t *testing.T) *app {
	t.Helper()
	os.Setenv("DB_PATH", t.TempDir()+"/app.db")
	a, err := newApp()
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func createTestItem(t *testing.T, a *app, name, payload string) int {
	t.Helper()
	rr := serve(a, http.MethodPost, "/api/items", fmt.Sprintf(`{"name":%q,"actor":"tester","payload":%s}`, name, payload))
	if rr.Code != 201 {
		t.Fatalf("create item=%d %s", rr.Code, rr.Body.String())
	}
	return responseID(t, rr)
}

func createWarningRule(t *testing.T, a *app, body string) int {
	t.Helper()
	rr := serve(a, http.MethodPost, "/api/warning_rules", body)
	if rr.Code != 201 {
		t.Fatalf("create warning rule=%d %s", rr.Code, rr.Body.String())
	}
	return responseID(t, rr)
}

func serve(a *app, method, path, body string) *httptest.ResponseRecorder {
	var rbody *strings.Reader
	if body == "" {
		rbody = strings.NewReader("")
	} else {
		rbody = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rbody)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	a.ServeHTTP(rr, req)
	return rr
}

func responseID(t *testing.T, rr *httptest.ResponseRecorder) int {
	t.Helper()
	var out struct {
		Data struct {
			ID int `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Data.ID
}
