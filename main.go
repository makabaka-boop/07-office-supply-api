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
	if kind == "requests" {
		a.requests(w, r, parts)
		return
	}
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

func (a *app) requests(w http.ResponseWriter, r *http.Request, parts []string) {
	if len(parts) == 2 {
		switch r.Method {
		case http.MethodGet:
			a.listRequests(w, r)
		case http.MethodPost:
			a.createRequest(w, r)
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
		if r.Method == http.MethodGet {
			a.requestDetail(w, id)
			return
		}
		write(w, 405, resp{Code: 405, Message: "method_not_allowed"})
		return
	}
	if len(parts) == 4 && r.Method == http.MethodPost {
		switch parts[3] {
		case "approve":
			a.approveRequest(w, r, id)
		case "reject":
			a.rejectRequest(w, r, id)
		case "cancel":
			a.cancelRequest(w, r, id)
		default:
			write(w, 404, resp{Code: 404, Message: "not_found"})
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

func (a *app) createRequest(w http.ResponseWriter, r *http.Request) {
	in, errs := readJSON(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	body := requestBody(in)
	staffID, itemID, qty := num(body["staff_id"]), num(body["item_id"]), num(body["quantity"])
	errs = []string{}
	if staffID <= 0 {
		errs = append(errs, "staff_id is required")
	}
	if itemID <= 0 {
		errs = append(errs, "item_id is required")
	}
	if qty <= 0 {
		errs = append(errs, "quantity must be positive")
	}
	staffName, ok := a.staffEnabled(staffID)
	if staffID > 0 && !ok {
		errs = append(errs, "staff must be enabled")
	}
	itemName, _, ok := a.itemPayload(itemID)
	if itemID > 0 && !ok {
		errs = append(errs, "item not found or archived")
	}
	if staffID > 0 && itemID > 0 && a.hasPendingRequest(staffID, itemID) {
		errs = append(errs, "pending request already exists for staff and item")
	}
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	applicant := value(body["applicant"], value(in["actor"], staffName))
	if applicant == "" {
		applicant = staffName
	}
	now := time.Now()
	payload := map[string]any{
		"staff_id": staffID, "applicant": applicant, "item_id": itemID, "item_name": itemName,
		"quantity": qty, "application_date": now.Format("2006-01-02"), "applied_at": now.Format(time.RFC3339),
	}
	res, err := a.db.Exec(`INSERT INTO records(kind,name,status,payload) VALUES('requests',?,'pending',?)`, fmt.Sprintf("%s-%s", staffName, itemName), encode(payload))
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	id, _ := res.LastInsertId()
	a.audit(value(in["actor"], applicant), "create", "requests", id, "")
	write(w, 201, resp{Code: 0, Message: "created", Data: map[string]any{"id": id}})
}

func (a *app) listRequests(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	page, size := clamp(q.Get("page"), 1, 100), clamp(q.Get("size"), 10, 100)
	staffNames := a.staffNameMap()
	rows, err := a.db.Query(`SELECT id,kind,name,status,payload,created_at,updated_at FROM records WHERE kind='requests' AND deleted_at IS NULL ORDER BY id DESC`)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	defer rows.Close()
	filtered := []map[string]any{}
	for rows.Next() {
		var id int
		var k, n, s, p, c, u string
		_ = rows.Scan(&id, &k, &n, &s, &p, &c, &u)
		payload := rawMap(p)
		if !requestMatches(q.Get("applicant"), q.Get("item"), q.Get("item_id"), q.Get("status"), firstNonEmpty(q.Get("application_date"), q.Get("date")), s, payload, staffNames[num(payload["staff_id"])]) {
			continue
		}
		filtered = append(filtered, map[string]any{"id": id, "kind": k, "name": n, "status": s, "payload": payload, "created_at": c, "updated_at": u})
	}
	total := len(filtered)
	start, end := (page-1)*size, page*size
	if start > total {
		start = total
	}
	if end > total {
		end = total
	}
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{"items": filtered[start:end], "page": page, "size": size, "total": total}})
}

func (a *app) requestDetail(w http.ResponseWriter, id int) {
	row := a.db.QueryRow(`SELECT id,kind,name,status,payload,created_at,updated_at FROM records WHERE kind='requests' AND id=? AND deleted_at IS NULL`, id)
	var k, n, s, p, c, u string
	if err := row.Scan(&id, &k, &n, &s, &p, &c, &u); err != nil {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	payload := rawMap(p)
	write(w, 200, resp{Code: 0, Message: "ok", Data: map[string]any{
		"id": id, "kind": k, "name": n, "status": s, "payload": payload, "created_at": c, "updated_at": u,
		"approval_info":     approvalInfo(payload),
		"inventory_changes": a.requestStockLogs(id),
	}})
}

func (a *app) approveRequest(w http.ResponseWriter, r *http.Request, id int) {
	in, errs := readJSON(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if !canApprove(r, in) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"admin or warehouse manager role required"}})
		return
	}
	actor := value(in["actor"], "")
	if actor == "" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"actor is required"}})
		return
	}
	req, ok := a.requestRecord(id)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	if req.status != "pending" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"request must be pending"}})
		return
	}
	itemID, qty := num(req.payload["item_id"]), num(req.payload["quantity"])
	_, itemPayload, ok := a.itemPayload(itemID)
	if !ok {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"item not found or archived"}})
		return
	}
	before := num(itemPayload["stock"])
	if before < qty {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"stock is insufficient"}})
		return
	}
	after := before - qty
	itemPayload["stock"] = after
	now := time.Now().Format(time.RFC3339)
	req.payload["approval_remark"] = value(in["approval_remark"], value(in["remark"], ""))
	req.payload["approval_time"] = now
	req.payload["approver"] = actor
	tx, err := a.db.Begin()
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_error"})
		return
	}
	defer tx.Rollback()
	// Claim the request by transitioning pending -> approved first and verify the row
	// count. If zero rows match, a concurrent approve/reject/cancel already changed the
	// status after our pre-check read; we roll back without touching inventory, so stock
	// is never decremented and no stock log is written for a request that did not
	// actually transition.
	claim, err := tx.Exec(`UPDATE records SET status='approved',payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind='requests' AND id=? AND status='pending' AND deleted_at IS NULL`, encode(req.payload), id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := claim.RowsAffected(); n == 0 {
		write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"request is no longer pending"}})
		return
	}
	if _, err = tx.Exec(`UPDATE records SET payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind='items' AND id=? AND deleted_at IS NULL`, encode(itemPayload), itemID); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	logPayload := map[string]any{"request_id": id, "item_id": itemID, "quantity": qty, "change": -qty, "before_stock": before, "after_stock": after, "actor": actor, "type": "request_approved"}
	if _, err = tx.Exec(`INSERT INTO records(kind,name,status,payload) VALUES('stock_logs',?,'done',?)`, fmt.Sprintf("request-%d-approved", id), encode(logPayload)); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if _, err = tx.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, "approve_request", "requests", id, value(in["approval_remark"], value(in["remark"], ""))); err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if err = tx.Commit(); err != nil {
		write(w, 500, resp{Code: 500, Message: "tx_commit_failed"})
		return
	}
	write(w, 200, resp{Code: 0, Message: "approved"})
}

func (a *app) rejectRequest(w http.ResponseWriter, r *http.Request, id int) {
	in, errs := readJSON(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	if !canApprove(r, in) {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"admin or warehouse manager role required"}})
		return
	}
	actor, reason := value(in["actor"], ""), value(in["reject_reason"], "")
	if actor == "" || reason == "" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"actor and reject_reason are required"}})
		return
	}
	req, ok := a.requestRecord(id)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	if req.status != "pending" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"request must be pending"}})
		return
	}
	req.payload["approval_time"] = time.Now().Format(time.RFC3339)
	req.payload["approver"] = actor
	req.payload["reject_reason"] = reason
	req.payload["approval_remark"] = value(in["approval_remark"], value(in["remark"], ""))
	res, err := a.db.Exec(`UPDATE records SET status='rejected',payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind='requests' AND id=? AND status='pending' AND deleted_at IS NULL`, encode(req.payload), id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"request is no longer pending"}})
		return
	}
	a.audit(actor, "reject_request", "requests", int64(id), reason)
	write(w, 200, resp{Code: 0, Message: "rejected"})
}

func (a *app) cancelRequest(w http.ResponseWriter, r *http.Request, id int) {
	in, errs := readJSON(r)
	if len(errs) > 0 {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: errs})
		return
	}
	actor := value(in["actor"], "")
	if actor == "" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"actor is required"}})
		return
	}
	note := value(in["cancel_note"], value(in["note"], ""))
	if note == "" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"cancel_note is required"}})
		return
	}
	req, ok := a.requestRecord(id)
	if !ok {
		write(w, 404, resp{Code: 404, Message: "not_found"})
		return
	}
	if req.status != "pending" {
		write(w, 400, resp{Code: 400, Message: "validation_failed", Errors: []string{"request must be pending"}})
		return
	}
	// Only the applicant account recorded on the request may cancel it. Matching the
	// numeric staff id here would let any caller cancel by sending the staff id as actor.
	if actor != value(req.payload["applicant"], "") {
		write(w, 403, resp{Code: 403, Message: "forbidden", Errors: []string{"only applicant can cancel pending request"}})
		return
	}
	req.payload["cancel_note"] = note
	req.payload["cancel_time"] = time.Now().Format(time.RFC3339)
	req.payload["cancel_actor"] = actor
	res, err := a.db.Exec(`UPDATE records SET status='canceled',payload=?,updated_at=CURRENT_TIMESTAMP WHERE kind='requests' AND id=? AND status='pending' AND deleted_at IS NULL`, encode(req.payload), id)
	if err != nil {
		write(w, 500, resp{Code: 500, Message: "db_error"})
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		write(w, 409, resp{Code: 409, Message: "conflict", Errors: []string{"request is no longer pending"}})
		return
	}
	a.audit(actor, "cancel_request", "requests", int64(id), note)
	write(w, 200, resp{Code: 0, Message: "canceled"})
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
	write(w, 200, resp{Code: 0, Message: "ok", Data: out})
}

func (a *app) audit(actor, action, kind string, id int64, note string) {
	_, _ = a.db.Exec(`INSERT INTO audit_logs(actor,action,kind,target_id,note) VALUES(?,?,?,?,?)`, actor, action, kind, id, note)
}

type requestState struct {
	id      int
	status  string
	payload map[string]any
}

func (a *app) staffEnabled(id int) (string, bool) {
	var name, status string
	err := a.db.QueryRow(`SELECT name,status FROM records WHERE kind='staff' AND id=? AND deleted_at IS NULL`, id).Scan(&name, &status)
	if err != nil {
		return "", false
	}
	return name, status == "active" || status == "enabled"
}

func (a *app) staffNameMap() map[int]string {
	out := map[int]string{}
	rows, err := a.db.Query(`SELECT id,name FROM records WHERE kind='staff' AND deleted_at IS NULL`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		var name string
		if rows.Scan(&id, &name) == nil {
			out[id] = name
		}
	}
	return out
}

func (a *app) itemPayload(id int) (string, map[string]any, bool) {
	var name, payload string
	err := a.db.QueryRow(`SELECT name,payload FROM records WHERE kind='items' AND id=? AND deleted_at IS NULL`, id).Scan(&name, &payload)
	if err != nil {
		return "", nil, false
	}
	return name, rawMap(payload), true
}

func (a *app) hasPendingRequest(staffID, itemID int) bool {
	rows, err := a.db.Query(`SELECT payload FROM records WHERE kind='requests' AND status='pending' AND deleted_at IS NULL`)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var payload string
		_ = rows.Scan(&payload)
		p := rawMap(payload)
		if num(p["staff_id"]) == staffID && num(p["item_id"]) == itemID {
			return true
		}
	}
	return false
}

func (a *app) requestRecord(id int) (requestState, bool) {
	var status, payload string
	err := a.db.QueryRow(`SELECT status,payload FROM records WHERE kind='requests' AND id=? AND deleted_at IS NULL`, id).Scan(&status, &payload)
	if err != nil {
		return requestState{}, false
	}
	return requestState{id: id, status: status, payload: rawMap(payload)}, true
}

func (a *app) requestStockLogs(id int) []map[string]any {
	rows, err := a.db.Query(`SELECT id,kind,name,status,payload,created_at,updated_at FROM records WHERE kind='stock_logs' AND deleted_at IS NULL ORDER BY id ASC`)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var logID int
		var k, n, s, p, c, u string
		_ = rows.Scan(&logID, &k, &n, &s, &p, &c, &u)
		payload := rawMap(p)
		if num(payload["request_id"]) != id {
			continue
		}
		out = append(out, map[string]any{"id": logID, "kind": k, "name": n, "status": s, "payload": payload, "created_at": c, "updated_at": u})
	}
	return out
}

func requestBody(in map[string]any) map[string]any {
	out := map[string]any{}
	if p, ok := in["payload"].(map[string]any); ok {
		for k, v := range p {
			out[k] = v
		}
	}
	for _, k := range []string{"staff_id", "applicant_id", "applicant", "item_id", "quantity"} {
		if v, ok := in[k]; ok {
			out[k] = v
		}
	}
	if out["staff_id"] == nil && out["applicant_id"] != nil {
		out["staff_id"] = out["applicant_id"]
	}
	return out
}

func requestMatches(applicant, item, itemID, status, date, rowStatus string, payload map[string]any, staffName string) bool {
	if status != "" && rowStatus != status {
		return false
	}
	if applicant != "" {
		// The applicant filter accepts the applicant account, the staff id, or the
		// staff's display name, so callers can search by whichever they have.
		if applicant != value(payload["applicant"], "") && applicant != strconv.Itoa(num(payload["staff_id"])) && applicant != staffName {
			return false
		}
	}
	// item_id filters by exact item id; item filters by item name substring. The two
	// parameters are kept distinct so the calling convention is consistent.
	if itemID != "" && itemID != strconv.Itoa(num(payload["item_id"])) {
		return false
	}
	if item != "" && !strings.Contains(value(payload["item_name"], ""), item) {
		return false
	}
	if date != "" && date != value(payload["application_date"], "") {
		return false
	}
	return true
}

func approvalInfo(payload map[string]any) map[string]any {
	return map[string]any{
		"approval_remark": value(payload["approval_remark"], ""),
		"approval_time":   value(payload["approval_time"], ""),
		"approver":        value(payload["approver"], ""),
		"reject_reason":   value(payload["reject_reason"], ""),
		"cancel_note":     value(payload["cancel_note"], ""),
		"cancel_time":     value(payload["cancel_time"], ""),
		"cancel_actor":    value(payload["cancel_actor"], ""),
	}
}

func canApprove(r *http.Request, in map[string]any) bool {
	role := value(in["role"], r.URL.Query().Get("role"))
	return role == "admin" || role == "manager" || role == "warehouse_manager"
}

func readJSON(r *http.Request) (map[string]any, []string) {
	var in map[string]any
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return nil, []string{"invalid json"}
	}
	return in, nil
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
