# 办公耗材领用管理接口

纯后端 API 服务，使用 Go 编写并固定监听 `8112`，数据写入 SQLite。面向小团队行政人员和仓库管理员，管理人员、耗材分类、物品、领用申请、库存流水和操作日志，统一 JSON 响应，删除采用软归档。

题目要点：设计一套用于办公耗材管理的服务端接口集，承载物品登记、领用审批、归还登记和库存统计。创建物品需校验名称非空、库存不可为负、分类有效；领用申请需校验人员启用、数量为正、库存充足，同一人员对同一物品只能保留一条待处理申请。审批、归还和库存调整写入审计日志，并建议在事务中完成库存变化。统计接口返回低库存清单、今日领用、热门耗材排行和分类库存分布。项目难度中等，总代码量控制在 3000 行以内。

## 运行

```bash
go test ./...
DB_PATH=./data/supplies.db go run .
docker buildx build --platform linux/arm64,linux/amd64 -t supply-api:local .
docker run --rm -p 8112:8112 -v supply-data:/data supply-api:local
```

## 示例

```bash
curl http://localhost:8112/health
curl -X POST http://localhost:8112/api/items -H 'Content-Type: application/json' -d '{"name":"A4打印纸","actor":"admin","payload":{"stock":30,"category":"办公文具"}}'
curl 'http://localhost:8112/api/items?page=1&size=10&q=A4&sort=name'
curl -X POST http://localhost:8112/api/count_batches -H 'Content-Type: application/json' -d '{"role":"warehouse_manager","actor":"keeper","owner":"keeper","count_date":"2026-08-15","remark":"月度盘点"}'
curl -X POST http://localhost:8112/api/count_batches/1/details -H 'Content-Type: application/json' -d '{"role":"warehouse_manager","actor":"keeper","item_id":1,"actual_stock":28,"handling_note":"少 2"}'
curl -X PATCH http://localhost:8112/api/count_batches/1/details/1 -H 'Content-Type: application/json' -d '{"role":"warehouse_manager","actor":"keeper","actual_stock":27,"handling_note":"少 3"}'
curl -X DELETE 'http://localhost:8112/api/count_batches/1/details/1?role=warehouse_manager&actor=keeper'
curl -X POST http://localhost:8112/api/count_batches/1/confirm -H 'Content-Type: application/json' -d '{"role":"warehouse_manager","actor":"keeper"}'
curl -X POST http://localhost:8112/api/count_batches/2/void -H 'Content-Type: application/json' -d '{"role":"warehouse_manager","actor":"keeper","reason":"重复批次"}'
curl 'http://localhost:8112/api/count_batches?owner=keeper&count_date=2026-08-15&status=draft&page=1&size=10'
curl http://localhost:8112/api/count_batches/1
curl http://localhost:8112/api/stats
```
