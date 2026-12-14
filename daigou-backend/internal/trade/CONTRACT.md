# V3 W06–08 交易及 A55

`trade.Models()` 只迁移 `Order`、`Item`、`Alloc`、`Payment`，对应 `t_order`、`t_order_item`、`t_order_discount_alloc`、`t_payment`。需要已有 foundation、member、catalog、variant、group、pickup、admin、marketing、notify 表。无运行时迁移。每个订单只允许一个渠道尝试，`out_trade_no=order_no`，`transaction_id` 成功前为 NULL。ID 为 uint64，金额分与数量为 int64；存储 UTC，展示北京时间 RFC3339，时间区间左闭右开。

宿主将 `trade.Routes(pay)` 的 12 条相对路由交给统一 JWT/RBAC，注入 `user_id`、`admin_id`（uint64），仅 C20 匿名。CB01 单独注册，保留原始请求体和微信头，不挂用户鉴权。复用同一 `wxpay.Payments`，不开放模拟支付接口。

```go
router.POST("/pay/wechat/notify", trade.Callback(db, pay))
// 建议每分钟调用，传非事务 DB；记录非空错误并告警。
err := trade.Tick(ctx, db, pay)
```

Tick 已调用 `group.CloseDue`，再按原商户单号查单、关单、裁定截单团；手动截单同样由 Tick 处理。在途和逾期订单不因查询/关单失败释放。普通查询间隔一分钟、认领窗口 90 秒，失败计入 `Payment.QueryFailures`，下次仍只查原单。需接入监控：连续 3 次失败或未明超过 10 分钟转人工，必要时关闭新支付。配置仅支持 `server_default`；关闭渠道、未装配或订单快照为 `server_backup` 则 C34 返回 503。停单开关不干预已收款回调、查单、取消或退款。

## 小程序

统一响应 `{code,msg,data,trace_id}`。下文列 `data`。C29 `POST /api/v1/orders/preview`：

```json
{"group_id":1,"pickup_point_id":1,"items":[{"sku_id":1,"quantity":3},{"sku_id":2,"quantity":2}]}
```

可选 `rule_id`、`user_coupon_id`（持券记录）、`activity_id` 三选一。仅 `settings.Current().MarketingEnabled=true` 才启用营销；没有批准比例配置，积分和成长值比例均为 0。试算不写单、不冻结。返回 `quote_version`、`expires_at`、`snapshot`（含团版本、点位地址/电话、提货时段、规则等）、`items`、逐件 `units`、`original_cents/discount_cents/payable_cents`。报价有效期最多 5 分钟且不跨截单，优惠到期、规则变更或库存不足仍拒绝。不要把营销的 `version` 当作订单的 `quote_version`。

C30 `POST /api/v1/orders`，必须传 `Idempotency-Key`，原请求追加 `quote_version` 和 `confirmed_cents`（C29 的 `payable_cents`），不回传价格表、用户身份或规则。示例：

```json
{"group_id":1,"pickup_point_id":1,"items":[{"sku_id":1,"quantity":3},{"sku_id":2,"quantity":2}],"quote_version":"替换为完整报价版本","confirmed_cents":12000}
```

返回 `Order`（含 `id/order_no/status=pending/expires_at`，此处为支付截止时间）。同用户同键同参返回原单当前状态，异参 409。SKU、团名额、券、活动、逐件分摊、库存流水、审计和 `group.MarkTraded` 一起提交。购买量对应 `Item.Quantity`，团价 `PriceCents`，商品目录标价 `ListPriceCents`，行净额 `NetCents`。`Alloc.UnitSeq` 从 1 开始，按 `OrderItemID` 取 `NetCents`，不能用平均单价退款。

- C34 `POST /api/v1/orders/{id}/pay` 空体或 `{}`，仅一次发起，返回微信 `JSAPIParams`。调用前持久化尝试、释放数据库锁；客户端结果不入账。重复发起 409，渠道不明 503，查 C32；未明不换单号重付。CB01 和主动查询共用入账，渠道验真后按原单号、付款人、币种、全款、交易号核对。首次成功在同事务实扣、核券、写 `notify.Payment`，提交或确认重放才应答 204。
- C33 `POST /api/v1/orders/{id}/cancel` 空体或 `{}`，未尝试支付直接关闭；已有尝试持久化 `closing`，查单确认已关闭或 `NOTPAY` 且微信关单确认后释放。已实付返回 409，核实中 503，已取消重放不重复释放。截止前实付可在截单后补记；截止时刻起或本地已关闭后收款走下文异常款。
- C31 `GET /api/v1/orders?status=paid&page=1&page_size=20`，状态 `pending/paid/ready/completed/cancelled`。C32 `GET /api/v1/orders/{id}` 含历史快照、订单行 `due_qty`、逐件分摊、付款和退款汇总。仅本人，内部备注、OpenID 不对外返回。黑名单禁新交易，不拦历史查询与取消。
- C20 `GET /api/v1/groups/{id}/participants` 返回 `{"participants":1,"quantity":5,"orders":1}`，按有效已付净件数统计，不返回个人信息。C22 `GET /api/v1/my/groups?role=joined|created`，默认参与，发起按当前团长，参与按 `paid/ready/completed`，分页去重。

## 后台

`admin` 角色全店，其余获 RBAC 授权的账号还须明确绑定点位，跨点不返回记录。所有列表 `page/page_size` 默认 1/20，最多 100。`from/to` 按创建时间筛选，RFC3339 的 `+` 需编码 `%2B`。

- A51 `GET /admin/v1/orders?group_id=1&pickup_point_id=1&status=paid`，另支持 `user_id/order_no/refund_status/from/to`、`cancelled_group_pending_refund=true`（团取消且实付大于已退）。A54 可复用 `trade.AdminOrderQuery(c,db)`，另验导出权限并脱敏。
- A52 `GET /admin/v1/orders/{id}` 附内部 `remark` 和支付流水；A53 `PATCH /admin/v1/orders/{id}/remark` 提交 `{"remark":"已核实"}`，空串清除，最多 512 字符，同事务审计。
- A55 `GET /admin/v1/payments?late=true`，支持 `status=pending|success|closed`、`group_id/pickup_point_id/user_id/order_id/out_trade_no/transaction_id/from/to`。按 `Payment.SuccessTime` 而非创建时间记资金入账日。

参数 40001、权限 40301、无权访问的他人单或不存在 40401、冲突 40901、依赖不可用 50301。回调不使用业务信封，验签失败/入账失败返回非 2xx。

## W09–11 事务契约

以下均在调用方同一 `db.Transaction` 内执行，错误必须向外返回。**先锁团，再订单，再按 SKU 升序锁行**；`LockOrder` 已包含这些锁。多单同团先按订单 ID 升序。不要在锁内访问渠道。所有写入方须使用同一锁顺序；退款建立、审结和交接均需重验权限、点位、金额与原状态。

```go
g, o, items, err := trade.LockOrder(tx, orderID)
if err != nil { return err }
// 申请时核对未交货、按 order_item_id + unit_seq 占用明确的 Alloc；
// 在退款明细记录件序号，更新 Item.RefundingQty、Order.RefundingCents 和 RefundStatus。
// 原支付按 order_id 读取，p.ChannelPayment() 可重建 wxpay.RefundRequest.Payment。
```

`RefundStatus` 初始 `none`，有未决必须设置非空阻塞状态（如 `pending/processing/failed`），部分已退且无未决为 `partial`，全退为 `full` 并将主状态改 `cancelled`。拒绝、明确失败释放占用后由退款模块重算状态；争议未清不得恢复资格。`trade.RefundClear(o)` 只接受空串、none、partial 且无金额占用，仍须逐行检查 `RefundingQty`。退款申请即冻结提货，核销还需 `g.Decision=="success"`、团及订单可交、净应提正数、每行 `AllocatedQty == Quantity-RefundedQty`、`DeliveredQty==0`，并复核码及点位。`AllocatedQty` 为含已交的净分配。营销单确认交接时同事务调用 `marketing.Handover(tx,o.ID)`。

正常退款成功示意（先锁订单、核验渠道成功、锁退款并按原状态去重，**尚未减掉** `RefundingQty` 时）：

```go
before, err := trade.RestoreRefund(tx, o.ID, refundNo, map[uint64]int64{itemID: 1})
if err != nil { return err }
if o.MarketingEnabled {
    res, err := marketing.Refund(tx, o.ID, refundNo, []marketing.UnitKey{{SKUID: skuID, Seq: seq}}, before)
    if err != nil { return err }
    if res.RefundCents != verifiedCents { return catalog.ErrConflict }
    // 还须核对 res.NetCents、res.Quantity 与本次退款后的订单一致。
}
// 调用方落成功流水、扣退款占用、增加 RefundedQty/RefundedCents、重算主状态和分货。
_, err = trade.Reevaluate(tx, g.ID)
return err
```

`RestoreRefund` 只处理普通 SKU 和团名额，入参按 **订单行 ID** 汇总；仅当前仍开放且尚未截止才回补。`Reevaluate(tx,groupID) (string,error)` 对 `closed/pending` 重判；有未决支付、退款占用、争议时返回 `pending,nil` 以便事务正常提交。核清后按净件数和有效拼团活动 `marketing.Decide` 决定 `success` 或 `review`，人数去重、件数、笔数、门槛存审计；有门槛成功入队 `notify.GroupSuccess`。已判不因后续缺货改判。采购初版在同事务先 `if err := trade.CheckProcurement(tx, groupID); err != nil { return err }`，只允许已截单成功、无未决且净件数正数。未成团由 A125 复核后人工逐单退。

**W10 晚到款入口**：`Payment.Status=success, Late=true`，`Order.Status=cancelled, RefundStatus=late_pending`，保留 `PaidCents/PaidAt`，不恢复订单、不实扣、不通知报名。事务写入唯一 `foundation.LocalMessage{EventType:trade.EventLatePayment, BusinessRef:outTradeNo}`，键 `trade:late:<paymentID>`。退款模块按原支付唯一建全额原路退款，使用 `Payment.ChannelPayment()`，成功后更新已退金额及 `full`、完成任务并 `Reevaluate`；此类单从未转实扣，**不再调用 RestoreRefund、marketing.Refund**。本包不消费该事件、不发起原路退款，接通前禁止真实收款。

验证：`go test ./internal/trade` 使用临时 SQLite 和仅测试用渠道；100 抢 10、100 次同键重放采用 6 连接，其他流程按单连接验证。包含多 SKU 及通知回滚、回调/查单竞争、超时、晚到款、截单/退款阻断、快照、权限、优惠分摊和活动限额。不替代隔离 MySQL 8 锁竞争、真实微信收退款、日结及真机验收。
