# W05 团与授权

`Models() []any` 迁移 `LeaderScope`、`Group`、`Item`（`t_leader_scope`、`t_group`、`t_group_item`）。`Routes(files *media.Service) []endpoint.Route` 返回 13 条相对路由。调用方负责挂载、登录与后台 RBAC。只有 C13、C16、C21 允许匿名 GET。

## 其他模块调用

- C38 由宿主把原 `GET /api/v1/pickup-points` 绑定至 `group.PublicPoints`，不重复计入 13 条路由。无 `group_id` 时委托 `pickup.PublicList`；如 `?group_id=42&page=1&page_size=20` 则先用 `PointIDs(db *gorm.DB, groupID uint64) ([]uint64, error)` 限定启用点，再计数分页。团或商品不可见为 404；到期、已截单或无授权返回空页，**不得退回全店点位**。
- A69 撤销团长时在同一事务停用其所有授权，恢复身份仍须重新授权。A87 删除点位前检查账号绑定、授权、团及订单引用；历史记录仍占用时只允许停用。
- 开团事务读取 `settings.Current`，保存 `cutoff_reminder_minutes`（默认 30，0 关闭提醒），通过 `notify.Enqueue` 入队 `group_open` 和截单前 `cutoff`，字段为 `group_id`、`title`、`cutoff_at`（北京时间）。改期时按新截止时间重排提醒；手动、定时关团事务复用原截止时间的提醒键，不额外发送已截单或成团通知。是否有模板、订阅或微信授权由通知任务判断，不阻断开关团；数据库入队失败则整笔回滚。依赖 `foundation.Models()` 和 `notify.Models()`，由宿主统一迁移。
- 定时器：`CloseDue(ctx context.Context, db *gorm.DB) error`，分批发现、逐团事务。手动提前截单同步提前 `cutoff_at`；定时任务延迟不延长截止时间。两者都只将 `open` 改为 `closed/pending` 并递增版本，写入 `closed_at` 和审计。交易模块负责查在途款、判定 `success/review`、采购准入与退款；重复关团不覆盖已有判定。
- 在调用方事务中用 `CheckLeader(tx *gorm.DB, userID, productID, pointID uint64) error` 验身份和精确授权；`CheckLeaderGroup(tx *gorm.DB, userID, groupID, pointID uint64) error` 另验本人团和全部商品。后者 `pointID=0` 指团内全部点，截单后仍可用于采购授权。二者均使用共享锁，不替代具体业务状态检查。
- 报价、下单、发起预支付：事务中先调 `LockForTrade(tx *gorm.DB, groupID, pointID uint64) (Group, error)`，锁团、团商品和按 ID 排序的 SKU，复核截止、团长权限、点位、商品、规格与专区。调用方仍须验用户可交易、团版本、请求 SKU 属于本团、价格、限额与实际库存，按 SKU 升序条件扣减。已收到的支付结果不要用此入口拦截。**成功预占同一事务内调 `MarkTraded(tx *gorm.DB, groupID uint64) error`**，即使日后释放至零也冻结条款；报价不得调用。已有 `reserved_qty` 或 `sold_qty` 非零时也禁止改条款。管理员只移交团长时不改订单或团商品。
- 所有 ID 和版本为 `uint64`；件数和分为 `int64`。`Group.PickupPointIDs` 按 JSON 序列化到 `pickup_point_ids`；`Item.SKUID` 对应 `sku_id`。库存不因开团而预占。存储 UTC，接口时间为 RFC3339 北京时间，截止及授权到期均不包含终点。

## 接口联调

以下均使用 JSON，后台 `/admin/v1` 带 AdminBearer，团长 `/api/v1` 写操作带 UserBearer。成功外层为 `{"code":0,"msg":"ok","data":...,"trace_id":"..."}`，下文主要列 `data`。示例假设用户 7、8 均已获团长身份，商品 11 属于启用专区 2，规格 31 有 20 件可订，点位 3 已启用。

**A124** `PUT /admin/v1/users/7/leader-scope` 全量覆盖，每行一个精确配对，不将两个独立列表做笛卡尔积。`expires_at` 可省略表示长期；`{"scopes":[]}` 撤销全部，省略 `scopes` 不会误清空。**A123** `GET /admin/v1/users/7/leader-scope` 返回身份和未撤销记录（含过期，按到期时间判断）。移交前同样为 8 授权。

```json
{"scopes":[{"product_id":11,"pickup_point_id":3,"expires_at":"2031-01-01T00:00:00+08:00"}]}
```

**C17** `POST /api/v1/groups`，**A32** `POST /admin/v1/groups` 额外传 `"leader_id":7`。下例开团成功返回团基本信息，包括 `id`、`version:1`、`status:"open"`、`decision:"pending"`。`product_id` 可省略由 SKU 推导，若传须匹配。`min_quantity` 至少 1，不能高于总限额；截单不晚于自提开始，自提开始早于结束。示例日期过期时请整体顺延。

```json
{
  "title":"周末水果团","zone_id":2,"min_quantity":3,
  "cutoff_at":"2030-03-01T19:00:00+08:00",
  "pickup_start":"2030-03-03T10:00:00+08:00",
  "pickup_end":"2030-03-03T19:00:00+08:00",
  "pickup_point_ids":[3],"pickup_note":"到店出示取货码",
  "items":[{"product_id":11,"sku_id":31,"price_cents":1990,"limit_qty":20}]
}
```

**C18** `PUT /api/v1/groups/42` 和 **A34** `PUT /admin/v1/groups/42` 全量替换上述配置，额外传当前 `"version":1`。C18 不能更换团长；A34 可仅传 `{"version":2,"leader_id":8}` 移交，不重写任何交易条件。跨团、原授权撤销、新配置中任意商品缺少任一点位授权均拒绝团长操作。

**C13** `GET /api/v1/groups?keyword=水果&zone_id=2&category_id=6&sort=desc&page=1&page_size=20` 按团名进行字面子串搜索，支持 `leader_id`、`status` 筛选。`sort=asc|desc` 对开团时间排序，同时间按 ID 升序；隐藏内容在统计前剔除。**A31** `GET /admin/v1/groups?leader_id=7&status=open` 同样分页，包含后台不可见于前台的配置。分页响应示例：`{"list":[],"total":0,"page":1,"page_size":20}`。

**A33** `GET /admin/v1/groups/42` 返回原配置、`decision`、`items`、`pickup_points`；**C16** `GET /api/v1/groups/42` 另以实时可选点和可订余量展示 `can_join`，不构成下单保证。截止后仍能查看状态和自提说明，但 `can_join:false`。**C21** `GET /api/v1/groups/42/share` 固定只返回以下四项；未配置有效封面时 `cover_url` 为空，路径由小程序注册并在登录后保留团 ID，不包含会话或邀请权限。

```json
{"group_id":42,"title":"周末水果团","cover_url":"/media/fruit.jpg","path":"/pages/group/detail?id=42"}
```

**C19** `POST /api/v1/groups/42/close`、**A35** `POST /admin/v1/groups/42/close` 可空体或 `{"version":3}`，返回团基本信息。到期前主动关闭及到期未跑任务时均禁止新交易。

异常示例：撤权或跨团返回 HTTP 403 `{"code":40301,"msg":"无操作权限","data":null,"trace_id":"example"}`；版本过期、已预占或已成交仍改条款返回 HTTP 409 `{"code":40901,"msg":"状态冲突，请重新确认","data":null,"trace_id":"example"}`。非法参数 40001，未登录由外层返回 40101，不存在或隐藏的公开资源 40401。

本包测试：`go test ./internal/group`。SQLite 单连接验证业务行为，MySQL 方言仅离线检查 `FOR SHARE` / `FOR UPDATE` 语句生成，不替代真实 MySQL 8 锁竞争和微信双账号真机验收。
