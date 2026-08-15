package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	serviceName = "office supply api"
	port        = "8112"
	defaultDB   = "/data/supplies.db"
)

var resources = map[string]bool{"staff": true, "categories": true, "items": true, "requests": true, "stock_logs": true}
var actions = map[string]bool{"request_item": true, "approve_request": true, "return_item": true, "adjust_stock": true}
var seedKind = "categories"
var seeds = []string{"办公文具", "清洁用品", "低值耗材"}

type app struct{ db *sql.DB }

type warningRule struct {
	id           int
	itemID       int
	minStock     int
	suggestedQty int
	enabled      bool
}

type witem struct {
	id        int
	name      string
	category  string
	stock     int
	minStock  int
	suggested int
	ruleID    int
}
type resp struct {
	Code    int      `json:"code"`
	Message string   `json:"message"`
	Data    any      `json:"data,omitempty"`
	Errors  []string `json:"errors,omitempty"`
}

func main() {
	a, err := newApp()
	if err != nil {
		log.Fatal(err)
	}
	defer a.db.Close()
	log.Printf("service=%q port=%s", serviceName, port)
	log.Fatal(http.ListenAndServe(":"+port, a))
}

func newApp() (*app, error) {
	p := getenv("DB_PATH", defaultDB)
	if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+p+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, err
	}
	a := &app{db: db}
	return a, a.migrate()
}

func (a *app) migrate() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS records(id INTEGER PRIMARY KEY AUTOINCREMENT,kind TEXT NOT NULL,name TEXT NOT NULL,status TEXT NOT NULL DEFAULT 'active',payload TEXT NOT NULL DEFAULT '{}',deleted_at TEXT,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE TABLE IF NOT EXISTS audit_logs(id INTEGER PRIMARY KEY AUTOINCREMENT,actor TEXT NOT NULL,action TEXT NOT NULL,kind TEXT,target_id INTEGER,note TEXT,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE TABLE IF NOT EXISTS warning_rules(id INTEGER PRIMARY KEY AUTOINCREMENT,item_id INTEGER NOT NULL,min_stock INTEGER NOT NULL DEFAULT 0,suggested_qty INTEGER NOT NULL,enabled INTEGER NOT NULL DEFAULT 1,created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,updated_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_warning_rules_enabled ON warning_rules(item_id) WHERE enabled=1`,
	}
	for _, s := range stmts {
		if _, err := a.db.Exec(s); err != nil {
			return err
		}
	}
	for _, n := range seeds {
		_, _ = a.db.Exec(`INSERT INTO records(kind,name,status,payload) SELECT ?,?,'active','{}' WHERE NOT EXISTS(SELECT 1 FROM records WHERE kind=? AND name=? AND deleted_at IS NULL)`, seedKind, n, seedKind, n)
	}
	return nil
}

func (a *app) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	log.Printf(`method=%s path=%s remote=%s`, r.Method, r.URL.Path, r.RemoteAddr)
	switch {
	case r.URL.Path == "/health":
		write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]string{"service": serviceName}})
	case strings.HasPrefix(r.URL.Path, "/api/stats"):
		a.stats(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/actions/"):
		a.doAction(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/warning_rules"):
		a.warningRules(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/warnings"):
		a.listWarnings(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/"):
		a.records(w, r)
	default:
		write(w, 404, resp{Code: 404, Message: "not_found"})
	}
}

func (a *app) records(w http.ResponseWriter, r *http.Request) {
	parts := split(r.URL.Path)
	if len(parts) < 2 || !resources[parts[1]] {
		write(w, 404, resp{Code: 404, Message: "unknown_resource"})
		return
	}
	kind := parts[1]
	if len(parts) == 2 {
		if r.Method == http.MethodGet {
			a.list(w, r, kind)
			return
		}
		if r.Method == http.MethodPost {
			a.create(w, r, kind)
			return
		}
	}
	if len(parts) == 3 {
		id, err := strconv.Atoi(parts[2])
		if err != nil {
			bad(w, "id must be number")
			return
		}
		switch r.Method {
		case http.MethodGet:
			a.detail(w, kind, id)
		case http.MethodPatch:
			a.update(w, r, kind, id)
		case http.MethodDelete:
			a.archive(w, r, kind, id)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
		return
	}
	write(w, 404, resp{Code: 404, Message: "not_found"})
}

func (a *app) list(w http.ResponseWriter, r *http.Request, kind string) {
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	sort := "id DESC"
	if q.Get("sort") == "name" {
		sort = "name ASC"
	}
	where, args := "kind=? AND deleted_at IS NULL", []any{kind}
	if s := q.Get("status"); s != "" {
		where += " AND status=?"
		args = append(args, s)
	}
	if key := q.Get("q"); key != "" {
		where += " AND name LIKE ?"
		args = append(args, "%"+key+"%")
	}
	args = append(args, size, (page-1)*size)
	rows, err := a.db.Query(fmt.Sprintf(`SELECT id,kind,name,status,payload,created_at,updated_at FROM records WHERE %s ORDER BY %s LIMIT ? OFFSET ?`, where, sort), args...)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	var rules map[int]warningRule
	if kind == "items" {
		rules = a.enabledRules()
	}
	out := []map[string]any{}
	for rows.Next() {
		var id int
		var k, n, s, p, c, u string
		_ = rows.Scan(&id, &k, &n, &s, &p, &c, &u)
		row := map[string]any{"id": id, "kind": k, "name": n, "status": s, "payload": raw(p), "created_at": c, "updated_at": u}
		if kind == "items" {
			row["warning"] = a.inWarning(rules, id, p)
		}
		out = append(out, row)
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out, "page": page, "size": size}})
}

func (a *app) create(w http.ResponseWriter, r *http.Request, kind string) {
	in, errs := readBody(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	p := encode(in["payload"])
	res, err := a.db.Exec(`INSERT INTO records(kind,name,status,payload) VALUES(?,?,?,?)`, kind, in["name"], value(in["status"], "active"), p)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	id, _ := res.LastInsertId()
	a.audit(value(in["actor"], "system"), "create", kind, id, "")
	write(w, 201, resp{Code: 0, Message: "created", Data: map[string]any{"id": id}})
}

func (a *app) detail(w http.ResponseWriter, kind string, id int) {
	row := a.db.QueryRow(`SELECT id,kind,name,status,payload,created_at,updated_at FROM records WHERE kind=? AND id=? AND deleted_at IS NULL`, kind, id)
	var k, n, s, p, c, u string
	if err := row.Scan(&id, &k, &n, &s, &p, &c, &u); err != nil {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"id": id, "kind": k, "name": n, "status": s, "payload": raw(p), "created_at": c, "updated_at": u}})
}

func (a *app) update(w http.ResponseWriter, r *http.Request, kind string, id int) {
	in, errs := readBody(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	res, err := a.db.Exec(`UPDATE records SET name=?,status=?,payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind=? AND id=? AND deleted_at IS NULL`, in["name"], value(in["status"], "active"), encode(in["payload"]), kind, id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	a.audit(value(in["actor"], "system"), "update", kind, int64(id), "")
	write(w, 200, resp{Code: 0, Message: "updated"})
}

func (a *app) archive(w http.ResponseWriter, r *http.Request, kind string, id int) {
	actor := r.URL.Query().Get("actor")
	if actor == "" {
		actor = "system"
	}
	res, _ := a.db.Exec(`UPDATE records SET deleted_at=?,updated_at=CURRENT_TIMESTAMP WHERE kind=? AND id=? AND deleted_at IS NULL`, time.Now().Format(time.RFC3339), kind, id)
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	a.audit(actor, "archive", kind, int64(id), "")
	write(w, 200, resp{Code: 0, Message: "archived"})
}

func (a *app) doAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/actions/")
	if !actions[name] {
		write(w, 404, resp{Code: 404, Message: "unknown_action"})
		return
	}
	var in map[string]any
	_ = json.NewDecoder(r.Body).Decode(&in)
	actor, target := value(in["actor"], ""), int64(num(in["target_id"]))
	if actor == "" || target == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"actor and target_id are required"}})
		return
	}
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, name, "action", target, value(in["note"], "")); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "done"})
}

func (a *app) stats(w http.ResponseWriter, r *http.Request) {
	rows, _ := a.db.Query(`SELECT kind,status,COUNT(*) FROM records WHERE deleted_at IS NULL GROUP BY kind,status ORDER BY kind`)
	defer rows.Close()
	byKindStatus := []map[string]any{}
	for rows.Next() {
		var k, s string
		var c int
		_ = rows.Scan(&k, &s, &c)
		byKindStatus = append(byKindStatus, map[string]any{"kind": k, "status": s, "count": c})
	}
	lowCount, totalSuggested, catDist := a.warningStats()
	catWarning := []map[string]any{}
	for _, k := range sortedKeys(catDist) {
		catWarning = append(catWarning, map[string]any{"category": k, "count": catDist[k]})
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{
		"by_kind_status":      byKindStatus,
		"low_stock_count":     lowCount,
		"category_warning":    catWarning,
		"total_suggested_qty": totalSuggested,
	}})
}

func (a *app) audit(actor, action, kind string, id int64, note string) {
	_, _ = a.db.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, action, kind, id, note)
}

func (a *app) warningRules(w http.ResponseWriter, r *http.Request) {
	parts := split(r.URL.Path)
	if len(parts) == 2 {
		switch r.Method {
		case http.MethodGet:
			a.listWarningRules(w, r)
		case http.MethodPost:
			a.createWarningRule(w, r)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
		return
	}
	if len(parts) == 3 {
		id, err := strconv.Atoi(parts[2])
		if err != nil {
			bad(w, "id must be number")
			return
		}
		switch r.Method {
		case http.MethodGet:
			a.detailWarningRule(w, r, id)
		case http.MethodPatch:
			a.updateWarningRule(w, r, id)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
		return
	}
	if len(parts) == 4 && parts[3] == "disable" {
		id, err := strconv.Atoi(parts[2])
		if err != nil {
			bad(w, "id must be number")
			return
		}
		switch r.Method {
		case http.MethodPost, http.MethodPatch:
			a.disableWarningRule(w, r, id)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
		return
	}
	write(w, 404, resp{Code: 404, Message: "not_found"})
}

func (a *app) listWarningRules(w http.ResponseWriter, r *http.Request) {
	if !canView(r, nil) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"admin, manager, or warehouse_admin role required"}})
		return
	}
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	where, args := "1=1", []any{}
	if v := q.Get("item_id"); v != "" {
		if id, err := strconv.Atoi(v); err == nil {
			where += " AND wr.item_id=?"
			args = append(args, id)
		}
	}
	if v := q.Get("enabled"); v == "true" {
		where += " AND wr.enabled=1"
	} else if v == "false" {
		where += " AND wr.enabled=0"
	}
	category := strings.TrimSpace(q.Get("category"))
	rows, err := a.db.Query(fmt.Sprintf(`SELECT wr.id,wr.item_id,wr.min_stock,wr.suggested_qty,wr.enabled,r.name,r.deleted_at,r.payload,wr.created_at,wr.updated_at FROM warning_rules wr LEFT JOIN records r ON r.id=wr.item_id AND r.kind='items' WHERE %s ORDER BY wr.id DESC`, where), args...)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	all := []map[string]any{}
	for rows.Next() {
		var id, itemID, minStock, suggestedQty, enabledInt int
		var name, deletedAt, payload sql.NullString
		var c, u string
		_ = rows.Scan(&id, &itemID, &minStock, &suggestedQty, &enabledInt, &name, &deletedAt, &payload, &c, &u)
		cat := ""
		if payload.Valid {
			cat = categoryOf(payload.String)
		}
		if category != "" && cat != category {
			continue
		}
		all = append(all, map[string]any{
			"id": id, "item_id": itemID, "item_name": name.String, "min_stock": minStock,
			"suggested_qty": suggestedQty, "enabled": enabledInt == 1, "category": cat, "item_deleted": deletedAt.Valid,
			"created_at": c, "updated_at": u,
		})
	}
	total := len(all)
	start := (page - 1) * size
	end := start + size
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}
	out := all[start:end]
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out, "page": page, "size": size, "total": total}})
}

func (a *app) createWarningRule(w http.ResponseWriter, r *http.Request) {
	in, errs := readWarningBody(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if !canManageWarnings(r, in) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"admin or warehouse_admin role required"}})
		return
	}
	itemID, itemPresent, idErrs := intField(in, "item_id", true)
	minStock, minPresent, minErrs := intField(in, "min_stock", true)
	suggestedQty, qtyPresent, qtyErrs := intField(in, "suggested_qty", true)
	enabled := true
	if e, ok := in["enabled"].(bool); ok {
		enabled = e
	}
	errs = append(append(idErrs, minErrs...), qtyErrs...)
	if itemPresent && len(idErrs) == 0 && itemID <= 0 {
		errs = append(errs, "item_id must be > 0")
	}
	if minPresent && len(minErrs) == 0 && minStock < 0 {
		errs = append(errs, "min_stock must be >= 0")
	}
	if qtyPresent && len(qtyErrs) == 0 && suggestedQty <= 0 {
		errs = append(errs, "suggested_qty must be > 0")
	}
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	var cnt int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM records WHERE kind='items' AND id=? AND deleted_at IS NULL`, itemID).Scan(&cnt)
	if cnt == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"item not found"}})
		return
	}
	if enabled {
		var existing int
		_ = a.db.QueryRow(`SELECT COUNT(*) FROM warning_rules WHERE item_id=? AND enabled=1`, itemID).Scan(&existing)
		if existing > 0 {
			write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"item already has an enabled rule"}})
			return
		}
	}
	res, err := a.db.Exec(`INSERT INTO warning_rules(item_id,min_stock,suggested_qty,enabled) VALUES(?,?,?,?)`, itemID, minStock, suggestedQty, btoi(enabled))
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	id, _ := res.LastInsertId()
	actor := value(in["actor"], "system")
	a.audit(actor, "create", "warning_rules", id, fmt.Sprintf("item_id=%d,min_stock=%d,suggested_qty=%d,enabled=%v", itemID, minStock, suggestedQty, enabled))
	write(w, 201, resp{Code: 0, Message: "created", Data: map[string]any{"id": id}})
}

func (a *app) detailWarningRule(w http.ResponseWriter, r *http.Request, id int) {
	if !canView(r, nil) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"admin, manager, or warehouse_admin role required"}})
		return
	}
	var itemID, minStock, suggestedQty, enabledInt int
	var name, deletedAt sql.NullString
	var c, u string
	err := a.db.QueryRow(`SELECT wr.id,wr.item_id,wr.min_stock,wr.suggested_qty,wr.enabled,r.name,r.deleted_at,wr.created_at,wr.updated_at FROM warning_rules wr LEFT JOIN records r ON r.id=wr.item_id AND r.kind='items' WHERE wr.id=?`, id).Scan(&id, &itemID, &minStock, &suggestedQty, &enabledInt, &name, &deletedAt, &c, &u)
	if err != nil {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{
		"id": id, "item_id": itemID, "item_name": name.String, "min_stock": minStock,
		"suggested_qty": suggestedQty, "enabled": enabledInt == 1, "item_deleted": deletedAt.Valid,
		"created_at": c, "updated_at": u,
	}})
}

func (a *app) updateWarningRule(w http.ResponseWriter, r *http.Request, id int) {
	in, errs := readWarningBody(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if !canManageWarnings(r, in) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"admin or warehouse_admin role required"}})
		return
	}
	var itemID, minStock, suggestedQty, enabledInt int
	if err := a.db.QueryRow(`SELECT item_id,min_stock,suggested_qty,enabled FROM warning_rules WHERE id=?`, id).Scan(&itemID, &minStock, &suggestedQty, &enabledInt); err != nil {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	enabled := enabledInt == 1
	errs = []string{}
	if _, ok := in["item_id"]; ok {
		nextItemID, _, fieldErrs := intField(in, "item_id", false)
		errs = append(errs, fieldErrs...)
		if len(fieldErrs) == 0 && nextItemID <= 0 {
			errs = append(errs, "item_id must be > 0")
		}
		if len(fieldErrs) == 0 && nextItemID > 0 {
			itemID = nextItemID
		}
	}
	if in["min_stock"] != nil {
		nextMinStock, _, fieldErrs := intField(in, "min_stock", false)
		errs = append(errs, fieldErrs...)
		if len(fieldErrs) == 0 {
			minStock = nextMinStock
		}
		if len(fieldErrs) == 0 && minStock < 0 {
			errs = append(errs, "min_stock must be >= 0")
		}
	}
	if in["suggested_qty"] != nil {
		nextSuggestedQty, _, fieldErrs := intField(in, "suggested_qty", false)
		errs = append(errs, fieldErrs...)
		if len(fieldErrs) == 0 {
			suggestedQty = nextSuggestedQty
		}
		if len(fieldErrs) == 0 && suggestedQty <= 0 {
			errs = append(errs, "suggested_qty must be > 0")
		}
	}
	disabling := false
	if e, ok := in["enabled"].(bool); ok {
		disabling = ok && enabled && !e
		enabled = e
	}
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	var cnt int
	_ = a.db.QueryRow(`SELECT COUNT(*) FROM records WHERE kind='items' AND id=? AND deleted_at IS NULL`, itemID).Scan(&cnt)
	if cnt == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"item not found"}})
		return
	}
	if enabled {
		var existing int
		_ = a.db.QueryRow(`SELECT COUNT(*) FROM warning_rules WHERE item_id=? AND enabled=1 AND id<>?`, itemID, id).Scan(&existing)
		if existing > 0 {
			write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"item already has an enabled rule"}})
			return
		}
	}
	res, err := a.db.Exec(`UPDATE warning_rules SET item_id=?,min_stock=?,suggested_qty=?,enabled=?,updated_at=CURRENT_TIMESTAMP WHERE id=?`, itemID, minStock, suggestedQty, btoi(enabled), id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	actor := value(in["actor"], "system")
	action := "update"
	if disabling {
		action = "disable"
	}
	a.audit(actor, action, "warning_rules", int64(id), fmt.Sprintf("item_id=%d,min_stock=%d,suggested_qty=%d,enabled=%v", itemID, minStock, suggestedQty, enabled))
	message := "updated"
	if disabling {
		message = "disabled"
	}
	write(w, 200, resp{Code: 0, Message: message})
}

func (a *app) disableWarningRule(w http.ResponseWriter, r *http.Request, id int) {
	in, errs := readOptionalWarningBody(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if !canManageWarnings(r, in) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"admin or warehouse_admin role required"}})
		return
	}
	res, err := a.db.Exec(`UPDATE warning_rules SET enabled=0,updated_at=CURRENT_TIMESTAMP WHERE id=? AND enabled=1`, id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	actor := value(in["actor"], "system")
	a.audit(actor, "disable", "warning_rules", int64(id), "enabled=false")
	write(w, 200, resp{Code: 0, Message: "disabled"})
}

func (a *app) listWarnings(w http.ResponseWriter, r *http.Request) {
	if !canView(r, nil) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"admin, manager, or warehouse_admin role required"}})
		return
	}
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	category := strings.TrimSpace(q.Get("category"))
	sortField := "id ASC"
	if q.Get("sort") == "name" {
		sortField = "name ASC"
	}
	rows, err := a.db.Query(`SELECT r.id,r.name,r.payload,wr.id,wr.min_stock,wr.suggested_qty FROM records r JOIN warning_rules wr ON wr.item_id=r.id AND wr.enabled=1 WHERE r.kind='items' AND r.deleted_at IS NULL`)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	all := []witem{}
	for rows.Next() {
		var itemID, ruleID, minStock, suggested int
		var name, payload string
		_ = rows.Scan(&itemID, &name, &payload, &ruleID, &minStock, &suggested)
		stock := stockOf(payload)
		if stock > minStock {
			continue
		}
		cat := categoryOf(payload)
		if category != "" && cat != category {
			continue
		}
		all = append(all, witem{itemID, name, cat, stock, minStock, suggested, ruleID})
	}
	ordered := orderedWarnings(all, sortField)
	total := len(ordered)
	start := (page - 1) * size
	end := start + size
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}
	pageItems := ordered[start:end]
	out := []map[string]any{}
	for _, it := range pageItems {
		out = append(out, map[string]any{
			"item_id": it.id, "name": it.name, "category": it.category, "stock": it.stock,
			"min_stock": it.minStock, "suggested_qty": it.suggested, "rule_id": it.ruleID,
		})
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out, "page": page, "size": size, "total": total}})
}

func (a *app) enabledRules() map[int]warningRule {
	rows, err := a.db.Query(`SELECT id,item_id,min_stock,suggested_qty FROM warning_rules WHERE enabled=1`)
	if err != nil {
		return map[int]warningRule{}
	}
	defer rows.Close()
	m := map[int]warningRule{}
	for rows.Next() {
		var r warningRule
		if err := rows.Scan(&r.id, &r.itemID, &r.minStock, &r.suggestedQty); err != nil {
			continue
		}
		m[r.itemID] = r
	}
	return m
}

func (a *app) inWarning(rules map[int]warningRule, itemID int, payload string) bool {
	r, ok := rules[itemID]
	if !ok {
		return false
	}
	return stockOf(payload) <= r.minStock
}

func (a *app) warningStats() (lowCount, totalSuggested int, catDist map[string]int) {
	catDist = map[string]int{}
	rows, err := a.db.Query(`SELECT r.payload,wr.min_stock,wr.suggested_qty FROM records r JOIN warning_rules wr ON wr.item_id=r.id AND wr.enabled=1 WHERE r.kind='items' AND r.deleted_at IS NULL`)
	if err != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var payload string
		var minStock, suggested int
		if rows.Scan(&payload, &minStock, &suggested) != nil {
			continue
		}
		if stockOf(payload) > minStock {
			continue
		}
		lowCount++
		totalSuggested += suggested
		catDist[categoryOf(payload)]++
	}
	return
}

func readWarningBody(r *http.Request) (map[string]any, []string) {
	var in map[string]any
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return nil, []string{"invalid json"}
	}
	return in, []string{}
}

func readOptionalWarningBody(r *http.Request) (map[string]any, []string) {
	if r.Body == nil || r.ContentLength == 0 {
		return map[string]any{}, []string{}
	}
	return readWarningBody(r)
}

func intField(in map[string]any, field string, required bool) (int, bool, []string) {
	v, ok := in[field]
	if !ok || v == nil {
		if required {
			return 0, false, []string{field + " is required"}
		}
		return 0, false, nil
	}
	switch n := v.(type) {
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, true, []string{field + " must be integer"}
		}
		return int(i), true, nil
	case float64:
		i := int64(n)
		if float64(i) != n {
			return 0, true, []string{field + " must be integer"}
		}
		return int(i), true, nil
	case int:
		return n, true, nil
	case int64:
		return int(n), true, nil
	default:
		return 0, true, []string{field + " must be integer"}
	}
}

func roleOf(r *http.Request, in map[string]any) string {
	if in != nil {
		if s, ok := in["role"].(string); ok && strings.TrimSpace(s) != "" {
			return normalizeRole(s)
		}
	}
	return normalizeRole(r.URL.Query().Get("role"))
}

func canView(r *http.Request, in map[string]any) bool {
	switch roleOf(r, in) {
	case "admin", "manager", "warehouse_admin":
		return true
	}
	return false
}

func canManageWarnings(r *http.Request, in map[string]any) bool {
	switch roleOf(r, in) {
	case "admin", "warehouse_admin":
		return true
	}
	return false
}

func normalizeRole(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "warehouse_admin", "warehouse-admin", "warehouse admin", "仓库管理员":
		return "warehouse_admin"
	default:
		return strings.TrimSpace(s)
	}
}

func stockOf(payload string) int {
	var m map[string]any
	if json.Unmarshal([]byte(payload), &m) != nil {
		return 0
	}
	return num(m["stock"])
}

func categoryOf(payload string) string {
	var m map[string]any
	if json.Unmarshal([]byte(payload), &m) != nil {
		return ""
	}
	return value(m["category"], "")
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func orderedWarnings(all []witem, sortField string) []witem {
	out := append([]witem{}, all...)
	if sortField == "name ASC" {
		sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	} else {
		sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	}
	return out
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func readBody(r *http.Request) (map[string]any, []string) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return nil, []string{"invalid json"}
	}
	errs := []string{}
	if strings.TrimSpace(value(in["name"], "")) == "" {
		errs = append(errs, "name is required")
	}
	if len(value(in["name"], "")) > 80 {
		errs = append(errs, "name too long")
	}
	return in, errs
}

func write(w http.ResponseWriter, status int, v resp) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func bad(w http.ResponseWriter, msg string) {
	write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{msg}})
}
func split(p string) []string { return strings.Split(strings.Trim(p, "/"), "/") }
func getenv(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func clamp(s string, d, max int) int {
	n, _ := strconv.Atoi(s)
	if n < 1 {
		return d
	}
	if n > max {
		return max
	}
	return n
}
func value(v any, d string) string {
	if s, ok := v.(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	return d
}
func num(v any) int { f, _ := v.(float64); return int(f) }
func raw(s string) any {
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return map[string]any{}
	}
	return v
}
func encode(v any) string {
	if v == nil {
		return "{}"
	}
	b, err := json.Marshal(v)
	if errors.Is(err, nil) {
		return string(b)
	}
	return "{}"
}
