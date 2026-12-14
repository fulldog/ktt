# W15 / W20 系统参数与客服

`Models() []any` 只返回 `FAQ`、`Feedback`（`t_faq`、`t_feedback`），同时需要 `foundation` 的 `t_system_config` 和 `t_audit_log`。`Routes() []endpoint.Route` 返回 14 条相对路由。调用方统一挂载、登录、校验后台 RBAC 并注入 `uint64` 身份。A 接口前缀 `/admin/v1`，使用 AdminBearer 和 `admin_id`；C 接口前缀 `/api/v1`，仅 C56–58 为匿名 GET，C59 使用 UserBearer 和 `user_id`。

成功响应为 `{"code":0,"msg":"ok","data":...,"trace_id":"..."}`。写请求只接受指定 JSON 字段，业务写入和审计在同一事务中提交。非法参数 40001，未登录 40101，权限不足 40301，不存在或公开资源不可见 40401，版本或状态冲突 40901。列表使用 `page`、`page_size`（默认 1、20，最多 100 条），返回 `{list,total,page,page_size}`。对外时间为 RFC3339 北京时间。

## 规则版本和停单

`Current(db *gorm.DB) (Rules, error)` 使用调用方提供的数据库或订单事务，不另开事务、不缓存、不写默认行。MySQL 8 使用共享锁做当前读。只有未发布过规则时才返回固定初始快照；数据库故障或无效快照必须中止交易，不能回退为允许下单。

- `Version uint64` 从 0 开始。报价带上版本，提交时在同一事务重新读取、比较，变更后要求重新确认。订单需保存规则版本、渠道引用、期限及相关业务快照；不得用当前规则重算历史单。
- `OrdersEnabled bool`（`orders_enabled`）默认 true，控制新试算、建单；`PaymentsEnabled bool`（`payments_enabled`）默认 true，仅表示允许发起新预支付，渠道可用性仍由服务端检查。两项独立。查单、已收款回调、核销和受控退款不受这两个开关拦截。
- `MarketingEnabled bool`（`marketing_enabled`）默认 false；`PaymentMinutes int`（`payment_minutes`）默认 15，可设 1–1440，支付期限仍受团截止时间限制。
- `payment_channel_ref` 仅允许 `server_default`（默认）、`server_backup` 两个逻辑引用，部署端负责解析和拒绝未配置的渠道。无商户号、密钥、证书或自由参数入口，不发起微信请求。
- `cutoff_reminder_minutes` 默认 30，范围 0–1440，0 表示不提醒；`pickup_window_minutes` 默认 1440，范围 1–10080。作为新团的建议默认值，不修改已有团的截单和自提时间。

A88 `GET /system-configs` 返回上述字段及 `impact`（按参数说明影响的业务操作，不统计订单数量），发布后还含 `approver_id`、`effective_at`。`?version=1` 可追溯指定快照，`?version=0` 固定返回初始值。

A89 `PUT /system-configs/{key}` 使用 A88 返回的当前 `version` 和单个 `value`。如 `PUT /system-configs/orders_enabled` 提交 `{"version":0,"value":false}`，成功后返回版本 1 的完整规则；恢复使用 `{"version":1,"value":true}`。开关只能传 JSON 布尔值。每次发布立即生效，以 `config_key=rules` 追加完整快照，同一旧版本并发发布只有一个成功，冲突后应重读确认。审计记录包含参数名、前后版本及操作人。

## 客服、FAQ 与反馈

- A113 `GET /customer-service` 查询客服当前版本，可传 `?version=1` 查历史。A114 `PUT /customer-service` 全量发布，如 `{"version":0,"enabled":true,"service_entry":"4001234567"}`。客服独立使用 `config_key=customer_service`，初始版本 0、未启用，不改变订单规则版本。联系方式为 6–15 位电话（可带前导 `+`）或 `wechat:` 加 6–20 位字母开头的客服号（字母、数字、下划线、短横线），关闭时可留空。C56 `GET /customer-service` 只返回当前 `enabled,service_entry`，关闭时入口为空。
- A107 `GET /faqs` 含草稿；C57 `GET /faqs`、C58 `GET /faqs/{id}` 只返回已发布未删除项。列表可按 `category` 筛选，按 `sort,id` 升序。A108 `POST /faqs` 示例 `{"category":"提货","question":"在哪自提？","answer":"在订单详情查看点位","sort":1,"published":true}`，分类、问题、答案上限分别为 64、256、8000 字符。默认不发布，创建版本为 1。A109 `PUT /faqs/{id}` 全量提交同样字段并带当前 `version`；A110 `DELETE /faqs/{id}?version=2` 按版本软删除。
- C59 `POST /feedbacks` 仅接收 `{"content":"请协助查询"}`，身份取自已验证的用户会话，返回 `{"id":1,"status":"pending"}`。A111 `GET /feedbacks` 支持 `status=pending|handled`，返回内容、用户 ID、处理人、处理时间与结果。A112 `PATCH /feedbacks/{id}` 提交 `{"result":"已回电"}`，只允许一次 `pending → handled`；重复处理返回 40901，不覆盖记录。内容与结果为 1–2000 字符，审计不复制正文。

`go test ./internal/settings` 在单连接 SQLite 上覆盖 14 条路由、同版本并发请求、公开范围、历史快照与审计回滚。主路由注册、迁移接入、交易与团模块实际使用开关、MySQL 8 隔离库锁竞争及真实渠道验收由集成方另行验证。
