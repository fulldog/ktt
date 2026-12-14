# V3 订阅与微信通知（W14、W20）

## 接入

- setup 追加 `notify.Models() []any`：`t_shop_subscription`、`t_message_grant`、`t_message_template`、`t_push_record`。同时需有 `foundation.Models()`、`t_user`；标签圈选需 `t_user_label_rel`。不在服务启动、请求或定时任务中迁移。
- 注册 `notify.Routes() []endpoint.Route`。路径相对 `/api/v1` 和 `/admin/v1`，统一鉴权注入 `user_id` / `admin_id`（uint64），后台按操作码做 RBAC。写操作与审计同事务。此包不自行注册路由、启动任务或读取环境变量。
- 业务调用 `notify.Enqueue(tx *gorm.DB, e notify.Event) error`。只能传业务事务的 `tx`，必须返回错误让调用方回滚。无需先检查订阅、授权或渠道；未授权不影响订单流程。仅写 `foundation.LocalMessage` 的 `event_type=notify`，不投递给 Demo。
- 定时调用 `notify.Tick(ctx context.Context, db *gorm.DB, sender notify.Sender) error`。传**非事务** DB；建议每分钟执行，记录非空错误并告警。每次最多处理 100 项，含每页最多 100 人的扇出任务。用同一个微信客户端复用 token。

示例（由宿主显式读取开关，默认关闭）：

```go
client := wechat.New(cfg.WeChatAppID, cfg.WeChatSecret)
enabled := os.Getenv("KTT_WECHAT_PUSH_ENABLED") == "true"
sender := wechat.NewPushSender(client, enabled)
// 在 cron 回调中：
return notify.Tick(ctx, db, sender)
```

沿用 `KTT_WECHAT_APP_ID`、`KTT_WECHAT_APP_SECRET`；仅配置登录凭据不会开启推送。开关未开、缺少凭据、`nil` 渠道均不向外发送；符合条件的记录保留 `processing/channel_disabled`，一分钟后复查，不消耗授权和发送次数。有待发送项时返回 `wechat.ErrPushDisabled`。不在日志、详情或审计中输出 OpenID、token、密钥或模板正文。测试用离线 `Sender` 和模拟 HTTP Transport，不能作为真实渠道验收。

## HTTP

统一 `{code,msg,data,trace_id}`，分页 `page=1&page_size=20`，每页最多 100。时间用 RFC3339，业务展示北京时间。所有示例 ID 和字段仅供联调，微信参数必须换成实际审核通过的模板。

- C52 `POST /api/v1/shop/subscription`、C54 `DELETE /api/v1/shop/subscription`：无请求体，返回 `subscribed,updated_at`。幂等设置本店订阅，不等于微信授权，不影响支付、提货等订单提醒。
- C53 `GET /api/v1/shop/subscription`：返回 `subscribed,templates`，后者只列启用映射，供小程序选择适用模板向微信申请授权。
- C55 `POST /api/v1/message-subscriptions`：一次授权一个模板，例如 `{"template_code":"arrival","template_id":"WX_ID","grant_event":"wx-ui-101","result":"accept"}`。`accept` 为一次性本地额度；`reject/ban/filter` 撤销同用户同编码可用额度。实际能否发送由微信确认。`grant_event` 为调用方生成的一次交互唯一键，同用户同编码同键重试返回原记录，不恢复已用额度；改结果或模板 ID 返回 409。
- A70 `GET /admin/v1/message-templates`：分页列表。A71 `POST /admin/v1/message-templates`、A72 `PUT /admin/v1/message-templates/{id}`：全量映射，例如 `{"code":"coupon_expiry","template_id":"WX_ID","event_type":"coupon_expiry","enabled":true,"field_map":{"name":"thing1","expires_at":"time2"}}`。`code` 为小写字母开头、最多 48 个小写字母/数字/下划线；编码及微信模板 ID 各自唯一，编码、事件用途不可更改。改微信 ID 会使旧授权失效。`field_map` 可选，方向为业务字段 → 微信字段，最多 20 项，目标不能重复；配置后只外发列出的字段，缺值跳过；留空按原键直传。
- A73 `POST /admin/v1/message-pushes`：仅 `activity`（运营活动编号与窗口由调用方给定）、`group_open`（业务 ID 必须是团 ID）。必传 `Idempotency-Key`；同管理员同键同参复用原批次，不重复圈选，异参 409。键和 `grant_event` 均为 1–96 个字母、数字或 `_.:-`。返回 `{"batch_no":"admin:7:summer-01","recipients":2}` 表示已建批，并非已发送。

```json
{
  "event_type":"activity","business_id":101,"template_code":"activity",
  "audience":"labels","label_ids":[1,2],
  "page":"pages/activity/detail?id=101","data":{"thing1":"活动开始"},
  "not_before":"2027-06-01T10:00:00+08:00","expires_at":"2027-06-01T18:00:00+08:00"
}
```

`audience` 可选 `all`、`subscribers`、`users`（另传 `user_ids`）、`labels`（另传 `label_ids`，最多 100 个标签，取并集）。按存在的用户去重，单批最多 500 人，超限 400，空集 404。`not_before` 可省略，`expires_at` 必填。开团即使选择全员仍复核订阅；受众快照不代表有授权。

- A74 `GET /admin/v1/message-pushes?batch_no=admin:7:summer-01&status=accepted`：分页明细，支持 `batch_no/status/user_id/event_type/template_code`。`processing` 待处理或重试中、`accepted` 微信明确受理（**不代表已读**）、`failed` 失败待核实、`skipped` 已跳过。`reason/attempts/next_run_at` 可用于排查；不同批次重复命中同一事件时记 `skipped/duplicate`。

## 业务事件

`Data` 必填，最多 20 个非空字符串字段，每值最多 512 字节；不传 `TemplateCode` 时默认等于事件类型，因此 A71 请按以下用途同名配置或在入队时显式指定编码。`Page` 仅限小程序内部路径。`NotBefore` 默认立即，执行区间左闭右开；`ExpiresAt` 必填。示例均在相应业务变更事务中执行，字段名由运营的 `field_map` 映射：

```go
// 首次发布：面向发布时已订阅且发送时仍订阅的用户。
if err := notify.Enqueue(tx, notify.Event{
    Type: notify.GroupOpen, BusinessID: groupID, Data: groupFields, ExpiresAt: cutoff,
}); err != nil { return err }
// 发布或修改截单时间：提前量由业务配置提供；到提醒时间再圈选有效参团人。
return notify.Enqueue(tx, notify.Event{
    Type: notify.Cutoff, BusinessID: groupID, Data: cutoffFields,
    NotBefore: cutoff.Add(-lead), ExpiresAt: cutoff,
})
```

```go
// 以下为四个独立触发点，分别选用对应的一项并返回 notify.Enqueue(tx, event)。
paid := notify.Event{Type: notify.Payment, BusinessID: orderID, UserID: payerID,
    Data: paymentFields, ExpiresAt: paidAt.Add(24*time.Hour)}
formed := notify.Event{Type: notify.GroupSuccess, BusinessID: groupID,
    Data: groupFields, ExpiresAt: pickupEnd}
ready := notify.Event{Type: notify.Arrival, BusinessID: orderID, UserID: buyerID,
    Data: pickupFields, ExpiresAt: pickupEnd}
coupon := notify.Event{Type: notify.CouponExpiry, BusinessID: userCouponID, UserID: holderID,
    Data: couponFields, NotBefore: expiry.Add(-24*time.Hour), ExpiresAt: expiry}
```

触发点依次为首次确认收款、有门槛团判定成功、**单个订单首次整单齐备**（不是批次入库）、未用券进入提醒窗口。团事件省略 `UserID` 时按用户扇出，指定则仅复核该用户。`group_open/payment/group_success/cutoff/arrival/coupon_expiry` 为六个业务事件字符串；`activity` 仅由 A73 发起。

发送及重试均按以下表字段复核，无需导入业务包。接入方须核对状态值：

- `t_user.id/openid`、`t_user_label_rel.user_id/label_id`。开团和截单要求 `t_group.status=open` 且未到 `cutoff_at`；截单提醒的 `ExpiresAt` 必须等于原截单时间，改期后旧任务跳过。成团要求 `min_quantity>0, decision=success, status=closed/ready`。
- `t_order.id/user_id/group_id/status/refund_status`：参团按 `paid/ready` 去重，支付允许 `paid/ready/completed`；到货仅 `ready` 且退款状态为空字符串、`none` 或 `partial`。已交货、退款冻结、取消和不属于该用户的订单不发到货提醒。
- `t_user_coupon.id/user_id/status/expires_at`：仅 `available` 且未过期。

## 可靠性边界

唯一键按用途、业务 ID、用户、模板编码生成，截单再含原截止时间。首次入队的正文、模板 ID 和时间生效；重复提交不改写任务。条件认领，发送前事务预留一次授权，外部 HTTP 不持有数据库锁，回写时核对认领次数和状态。缺模板、无授权、已退订、过期、业务失效均不调用渠道。

`Sender.Send(context.Context, wechat.Push) error` 仅显式受理返回 `nil`。`wechat.ErrPushTemporary` 表示明确未受理的临时失败，延迟 1/2/4/8 分钟，累计 5 次转 `manual` 并返回 `foundation.ErrRetryLimit`。`ErrPushDenied` 记跳过；`ErrPushRejected` 记失败。POST 超时、返回体缺失 `errcode`、未知错误或发送中租约过期均按 `unconfirmed` 转人工，避免自动重复发送。微信接口无本地事务原子性保证；人工核实前不要重置任务或补发过期事件。运营可通过 A74 分批复核，运维需接入告警。
