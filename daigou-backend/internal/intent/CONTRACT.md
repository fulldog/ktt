# W19-T01 代购意向

`Models() []any` 提供 `Request`（`t_purchase_request`）和 `Item`（`t_purchase_request_item`）。`Routes() []endpoint.Route` 提供 9 条非公开路由；调用方挂载统一鉴权、后台 RBAC 和 `endpoint.Serve`。C 接口使用 UserBearer、`user_id`，A 接口使用 AdminBearer、`admin_id`。意向仅记录需求，不创建订单、支付或正式采购清单，不读写 SKU 库存、不冻结团交易条件，也不自动转单。

## 提交与查看

**C23** `POST /api/v1/purchase-requests`。示例以用户 1、2，获商品 11 和点位 3 授权的团长 7，团 42（团长 7），运营 90 为例。均为测试数据，非登录凭据。

```json
{"group_id":42,"items":[{"name":"牛奶","spec":"250ml","unit":"盒","quantity":2,"remark":"冷藏"}]}
```

`items` 为 1–50 行，名称、规格、单位去首尾空白后必填，分别最多 128、128、32 字符；数量为 1–1000000 的整数，备注可选、最多 512 字符。严格单个 JSON 对象，不能指定用户、受理人或状态。黑名单用户不能新增，仍可查本人历史。`group_id` 省略或为 0 表示无团，初始 `assignee_id=0`，仅运营能分配。有关联团时按实时授权指定该团团长，无须有库存；不以意向作为交易资格凭据。

**C25** `GET /api/v1/purchase-requests/1` 仅提交人和当前获授权受理人可查。C23、C25、C28、A38 都返回含明细的意向；例如 C25 在受理后返回：

```json
{"code":0,"msg":"ok","trace_id":"example","data":{"id":1,"user_id":1,"group_id":42,"assignee_id":7,"status":"processing","version":2,"handler_type":"leader","handler_id":7,"handled_at":"2026-12-14T14:05:00+08:00","reason":"正在询价","created_at":"2026-12-14T14:00:00+08:00","updated_at":"2026-12-14T14:05:00+08:00","items":[{"id":1,"name":"牛奶","spec":"250ml","unit":"盒","quantity":2,"remark":"冷藏"}]}}
```

## 分配与进度

- **A38** `PATCH /admin/v1/purchase-requests/2/progress`：无团意向首次分配 `{"version":1,"assignee_id":7}`。可同时传 `status` 和 `reason`；省略受理人保持原值，传 0 收回运营。运营也可直接处理。关联团只能指派给当前有完整授权的该团团长；团移交后原受理人立即失去团长权限，新团长须经运营重新分配。
- **C28** `PATCH /api/v1/purchase-requests/1/progress`：`{"version":1,"status":"processing","reason":"正在询价"}`。仅当前受理团长能操作，不能提交 `assignee_id`。团长身份及授权不从令牌缓存取值。关联团使用 `group.CheckLeaderGroup(..., 0)` 验本人团及全部商品、点位；无团自由文本没有 SKU 和点位，须有运营明确指派且经 `group.CheckLeader` 验证至少一对有效授权。撤权、到期均实时生效。

新建 `pending`（待处理），`version=1`，尚无处理人和处理时间。可进入 `processing`（处理中）或直接 `completed`（已完成）、`rejected`（已拒绝）；处理中只能前进至两个终态。拒绝必须填非空 `reason`，原因最多 512 字符。非终态可只改分配；终态、回退、无状态或受理人变化的重复写入均冲突。每次 PATCH 传当前 `version`，成功后递增并返回最近一次处理人类型、ID、时间和原因。存储 UTC，接口按北京时间显示。每次提交、分配、处理与 `t_audit_log` 同事务；行锁加版本条件防止并发覆盖。

## 列表与汇总

- **C24** `GET /api/v1/my/purchase-requests`：仅本人提交记录。
- **C26** `GET /api/v1/leader/purchase-requests`、**C27** `GET /api/v1/leader/purchase-request-summary`：仅分配给本人的实时授权范围，先过滤后计数、分页或汇总。
- **A36** `GET /admin/v1/purchase-requests`、**A37** `GET /admin/v1/purchase-request-summary`：运营队列及汇总，支持 `assignee_id=0` 查未分配或指定受理人。

共用可选 `group_id`（0 无团）、`status`（默认全部状态）、`page`（默认 1）、`page_size`（默认 20，最多 100）。普通列表含明细，按创建时间倒序、同时间按 ID 升序。汇总按团、受理人、名称、规格、单位精确分组，不换算单位、不折叠大小写；`quantity` 为数量和，`request_count` 为去重意向数，`total` 为分组数，按分组最小明细 ID 升序。C27 `?group_id=42&status=processing` 的 `data` 示例：

```json
{"list":[{"group_id":42,"assignee_id":7,"name":"牛奶","spec":"250ml","unit":"盒","quantity":2,"request_count":1}],"total":1,"page":1,"page_size":20}
```

参数错误 40001，登录失效 40101，越权或黑名单新增 40301，记录不存在 40401。版本过期示例：HTTP 409 `{"code":40901,"msg":"状态冲突，请重新确认","data":null,"trace_id":"example"}`，请重查后再提交。

验证：`go test ./internal/intent`。SQLite 单连接覆盖九个接口、权限变更、汇总隔离、并发与审计回滚及交易数据不变；MySQL 8 仅离线验证锁和汇总 SQL，不代表已在真实实例压测。
