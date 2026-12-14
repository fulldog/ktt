# V3 W11–W13 履约（采购、到货、异常与核销）

## 接入

- `Models() []any` 迁移 9 张表：`t_purchase_plan`、`t_purchase_plan_item`、`t_purchase_adjustment`、`t_arrival`、`t_arrival_item`、`t_arrival_alloc`、`t_inventory_exception`、`t_pickup_code`、`t_verification`。依赖 `foundation`、`admin`、`group`、`trade`、`marketing`、`notify`、`pickup`、`variant`、`member`、`catalog` 表，无运行时迁移。
- `Routes() []endpoint.Route` 返回 20 条相对路由（均非匿名）：`C35`、`C40–C41`、`C60–C62`、`A59–A66`、`A115–A119`、`A126`（不包含 A54）。宿主统一注入 `user_id` / `admin_id`（`uint64`）并执行 JWT 与后台 RBAC。
- 点位隔离：角色为 `admin` 或角色代码以 `finance` 结尾的后台账号可跨点访问；其余后台账号须 `point_assigned=true` 且绑定有效点位，跨点读写返回 `40301`。
- 定时快照：宿主可定期调用 `fulfillment.Tick(ctx, db)`（传非事务 DB），或由业务在事务内调用 `fulfillment.GeneratePurchasePlans(tx, groupID)`。生成前必调 `trade.CheckProcurement(tx, groupID)`，重复执行仅保留一份有效版本。

## 事务契约

所有写操作遵循 `trade` 锁顺序：**先锁团，再锁订单（同团多单按订单 ID 升序），再按 SKU 升序锁订单行**。

- `GeneratePurchasePlans(tx, groupID) ([]PurchasePlan, error)`：校验 `trade.CheckProcurement` 后按点位冻结版本 1 快照；原快照 `OriginalQty` 永不改写。
- `SettleShortageAdjustment(tx, eventNo, refundNo, refundItemID) error`：退款成功时绑定已确认缺货调整（`confirmed -> settled`），避免同一件缺货与退款重复扣减；重复同参数幂等，异参或状态冲突返回 `catalog.ErrConflict`。退款失败不调用，保持异常。
- `ReleaseAllocationForRefund(tx, orderID, refundNo, qty) error`：退款减少应交件数时，写负向 `t_arrival_alloc` 释放超额分配，并在同团同点内按 `(paid_at, order_no, id)` 重分配给等待订单，无等待单则记 `overage` 异常，同步刷新订单齐货状态与到货提醒。
- `RefreshOrderReadiness(tx, orderID) error`：退款结案或失败释放占用后重算订单 `paid <-> ready`、团 `closed -> ready`、提货码状态，并在单个订单首次整单齐备时同事务入队 `notify.Arrival`。

## 接口要点

统一响应 `{code,msg,data,trace_id}`，分页 `page=1&page_size=20`（上限 100），存储 UTC，展示北京时间 RFC3339，时间区间左闭右开。

- 采购与缺货：`C60` 查询本团各点采购版本及差异；`C62` 按当前版本号签认（旧版本 409，越点/无授权 403）；`C61` 仅登记团长缺货报告，不改资金状态、不直接退款。`A115–A116` 查询采购清单及快照；`A117` 确认缺货或追加纠正，单件缺货（`unit_seq`）仅关联一次有效调整。
- 到货与异常：`A64` 登记批次实收（支持 `Idempotency-Key` 及同点 `batch_no` 幂等重放），破损与错货隔离建异常且不参与分配，合格货仅在同团同点内按支付时间与订单号分配，超收不拒整批而记 `overage` 异常。`A63`/`A65` 查询批次；`A66` 按点位和规格核平 `qualified = delivered + allocated_undelivered + unallocated + disposed` 及隔离件数；`A118–A119` 查询并处置异常。
- 提货码与双入口核销：`C35` 一单一码，齐货且无在途退款才发码，`?refresh=true` 替换同一单凭证。`A126` 按码或订单预览资格与阻断原因，不修改任何状态。`A60`（扫码）与 `A61`（主管直接核销，必填 `evidence` 与 `reason`）共用同一交货事务，依赖 `u(success_order_id)` 保证同单仅成功一次，与在途退款互斥；成功同事务更新订单/明细/提货码/团状态，若 `Order.MarketingEnabled=true` 则同事务调用 `marketing.Handover(tx, orderID)`。`C40–C41`/`A59` 查询核销记录及失败原因；`A62` 仅追加异常说明，不改写成功/失败结果与已交数量。

## 验证

执行 `go test ./internal/fulfillment`：使用临时 SQLite 覆盖 9 表 20 路由注册、无券样单全链路（收 12000、退 3000、净 9000、交 4 件、核销 1 笔）、采购准入、版本签认、缺货单件去重、到货分配排序与跨点隔离、破损/错货/超收与余货处置、退款释放重分配、双入口互斥、营销同事务 `Handover` 及角色点位权限校验。
