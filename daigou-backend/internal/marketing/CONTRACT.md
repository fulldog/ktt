# V3 W16–18 营销接入

宿主将 `marketing.Models()` 的九表加入 setup，将 `marketing.Routes()` 的 27 个操作交给统一路由、JWT 和 RBAC。还需 `foundation.Models()`、`notify.Models()`、会员、商品、规格、团和团明细表。包内不启动协程、不自行迁移、不访问微信，不改普通库存。按项目约定数据库使用 UTC，业务窗口传北京时间 RFC3339，左闭右开。金额全部为整数分。

## 营销开关

`settings.Current(db).MarketingEnabled` 默认关闭。用 A88 读取当前版本，经批准后 A89 `PUT /admin/v1/system-configs/marketing_enabled` 发布，例如 `{"version":0,"value":true}`。配置读取失败时新营销操作返回错误，不降级放行。

- 关闭时 C42、C43、C48、C50 隐藏可用目录，C51 返回 404；新增 C44、C49、启用状态的后台配置写入和启用营销的 `Quote` / `Reserve` 返回 409。仍可保存未启用配置和停用既有配置。
- 幂等事务内检查开关，已成功的领券和兑换可凭原键查询同一结果。保留 C45–47、管理查询、过期任务和历史订单履约。开关重启后旧报价不可沿用；启用营销的报价摘要包含当前系统规则版本。

## 订单事务

`Input` 只能由服务端组装。上层从已批准配置决定 `Enabled`、比例、有效天数，严禁直接绑定用户 JSON。默认 `Enabled=false`，三个优惠 ID 和两种比例须为零。可直接使用 `Quote` / `Reserve` 得到原价逐件分摊，不产生营销记录。**订单保存下单时的 Enabled；只对当时为 true 的订单调用后续营销钩子**，不能因今天关掉营销而漏退旧券、漏发旧权益。未获批准时上层也应关闭营销入口，后台各配置未显式 `enabled:true` 默认不上线。

```go
in := marketing.Input{
    Enabled: true, UserID: 7, GroupID: 31, UserCouponID: 91,
    PointsPerYuan: 1, GrowthPerYuan: 2, ValidDays: 365, // 联调示例，不是生产默认值
    Lines: []marketing.Line{
        {SKUID: 101, ProductID: 11, PriceCents: 2000, Qty: 3},
        {SKUID: 102, ProductID: 12, PriceCents: 3000, Qty: 2},
    },
}
quote, err := marketing.Quote(db, in) // C29，只读
```

`RuleID`（C42 规则）、`UserCouponID`（C45 持券记录，不是模板）、`ActivityID`（C51）最多选择一个，不自动替换失效优惠。每个 SKU 只传一行，单价用当前团价。满件只计算适用商品，不满足已选规则返回冲突；活动要求所有行都在同一活动中。折扣按 `floor(适用分 × (10000-pay_bps)/10000)` 计算，券不能将整单减至零。先按行原价占比分配优惠，余分按余数降序、SKU 升序，再在行内优先给小件序号。调换输入顺序不影响版本和余分归属。

C29、C30 由订单模块在事务中先调用 `group.LockForTrade(tx, groupID, pointID)` 核验团、点位、商品及授权。C30 在调用方 `foundation.Do` 内核实版本、期限、会员、SKU 和确认金额，生成内部订单 ID，再在**同一事务**调用：

```go
pricing, err := marketing.Reserve(tx, orderID, in, submittedQuoteVersion)
if err != nil { return err }
if pricing.PayableCents != confirmedCents { return catalog.ErrConflict }
// 接着按 SKU 升序扣普通库存、冻结团名额、写订单行和流水，并调用 group.MarkTraded(tx, groupID)；任一步出错必须返回错误。
```

`submittedQuoteVersion` 是 C29 返回的 `quote.Version`，不是现场重算后自行接受的新版本。该摘要涵盖用户、团、优惠选择、规则版本、策略、行价、数量及逐件分摊，不替代订单的点位、团版本校验。`Reserve` 先于普通库存扣减，锁定并复核活动、券和人限；调用方保存 `Input`、`Pricing` 及优惠来源，将每个 `Unit` 的 `SKUID` 映射到 `order_item_id`，写 `unit_seq`（从 1 起）、`discount_cents` 和 `net_cents` 到 `t_order_discount_alloc`。重复创建由外层幂等请求返回原单，不重复执行 `Reserve`。

以下函数要求传已开启的同一个 `*gorm.DB` 事务。所有错误（包括状态冲突、金额不符）必须向外返回，禁止吞错提交。调用方先以统一顺序锁订单及明细，执行业务鉴权、旧状态条件更新和外部流水去重。

- `Release(tx, orderID) error`：主动取消或超时且渠道确认未付款后调用。释放活动冻结数和人限，返未过期券；过期券变 `expired`。已关单的晚到款走上层原路退，不调用 `Pay`。
- `Pay(tx, orderID) error`：CB01 或查单验真且金额核对成功，冻结转实扣、券 `held → used`，仅写积分和成长值的待生效增量。既有预占按快照结转，不能因活动已结束拒记已核实的成功款。
- `Refund(tx, orderID, refundNo, []marketing.UnitKey{{SKUID:102, Seq:2}}, beforeCutoff) (marketing.RefundResult,error)`：只在 CB02/查单确认成功时调用。申请时由订单模块按原分摊锁定具体件，未决阻止交接；失败、拒绝不调此函数。核对返回 `RefundCents` 与渠道金额、`NetCents` 与累计净收、`Quantity` 与剩余件数。相同退款号和件集合重放返回原回执，换件或跨退款号重退同件冲突。`beforeCutoff` 由锁定的团状态和时间决定，只在截单前回补活动余量；普通库存、团名额另由调用方同步。全退返未过期券，部分退不追收折扣、不返券。
- `Decide(tx, activityID) (marketing.Decision,error)`：限拼团，活动结束/截单且订单侧已核清在途支付退款后调用。一个预约团对应一个拼团活动；仅统计该活动已付款净件数，有未付占用返回冲突。首次结果 `formed` 或 `review` 和件数冻结，之后重读 `Orders` 可查每笔状态、剩余件数及净额。`review` 必须阻断采购和交货；上层 A125 复核后才可逐单发起退款并追踪 `t_refund`，本包不代替渠道，不自动退款。成团后缺货不重判。
- `Handover(tx, orderID) error`：A60/A61 已核准齐货、点位、应交数、无未决退款，写唯一交接凭据时调用。将待生效转余额一次；黑名单不妨碍存量单退款、交接。支付、退款、交接分别按 `floor(整单净分 × 每元比例 / 100)` 计算权益或其差额。`ValidDays=0` 积分长期有效，正数自交接起算，成长值不随积分过期。

营销使用 `t_points_record` 的零额 `reserved` 锚点存储订单快照、剩余件数、已退款件和活动额度，`reservation_id` 唯一；不计作支付、不计入余额、不出现在 C47。待生效、入账、冲回、兑换、过期以事件增量记录。兑换先消耗最早到期的积分批次，扣分、发券和审计同事务，无实物订单。

宿主定时执行 `marketing.Tick(ctx, db)`，对剩余可用积分和闲置券做过期处理。`available` 券在 `[expires_at - 24h, expires_at)` 内条件认领，事务内用 `notify.Enqueue` 写 `coupon_expiry` 事件（业务 ID 为持券记录 ID，`NotBefore` 固定为到期前 24 小时），写入失败回滚认领。A71 配置同名模板，示例 `field_map` 为 `{"name":"thing1","expires_at":"time2"}`，以微信实际模板为准。宿主另行调度 `notify.Tick`，发送前复核持券状态、模板和 C55 授权；入队不代表已送达。占用中券必须等订单确认支付或关单，不由到期任务擅自释放。

## HTTP 联调

统一响应 `{code,msg,data,trace_id}`；列表参数 `?page=1&page_size=20`，最大每页 100。示例 ID 均替换为实际返回值；有效期要覆盖当前服务端时间。C42、C43、C48、C50、C51 可匿名；其余 C 端传 `Authorization: Bearer <用户令牌>`，所有 A 端传管理员令牌并授权对应操作码。写配置使用 `Content-Type: application/json`，POST 返回 `data.id`，PUT 传完整配置和后台列表中的当前 `version`，DELETE 为停用。后台可传 `Idempotency-Key` 重放；C44/C49 **必须**传，空体或 `{}`，同用户同操作同键异参 409。

```http
POST /admin/v1/discount-rules

{"name":"A 满三件九折","enabled":true,"starts_at":"2026-12-01T00:00:00+08:00","ends_at":"2027-01-01T00:00:00+08:00","min_qty":3,"pay_bps":9000,"product_ids":[11]}

POST /admin/v1/coupons
Idempotency-Key: issue-dec-01

{"name":"满百减十二","enabled":true,"starts_at":"2026-12-01T00:00:00+08:00","ends_at":"2027-01-01T00:00:00+08:00","type":"cash","min_cents":10000,"off_cents":1200,"source":"claim","total":200,"per_user":1}

GET /api/v1/coupons

POST /api/v1/coupons/8/claims
Idempotency-Key: claim-8-01

{}

GET /api/v1/my/coupons
GET /api/v1/discount-rules
GET /api/v1/points
GET /api/v1/points/records
```

A90–93 `/admin/v1/discount-rules`、A94–97 `/admin/v1/coupons`、A98–101 `/admin/v1/activities`、A102–105 `/admin/v1/points-goods` 均为 GET / POST / PUT `/{id}` / DELETE `/{id}`。A97 不影响已发券快照。折扣券改为 `"type":"percent","pay_bps":9000` 并省略 `off_cents`。兑换券须另建 `source:"exchange"` 模板（不可免费领取），下例假设其 ID 为 9。

```http
POST /admin/v1/points-goods

{"name":"40 积分换券","enabled":true,"coupon_id":9,"cost":40}

GET /api/v1/points/goods

POST /api/v1/points/goods/3/exchanges
Idempotency-Key: redeem-3-01

{}

GET /admin/v1/points-exchanges

POST /admin/v1/activities

{"name":"预约团价","enabled":true,"type":"group_buy","group_id":31,"starts_at":"2026-12-14T08:00:00+08:00","ends_at":"2026-12-14T12:00:00+08:00","min_qty":5,"per_user":2,"products":[{"sku_id":101,"price_cents":1800,"stock":10}]}

GET /api/v1/activities?group_id=31
GET /api/v1/activities/6
```

活动结束不得晚于团截止，规格必须属于该团且启用。`stock` 为总配额，PUT 扣除原冻结和已售后确定可订数；已有占用或实扣时不得改门槛、缩减人限或移除在用 SKU。秒杀用 `"type":"flash","min_qty":0`。人限为用户跨同一活动所有 SKU 的占用和净成交件数之和。C50/C51 展示的可订量取活动余量、`t_sku.available` 与 `t_group_item.limit_qty - reserved_qty - sold_qty` 三者最小值（最低为零），不重复扣 SKU 冻结数。A98 保留活动自身的配额数据；营销不代写团或 SKU 的库存。失效、商品不匹配或活动价高于当前团价的规格不公开。

## 回归基线

执行 `go test ./internal/marketing`，使用临时 SQLite 数据库、固定时钟和 `group.Models()` / `variant.Models()` 的实际表结构，不要求微信、MySQL 服务或预置账号。覆盖默认关停、开关切换后的幂等重放和旧单履约、团余量与 SKU 变化、提醒入队失败回滚及入队后用券的发送前复核。

- A×3、B×2 原价 12000；减 1200 后 A 每件 1800、B 每件 2700，应付 10800。退款失败回滚；成功退 B 一件后剩四件、净收 8100。示例 C46 在交接前 `{"points":0,"growth":0,"pending_points":81,"pending_growth":162}`，重复交接后 `{"points":81,"growth":162,"pending_points":0,"pending_growth":0}`。这是营销侧净额和权益验证，实物到货、核销及渠道对账仍须在上层联测。
- 三件各 100 分减 200 分，依次退 33、33、34 分恰好全退。规则更新后旧报价、重复退同件、超限、余额不足、未达标交接返回 409；黑名单新领券返回 403；缺幂等键返回 400。
- `TestConcurrentClaimsAndRedemptions` 使用多连接并发请求验证限领、总量、重放、发券失败回滚及余额不足；活动测试按项目 SQLite 单连接配置并发抢最后一份、跨 SKU 人限、退款前后库存和成团复核。生产 MySQL 的锁等待和渠道验收须在部署环境另测。
