# V3 W09–10 退款、取消团与日结对账

`refund.Models()` 迁移四张表：`Refund`、`Item`、`Reconciliation`、`ReconciliationDetail`，对应 `t_refund`、`t_refund_item`、`t_reconciliation`、`t_reconciliation_detail`。依赖已有 `foundation`、`admin`、`member`、`catalog`、`variant`、`group`、`pickup`、`marketing`、`notify`、`settings`、`trade` 表，无运行时迁移。ID 为 `uint64`，金额分和数量为 `int64`；数据库存储 UTC，接口按北京时间 RFC3339 返回。

## 装配与调度

宿主将 `refund.Routes(channel)` 返回的 9 条相对路径交给统一 JWT/RBAC（注入 `user_id`/`admin_id`），CB02 独立挂载不挂用户鉴权，复用同一 `wxpay.Client`（无模拟成功入口）：

```go
router.POST("/pay/wechat/refund-notify", refund.Callback(db, pay))
// 建议每分钟调用，传非事务 DB；消费晚到款事件、轮询在途退款、10:00 CST 后导入昨日微信账单。
err := refund.Tick(ctx, db, pay)
// 也可按指定北京时间业务日 YYYY-MM-DD 幂等执行日结导入：
rec, err := refund.Reconcile(ctx, db, pay, "2026-12-13")
```

## 路由清单

- **C36** `POST /api/v1/orders/{id}/refunds`：用户按订单行与件数申请全额或部分退款（必传 `Idempotency-Key`）。金额由后端按 `t_order_discount_alloc` 未占用 `unit_seq` 逐件累加计算，拒绝任何客户端金额字段。申请即锁定 `RefundingQty`/`RefundingCents` 并冻结提货，已核销订单返回 409。
- **C37** `GET /api/v1/orders/{id}/refunds`：查询本人订单退款列表、各行可退件数及按未占用分摊计算的精确可退余额、`refund_clear` 状态。
- **A56** `GET /admin/v1/refunds`：按订单、团、点位、用户、退款号、渠道退款号、缺货调整号、状态（及 `open=true`）、类型与时间窗分页查询退款。
- **A57** `POST /admin/v1/orders/{id}/refunds`：平台按行发起退款（必传 `Idempotency-Key`，支持可选 `adjustment_no` 防同件重复调整），同样由后端按件算额并进入待审核占用。
- **A120** `POST /admin/v1/refunds/{id}/review`：审核 `pending` 退款。`reject`（须填原因）释放占用并重算订单状态及 `trade.Reevaluate`；`approve` 在事务内落 `processing` 后释放锁再调 `wxpay.Refunds.Refund`。渠道超时/异常保留占用，由 `Tick` 凭原 `refund_no` 查单，不换号重退。
- **CB02** `POST /pay/wechat/refund-notify`：验签解密后经 `lookupRefundRequest` 绑定本地退款及原支付，与 A120、`Tick` 共用幂等入账 `applyChannelResult`。验签失败 401，未装配 503，核验/入账失败 500，首次入账或确认重放返回 204。
- **A125** `POST /admin/v1/groups/{id}/cancel`：主管确认取消团。锁定团及团内订单，存在未付在途或已核销订单拒绝；更新团为 `cancelled` 冻结履约（`trade.CheckProcurement` 阻断），仅返回 `pending_refund_orders` 待人工逐单退款，**不批量自动退**。
- **A58** `GET /admin/v1/reconciliations`：按业务日、渠道、状态分页查询日结汇总。
- **A121** `GET /admin/v1/reconciliations/{id}/differences`：按事件类型（`payment`/`refund`）、差异类型（`channel_only`/`local_only`/`amount_mismatch`/`cross_day_processing`）、处理状态、责任人、单号查询逐笔差异。
- **A122** `PATCH /admin/v1/reconciliation-differences/{id}`：分派责任人、设期限、记录证据并复核结案（结案须同时具备 `evidence` 与 `review_note`），不修改 `t_payment`/`t_refund` 原流水，同步更新汇总 `open_diff_count` 与状态。

## 锁顺序、事务与权限约束

1. **统一锁顺序**：所有涉及订单/退款的写事务先调用 `trade.LockOrder(tx, orderID)`（团 → 订单 → 订单行按 `sku_id` 升序），再锁 `t_refund`/`t_payment`，禁止在锁内访问微信渠道。
2. **成功入账顺序**：正常单确认渠道 `SUCCESS` 后，在扣减 `RefundingQty` 前先调 `trade.RestoreRefund`，营销单再调 `marketing.Refund` 并核对 `RefundCents`/`NetCents`/`Quantity`，随后扣占用、增已退、全退转 `cancelled` 并调 `trade.Reevaluate`。`CLOSED` 释放占用；`ABNORMAL` 保留占用并维持阻塞态。
3. **晚到款消费**：`Tick` 消费 `trade` 写入的 `foundation.LocalMessage`（`EventType == trade.EventLatePayment`），按 `LATE<paymentID>` 建全额原路退，成功后标记消息 `done`、置订单 `full` 并 `Reevaluate`，**不调用 `trade.RestoreRefund` 或 `marketing.Refund`**。
4. **日结口径与权限**：按北京业务日 `[00:00, 次日 00:00)` 分别以 `Payment.SuccessTime`、`Refund.SuccessTime` 归属收退款，跨日退款记入退款成功日；同日同摘要账单重复导入幂等返回。`admin` 与角色代码以 `finance` 结尾的账号可跨点查资金及日结；其余非 `admin` 账号须明确绑定点位且仅限本点位，无跨点日结权限。

## 验证

执行 `go test ./internal/refund`，基于临时 SQLite 覆盖有券样单（10800/2700/8100 与失败回滚、ABNORMAL 阻断）、三件 100 分（33/33/34 与返券）、晚到款消费、重复回调、跨日退款入账日、重复导入账单、差异复核、A125 取消团冻结与权限隔离。
