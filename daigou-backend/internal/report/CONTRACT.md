# V3 W14-T03 / W20-T03 订单导出与经营看板

本包不新建表（无 `Models()`），只提供 `Routes() []endpoint.Route`，包含 2 条后台相对路由（挂载在 `/admin/v1`，鉴权 `AdminBearer`，宿主注入 `admin_id` 为 `uint64`）：

- `A54` `GET /admin/v1/order-exports`：按筛选条件导出脱敏 Excel 明细。
- `A75` `GET /admin/v1/dashboard/summary`：订单、金额、人数、交接与对账差异汇总。

## 权限与点位口径

A54 和 A75 均在处理器内复验后台账号启用状态、`t_role_permission`/`t_permission` 对应权限码（`A54` / `A75`）及点位范围：

- 角色代码为 `admin` 或以 `finance` 结尾的账号可跨点位查询，并可按可选 `pickup_point_id` 缩小范围。
- 其他账号必须绑定且指向**启用中**的自提点（经 `pickup.ActiveID` 复核）；未绑定或点位已停用返回 403（`40301`）。点位账号请求其他点位时返回空集/零值，不泄露跨点数据。

## A54 订单导出（Excel 契约）

复用 `trade.AdminOrderQuery(c, db)`，与 A51 共用筛选参数：`group_id`、`pickup_point_id`、`user_id`、`order_no`、`status`、`refund_status`、`cancelled_group_pending_refund`、`from`、`to`（创建时间左闭右开，RFC3339，`+` 需 URL 编码）。

- 成功响应直接写入二进制 Excel（`Content-Type: application/vnd.openxmlformats-officedocument.spreadsheetml.sheet`、`Content-Disposition: attachment; filename="order-exports-YYYYMMDD-HHMMSS.xlsx"`、`Cache-Control: no-store`），随后返回 `nil, nil` 配合 `endpoint.Serve` 的 `c.Writer.Written()` 检查，不再包裹 JSON 信封。
- 参数错误、权限不足或查询失败在写入响应前返回错误，沿用统一 JSON 错误码（`40001`/`40301`/`50001`）。
- 工作簿含两个工作表，时间统一展示北京时间 RFC3339，金额单位均为分：
  1. `订单明细`：每条 `t_order_item` 一行（按订单创建时间倒序、行按 `sku_id` 升序）。**订单级金额列**（`订单原价(分)`、`订单优惠(分)`、`订单应付(分)`、`订单实付(分)`、`订单已退(分)`、`订单净额(分)`）仅写在每笔订单的第一行，同单后续行留空，确保整列求和不因多 SKU 重复累计；每行同时保留行级 `单价(分)`、`行优惠(分)`、`行净额(分)` 及 `购买件数`、`已退件数`、`已交件数`、`待提件数`。
  2. `订单汇总`：每笔订单一行，列示件数合计与订单级金额，与 `订单明细` 整列求和一致。
- **脱敏规则**：不输出手机全号（仅通过 `member.User.Profile()` 输出脱敏手机号如 `138****5678` 或 `****`）、不输出 `OpenID`、不输出提货码/核销码、不输出内部备注；`渠道交易号` 仅对 `admin` 及 `*finance` 角色输出，点位角色留空。

## A75 经营看板

查询参数：`from`、`to`（可选，左闭右开 RFC3339）、`group_id`、`pickup_point_id`。

返回字段（金额均为分，窗口起止为北京时间）：

- `paid_orders`：按 `t_order.paid_at` 落入窗口的首次成功支付订单数；另列 `cancelled_orders`（取消单）与 `full_refund_orders`（全退单）。
- `participants`：有效参团人数（`status IN ('paid','ready','completed')` 且 `quantity > refunded_qty`），按 `COUNT(DISTINCT user_id)` 去重，同人多单及跨团均不重复计人。
- `paid_cents`：按 `t_payment.success_time` 统计的成功支付总额；`refunded_cents` / `refund_count`：按 `t_refund.success_time` 统计的成功退款额与笔数（跨日退款计入退款成功日）；`net_cents = paid_cents - refunded_cents`。
- `verified_orders` / `verified_quantity`：按 `t_verification` 成功核销记录（`success_order_id IS NOT NULL`）分开统计核销笔数与核销件数。
- `pending_pickup_orders` / `pending_pickup_quantity`：查询时点余额（不受 `from/to` 窗口限制），统计 `paid/ready` 订单中 `quantity - refunded_qty - delivered_qty > 0` 的待提笔数和件数。
- `reconciliation_open_count`：未闭环对账差异数（仅跨点角色或表含 `pickup_point_id` 时按范围统计）。

### 可选依赖表约定（表不存在时返回 0）

当下列下游模块表尚未迁移时，A54/A75 不报错、不以 `t_order` 字段拼凑假数，直接返回零值或空时间：

- `t_refund`：读取 `order_id`、`amount_cents`、`status`（`'success'`）、`success_time`。
- `t_verification`：读取 `success_order_id`（成功非空，失败为 NULL）、`verified_at`（无则回退 `created_at`）、可选 `quantity` / `delivered_qty`（无则关联 `t_order_item.delivered_qty` 汇总）。
- `t_reconciliation_detail`：读取 `status`（`<> 'resolved'`）或 `review_result`（空或 NULL）、可选 `pickup_point_id`、`created_at`。

验证：`go test ./internal/report` 在临时 SQLite 上覆盖 A54/A75 路由注册、权限与点位启停校验、Excel 脱敏与多行不重复累计、同人多单去重、跨日退款按成功日、核销笔数与件数分离、表缺失零值返回及 A54/A75 交叉复算。
