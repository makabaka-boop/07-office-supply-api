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
	case strings.HasPrefix(r.URL.Path, "/api/count_batches"):
		a.countBatches(w, r)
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
	out := []map[string]any{}
	for rows.Next() {
		var id int
		var k, n, s, p, c, u string
		_ = rows.Scan(&id, &k, &n, &s, &p, &c, &u)
		out = append(out, map[string]any{"id": id, "kind": k, "name": n, "status": s, "payload": raw(p), "created_at": c, "updated_at": u})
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

func (a *app) countBatches(w http.ResponseWriter, r *http.Request) {
	parts := split(r.URL.Path)
	if len(parts) == 2 {
		switch r.Method {
		case http.MethodGet:
			a.listCountBatches(w, r)
		case http.MethodPost:
			a.createCountBatch(w, r)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
		return
	}
	id, err := strconv.Atoi(parts[2])
	if len(parts) >= 3 && err != nil {
		bad(w, "id must be number")
		return
	}
	if len(parts) == 3 {
		switch r.Method {
		case http.MethodGet:
			a.countBatchDetail(w, id)
		case http.MethodPatch:
			a.updateCountBatch(w, r, id)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
		return
	}
	if len(parts) == 4 && r.Method == http.MethodPost {
		switch parts[3] {
		case "details":
			a.addCountDetail(w, r, id)
		case "confirm":
			a.confirmCountBatch(w, r, id)
		case "void":
			a.voidCountBatch(w, r, id)
		default:
			write(w, 404, resp{Code: 404, Message: "not_found"})
		}
		return
	}
	if len(parts) == 5 && parts[3] == "details" {
		detailID, err := strconv.Atoi(parts[4])
		if err != nil {
			bad(w, "detail id must be number")
			return
		}
		switch r.Method {
		case http.MethodPatch:
			a.updateCountDetail(w, r, id, detailID)
		case http.MethodDelete:
			a.deleteCountDetail(w, r, id, detailID)
		default:
			write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		}
		return
	}
	write(w, 404, resp{Code: 404, Message: "not_found"})
}

func (a *app) createCountBatch(w http.ResponseWriter, r *http.Request) {
	in, errs := readJSON(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if !canManageCounts(r, in) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"warehouse manager role required"}})
		return
	}
	countDate, owner := firstNonEmpty(value(in["count_date"], ""), value(in["counting_date"], "")), value(in["owner"], "")
	errs = []string{}
	if countDate == "" {
		errs = append(errs, "count_date is required")
	}
	if owner == "" {
		errs = append(errs, "owner is required")
	}
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	payload := map[string]any{"count_date": countDate, "owner": owner, "remark": value(in["remark"], ""), "details": []map[string]any{}}
	res, err := a.db.Exec(`INSERT INTO records(kind,name,status,payload) VALUES('count_batches',?,'draft',?)`, fmt.Sprintf("count-%s-%s", countDate, owner), encode(payload))
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	id, _ := res.LastInsertId()
	a.audit(value(in["actor"], owner), "create_count_batch", "count_batches", id, "")
	write(w, 201, resp{Code: 0, Message: "created", Data: map[string]any{"id": id}})
}

func (a *app) listCountBatches(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	rows, err := a.db.Query(`SELECT id,kind,name,status,payload,created_at,updated_at FROM records WHERE kind='count_batches' AND deleted_at IS NULL ORDER BY id DESC`)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id int
		var k, n, s, p, c, u string
		_ = rows.Scan(&id, &k, &n, &s, &p, &c, &u)
		payload := rawMap(p)
		if q.Get("status") != "" && q.Get("status") != s {
			continue
		}
		if q.Get("owner") != "" && q.Get("owner") != value(payload["owner"], "") {
			continue
		}
		if firstNonEmpty(q.Get("count_date"), q.Get("counting_date")) != "" && firstNonEmpty(q.Get("count_date"), q.Get("counting_date")) != value(payload["count_date"], "") {
			continue
		}
		out = append(out, map[string]any{"id": id, "kind": k, "name": n, "status": s, "payload": payload, "created_at": c, "updated_at": u})
	}
	total := len(out)
	start, end := (page-1)*size, page*size
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": out[start:end], "page": page, "size": size, "total": total}})
}

func (a *app) countBatchDetail(w http.ResponseWriter, id int) {
	b, ok := a.countBatch(id)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{
		"id": id, "kind": "count_batches", "name": b.name, "status": b.status,
		"count_date": value(b.payload["count_date"], ""), "owner": value(b.payload["owner"], ""), "remark": value(b.payload["remark"], ""),
		"details": countDetails(b.payload), "payload": b.payload,
	}})
}

func (a *app) updateCountBatch(w http.ResponseWriter, r *http.Request, id int) {
	in, errs := readJSON(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if !canManageCounts(r, in) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"warehouse manager role required"}})
		return
	}
	b, ok := a.countBatch(id)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	if b.status == "confirmed" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"confirmed batch cannot be edited"}})
		return
	}
	if b.status != "draft" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"batch must be draft"}})
		return
	}
	if v := firstNonEmpty(value(in["count_date"], ""), value(in["counting_date"], "")); v != "" {
		b.payload["count_date"] = v
	}
	if v := value(in["owner"], ""); v != "" {
		b.payload["owner"] = v
	}
	if _, ok := in["remark"]; ok {
		b.payload["remark"] = value(in["remark"], "")
	}
	res, err := a.db.Exec(`UPDATE records SET payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind='count_batches' AND id=? AND status='draft' AND deleted_at IS NULL`, encode(b.payload), id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"batch must be draft"}})
		return
	}
	a.audit(value(in["actor"], "system"), "update_count_batch", "count_batches", int64(id), "")
	write(w, 200, resp{Code: 0, Message: "updated"})
}

func (a *app) addCountDetail(w http.ResponseWriter, r *http.Request, id int) {
	in, errs := readJSON(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if !canManageCounts(r, in) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"warehouse manager role required"}})
		return
	}
	b, ok := a.countBatch(id)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	if b.status == "confirmed" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"confirmed batch cannot be edited"}})
		return
	}
	if b.status != "draft" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"batch must be draft"}})
		return
	}
	itemID, itemPresent, itemErrs := countIntField(in, "item_id", true)
	actual, actualPresent, actualErrs := countIntField(in, "actual_stock", true)
	errs = append(itemErrs, actualErrs...)
	if itemPresent && len(itemErrs) == 0 && itemID <= 0 {
		errs = append(errs, "item_id must be > 0")
	}
	if actualPresent && len(actualErrs) == 0 && actual < 0 {
		errs = append(errs, "actual_stock must be >= 0")
	}
	itemName, itemPayload, itemOK := a.itemPayload(itemID)
	if itemID > 0 && !itemOK {
		errs = append(errs, "item not found")
	}
	details := countDetails(b.payload)
	if itemOK && countDetailItemExists(details, itemID, 0) {
		errs = append(errs, "item already has count detail; update existing detail")
	}
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	detail := buildCountDetail(len(details)+1, itemID, itemName, itemPayload, actual, value(in["handling_note"], ""))
	details = append(details, detail)
	b.payload["details"] = details
	res, err := a.db.Exec(`UPDATE records SET payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind='count_batches' AND id=? AND status='draft' AND deleted_at IS NULL`, encode(b.payload), id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"batch must be draft"}})
		return
	}
	a.audit(value(in["actor"], "system"), "add_count_detail", "count_batches", int64(id), fmt.Sprintf("item_id=%d", itemID))
	write(w, 201, resp{Code: 0, Message: "created", Data: detail})
}

func (a *app) updateCountDetail(w http.ResponseWriter, r *http.Request, batchID, detailID int) {
	in, errs := readJSON(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if !canManageCounts(r, in) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"warehouse manager role required"}})
		return
	}
	b, ok := a.countBatch(batchID)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	if b.status == "confirmed" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"confirmed batch cannot be edited"}})
		return
	}
	if b.status != "draft" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"batch must be draft"}})
		return
	}
	details := countDetails(b.payload)
	idx := countDetailIndex(details, detailID)
	if idx < 0 {
		write(w, 404, resp{Code: 404, Message: "detail_not_found"})
		return
	}
	itemID := num(details[idx]["item_id"])
	actual := num(details[idx]["actual_stock"])
	if _, ok := in["item_id"]; ok {
		nextItemID, _, fieldErrs := countIntField(in, "item_id", false)
		errs = append(errs, fieldErrs...)
		if len(fieldErrs) == 0 && nextItemID <= 0 {
			errs = append(errs, "item_id must be > 0")
		}
		if len(fieldErrs) == 0 && nextItemID > 0 {
			itemID = nextItemID
		}
	}
	if _, ok := in["actual_stock"]; ok {
		nextActual, _, fieldErrs := countIntField(in, "actual_stock", false)
		errs = append(errs, fieldErrs...)
		if len(fieldErrs) == 0 && nextActual < 0 {
			errs = append(errs, "actual_stock must be >= 0")
		}
		if len(fieldErrs) == 0 && nextActual >= 0 {
			actual = nextActual
		}
	}
	itemName, itemPayload, itemOK := a.itemPayload(itemID)
	if itemID > 0 && !itemOK {
		errs = append(errs, "item not found")
	}
	if itemOK && countDetailItemExists(details, itemID, detailID) {
		errs = append(errs, "item already has count detail")
	}
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	note := value(in["handling_note"], value(details[idx]["handling_note"], ""))
	details[idx] = buildCountDetail(detailID, itemID, itemName, itemPayload, actual, note)
	b.payload["details"] = details
	res, err := a.db.Exec(`UPDATE records SET payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind='count_batches' AND id=? AND status='draft' AND deleted_at IS NULL`, encode(b.payload), batchID)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"batch must be draft"}})
		return
	}
	a.audit(value(in["actor"], "system"), "update_count_detail", "count_batches", int64(batchID), fmt.Sprintf("detail_id=%d,item_id=%d", detailID, itemID))
	write(w, 200, resp{Code: 0, Message: "updated", Data: details[idx]})
}

func (a *app) deleteCountDetail(w http.ResponseWriter, r *http.Request, batchID, detailID int) {
	in, errs := readOptionalJSON(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if !canManageCounts(r, in) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"warehouse manager role required"}})
		return
	}
	b, ok := a.countBatch(batchID)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	if b.status == "confirmed" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"confirmed batch cannot be edited"}})
		return
	}
	if b.status != "draft" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"batch must be draft"}})
		return
	}
	details := countDetails(b.payload)
	idx := countDetailIndex(details, detailID)
	if idx < 0 {
		write(w, 404, resp{Code: 404, Message: "detail_not_found"})
		return
	}
	details = append(details[:idx], details[idx+1:]...)
	for i := range details {
		details[i]["id"] = i + 1
	}
	b.payload["details"] = details
	res, err := a.db.Exec(`UPDATE records SET payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind='count_batches' AND id=? AND status='draft' AND deleted_at IS NULL`, encode(b.payload), batchID)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"batch must be draft"}})
		return
	}
	a.audit(value(in["actor"], "system"), "delete_count_detail", "count_batches", int64(batchID), fmt.Sprintf("detail_id=%d", detailID))
	write(w, 200, resp{Code: 0, Message: "deleted"})
}

func (a *app) confirmCountBatch(w http.ResponseWriter, r *http.Request, id int) {
	in, errs := readJSON(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if !canManageCounts(r, in) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"warehouse manager role required"}})
		return
	}
	b, ok := a.countBatch(id)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	if b.status != "draft" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"batch must be draft"}})
		return
	}
	actor := value(in["actor"], "system")
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	details := countDetails(b.payload)
	for _, d := range details {
		itemID, actual := num(d["item_id"]), num(d["actual_stock"])
		var itemName, itemPayloadText string
		if err = tx.QueryRow(`SELECT name,payload FROM records WHERE kind='items' AND id=? AND deleted_at IS NULL`, itemID).Scan(&itemName, &itemPayloadText); err != nil {
			write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"item not found"}})
			return
		}
		itemPayload := rawMap(itemPayloadText)
		book := num(itemPayload["stock"])
		diff := actual - book
		d["item_name"] = itemName
		d["book_stock"] = book
		d["difference"] = diff
		if diff == 0 {
			continue
		}
		itemPayload["stock"] = actual
		res, err := tx.Exec(`UPDATE records SET payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind='items' AND id=? AND deleted_at IS NULL`, encode(itemPayload), itemID)
		if err != nil {
			write(w, 500, resp{Code: 500, Message: "db_error"})
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"item not found"}})
			return
		}
		logPayload := map[string]any{"batch_id": id, "item_id": itemID, "item_name": itemName, "book_stock": book, "actual_stock": actual, "difference": diff, "handling_note": value(d["handling_note"], ""), "actor": actor, "type": "count_confirmed"}
		if _, err = tx.Exec(`INSERT INTO records(kind,name,status,payload) VALUES('stock_logs',?,'done',?)`, fmt.Sprintf("count-%d-item-%d", id, itemID), encode(logPayload)); err != nil {
			write(w, 500, resp{Code: 500, Message: "db_error"})
			return
		}
	}
	b.payload["details"] = details
	b.payload["confirm_time"] = time.Now().Format(time.RFC3339)
	b.payload["confirm_actor"] = actor
	res, err := tx.Exec(`UPDATE records SET status='confirmed',payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind='count_batches' AND id=? AND status='draft' AND deleted_at IS NULL`, encode(b.payload), id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"batch must be draft"}})
		return
	}
	if _, err = tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, "confirm_count_batch", "count_batches", id, value(in["remark"], "")); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "confirmed"})
}

func (a *app) voidCountBatch(w http.ResponseWriter, r *http.Request, id int) {
	in, errs := readJSON(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if !canManageCounts(r, in) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"warehouse manager role required"}})
		return
	}
	reason := value(in["reason"], "")
	if reason == "" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"reason is required"}})
		return
	}
	b, ok := a.countBatch(id)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	if b.status == "confirmed" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"confirmed batch cannot be edited"}})
		return
	}
	if b.status != "draft" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"batch must be draft"}})
		return
	}
	actor := value(in["actor"], "system")
	b.payload["void_reason"] = reason
	b.payload["void_time"] = time.Now().Format(time.RFC3339)
	b.payload["void_actor"] = actor
	res, err := a.db.Exec(`UPDATE records SET status='voided',payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind='count_batches' AND id=? AND status='draft' AND deleted_at IS NULL`, encode(b.payload), id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"batch must be draft"}})
		return
	}
	a.audit(actor, "void_count_batch", "count_batches", int64(id), reason)
	write(w, 200, resp{Code: 0, Message: "voided"})
}

func (a *app) stats(w http.ResponseWriter, r *http.Request) {
	rows, _ := a.db.Query(`SELECT kind,status,COUNT(*) FROM records WHERE deleted_at IS NULL GROUP BY kind,status ORDER BY kind`)
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var k, s string
		var c int
		_ = rows.Scan(&k, &s, &c)
		out = append(out, map[string]any{"kind": k, "status": s, "count": c})
	}
	diffQty, diffItems := a.latestCountStats()
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"by_kind_status": out, "latest_count_difference_qty": diffQty, "latest_count_difference_item_count": diffItems}})
}

func (a *app) audit(actor, action, kind string, id int64, note string) {
	_, _ = a.db.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, action, kind, id, note)
}

type countBatchState struct {
	id      int
	name    string
	status  string
	payload map[string]any
}

func (a *app) countBatch(id int) (countBatchState, bool) {
	var name, status, payload string
	err := a.db.QueryRow(`SELECT name,status,payload FROM records WHERE kind='count_batches' AND id=? AND deleted_at IS NULL`, id).Scan(&name, &status, &payload)
	if err != nil {
		return countBatchState{}, false
	}
	return countBatchState{id: id, name: name, status: status, payload: rawMap(payload)}, true
}

func (a *app) itemPayload(id int) (string, map[string]any, bool) {
	var name, payload string
	err := a.db.QueryRow(`SELECT name,payload FROM records WHERE kind='items' AND id=? AND deleted_at IS NULL`, id).Scan(&name, &payload)
	if err != nil {
		return "", nil, false
	}
	return name, rawMap(payload), true
}

func (a *app) latestCountStats() (int, int) {
	var payload string
	err := a.db.QueryRow(`SELECT payload FROM records WHERE kind='count_batches' AND status='confirmed' AND deleted_at IS NULL ORDER BY updated_at DESC,id DESC LIMIT 1`).Scan(&payload)
	if err != nil {
		return 0, 0
	}
	total, items := 0, 0
	for _, d := range countDetails(rawMap(payload)) {
		diff := num(d["difference"])
		if diff == 0 {
			continue
		}
		total += abs(diff)
		items++
	}
	return total, items
}

func countDetails(payload map[string]any) []map[string]any {
	rawDetails, ok := payload["details"].([]any)
	if !ok {
		return []map[string]any{}
	}
	out := []map[string]any{}
	for _, v := range rawDetails {
		if m, ok := v.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func countDetailIndex(details []map[string]any, detailID int) int {
	for i, d := range details {
		if num(d["id"]) == detailID {
			return i
		}
	}
	return -1
}

func countDetailItemExists(details []map[string]any, itemID, exceptDetailID int) bool {
	for _, d := range details {
		if exceptDetailID > 0 && num(d["id"]) == exceptDetailID {
			continue
		}
		if num(d["item_id"]) == itemID {
			return true
		}
	}
	return false
}

func buildCountDetail(id, itemID int, itemName string, itemPayload map[string]any, actual int, note string) map[string]any {
	book := num(itemPayload["stock"])
	return map[string]any{
		"id": id, "item_id": itemID, "item_name": itemName, "book_stock": book,
		"actual_stock": actual, "difference": actual - book, "handling_note": note,
	}
}

func countIntField(in map[string]any, field string, required bool) (int, bool, []string) {
	v, ok := in[field]
	if !ok || v == nil {
		if required {
			return 0, false, []string{field + " is required"}
		}
		return 0, false, nil
	}
	switch n := v.(type) {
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
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, true, []string{field + " must be integer"}
		}
		return int(i), true, nil
	default:
		return 0, true, []string{field + " must be integer"}
	}
}

func canManageCounts(r *http.Request, in map[string]any) bool {
	switch normalizeCountRole(value(in["role"], r.URL.Query().Get("role"))) {
	case "warehouse_manager", "warehouse_admin":
		return true
	}
	return false
}

func normalizeCountRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "warehouse_manager", "warehouse-manager", "warehouse manager":
		return "warehouse_manager"
	case "warehouse_admin", "warehouse-admin", "warehouse admin", "仓库管理员":
		return "warehouse_admin"
	default:
		return strings.TrimSpace(role)
	}
}

func readJSON(r *http.Request) (map[string]any, []string) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return nil, []string{"invalid json"}
	}
	return in, nil
}

func readOptionalJSON(r *http.Request) (map[string]any, []string) {
	if r.Body == nil || r.ContentLength == 0 {
		return map[string]any{}, nil
	}
	return readJSON(r)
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
func rawMap(s string) map[string]any {
	var v map[string]any
	if json.Unmarshal([]byte(s), &v) != nil || v == nil {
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
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
