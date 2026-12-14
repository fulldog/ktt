# 代购小程序后端

对应 [V3 逐周任务书](../代购小程序后端开发任务书V3.md)。Go 1.23，根目录 `main.go` 同时启动 HTTP API 和定时任务，共用数据库连接池。`cmd/setup` 独立负责迁移和初始化。业务接口已覆盖开团、下单、支付查补、退款对账、采购到货、核销、营销、通知、意向和看板；微信支付与模板消息默认关闭，未配置时不会假装成功。本地验收使用 SQLite，不代替 MySQL、真实微信和现场试点。

定时任务每 5 秒处理演示事件，每分钟处理截单查单、退款补偿、采购快照、券过期和通知发送。

**从 W01–W03 升级**：停止服务，备份并确认数据库配置，先执行一次 `go run ./cmd/setup`，然后 `go run .`。已有管理员无需重新初始化。普通启动只检查表，不执行迁移。SQLite 联调可改用 `go run ./cmd/setup -test-catalog` 同时准备测试分类。

**升级后重绑点位**：W03 及以前的点位是模拟编号。迁移保留原值但不会建立有效归属。管理员先通过 A85 创建自提点，再用 A12 给核销员指定启用中的点位，即使新旧编号相同也要重新绑定。已有自定义角色不会自动获得 W04 权限。

## 本机联调（PowerShell）

在新终端进入 `C:\webapp\happy-work\ktt\daigou-backend`，确认无其他 `KTT_*` 环境配置。下例使用**显式选择的本地 SQLite 模式**，仅允许回环地址，不启用 Redis，不代表 MySQL 验收。

```powershell
go mod download
$env:KTT_LOCAL_DB = 'w01.db'
$env:KTT_ADMIN_USER = 'operator'
$env:KTT_ADMIN_PASSWORD = [System.Net.NetworkCredential]::new('', (Read-Host '设置本机管理员密码' -AsSecureString)).Password
go run ./cmd/setup -bootstrap -demo
Remove-Item Env:KTT_ADMIN_PASSWORD
$bytes = New-Object byte[] 32
[Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($bytes)
$env:KTT_JWT_SECRET = [Convert]::ToBase64String($bytes)
go run .
```

首次初始化使用非空密码（bcrypt 最长 72 字节）。没有默认账号或密码。`-bootstrap` 在已有账号时不覆盖密码；`-demo` 按固定事件键入队一次，仅供本机验证。数据库是相对当前工作目录的文件，测试完成后自行保管或清理。

日常只需 `go run .`，内置调度器每 5 秒扫描一次。按 Ctrl+C 后停止接收请求和调度新任务，最多等待 10 秒处理在途工作。若只需 HTTP，在启动前设置 `$env:KTT_CRON_ENABLED = 'false'`（或 YAML `cron_enabled: false`）。多实例部署时可只在一个实例开启调度。调试时可用 `go run . -once` 仅尝试处理一条到期事件后退出，不启动 HTTP。

浏览 [Swagger UI](http://127.0.0.1:8080/swagger/index.html)，或直接取 `/swagger/doc.json`。`GET /healthz` 检查进程，`GET /readyz` 检查数据库及已配置的缓存，`GET /metrics` 输出 Prometheus 指标。默认只监听 `127.0.0.1:8080`，不要把调试文档和指标直接发布至公网。

### 会话联调

1. `POST /admin/v1/auth/login`，JSON 字段 `username`、`password`，取得 `data.access_token` 和 `data.refresh_token`。
2. `GET /admin/v1/auth/me`，请求头 `Authorization: Bearer <access_token>`，返回角色、`permissions` 权限编号和有效点位 ID；`pickup_point_id=0` 表示未分配或点位已停用。Swagger 的 Authorize 输入框也需带 `Bearer ` 前缀。
3. `POST /admin/v1/auth/refresh`，JSON 字段 `refresh_token`，成功后两枚旧令牌都失效。
4. `POST /admin/v1/auth/logout`，带当前访问令牌，注销后本次会话不可续期。

两端均为每账号单活会话：再次登录替换旧会话。访问令牌 2 小时、刷新令牌 30 天。成功 `code=0`；参数、认证、无权限、资源不存在、冲突分别为 `40001`、`40101`、`40301`、`40401`、`40901`。返回 `trace_id` 与 `X-Request-ID` 一致，登录、刷新、退出与审计记录同事务提交。不要在问题单中附带密码、签名密钥或令牌。

### 后台权限和本地测试账号

仅在本机 SQLite 库中，先完成管理员初始化。如需三个测试账号，停止服务，在同一终端执行：

```powershell
$env:KTT_TEST_ACCOUNT_PASSWORD = [System.Net.NetworkCredential]::new('', (Read-Host '设置独立的本地测试密码' -AsSecureString)).Password
go run ./cmd/setup -test-accounts
Remove-Item Env:KTT_TEST_ACCOUNT_PASSWORD
go run .
```

- 三个账号共用指定的本地测试密码，重复执行不会覆盖现有账号。`-test-accounts` 同时准备联调东站与西站。新建的 `test_operations`（运营）可操作 A13–A30、A39–A50、A67–A69、A76–A87；新建的 `test_verifier`（核销员）绑定东站，预留 A59、A60、A126；`test_finance`（财务）预留 A55、A58。预留权限只用于验证分权，相应业务接口尚未交付。旧角色需使用 A08 显式授权或用管理员联调。
- 在 `/admin/v1` 下，管理员用 `GET /permissions` 查看目录，`POST /roles` 示例：`{"code":"support","name":"客服","permissions":["A67","A68"]}`。`PUT /roles/{id}` 全量替换名称和权限，`permissions: []` 撤销所有授权，下一次请求即生效。`admin_only` 操作仅供内置管理员使用。引用中的角色（包括停用账号引用）不能删除。
- `POST /admins` 提交 `username`、`password`、`role_id`、`pickup_point_id`，默认启用；`PUT /admins/{id}` 提交 `role_id`、`pickup_point_id`、`enabled`，有改动时旧会话失效。不能修改自身或分配内置管理员角色。新绑定必须使用真实且启用中的点位。列表分页参数 `page`、`page_size` 默认 1、20，每页最多 100 条。

### 小程序与团长联调

仅通过服务端环境变量注入 `KTT_WECHAT_APP_ID` 和 `KTT_WECHAT_APP_SECRET`。只配置一项时主服务拒绝启动；都未配置时仍可运行后台，微信登录和手机号兑换返回 `50301`，不会生成模拟身份。微信接口的令牌仅在单进程缓存，多实例上线前需统一管理。

1. `POST /api/v1/auth/wechat-login` 提交 `{"code":"<wx.login 临时码>"}`。`POST /api/v1/auth/refresh` 提交 `refresh_token` 轮换令牌。小程序和后台令牌不能混用。
2. 使用小程序访问令牌 `GET /api/v1/user/profile`；`PUT` 同路径仅允许 `nickname`、`avatar_url`。`POST /api/v1/user/phone` 提交 `{"code":"<getPhoneNumber 动态码>"}`，不能直接提交手机号。资料示例：`{"id":1,"nickname":"小李","avatar_url":"","phone":"138****5678","is_leader":false}`。
3. 运营用后台令牌 `GET /admin/v1/users` 和 `GET /admin/v1/users/{id}` 查询，`PUT /admin/v1/users/{id}` 提交 `{"is_leader":true}` 或 `{"is_leader":false}`。小程序原会话再查资料可见最新标记。此处不授予具体商品与点位；授权范围 W05、标签和黑名单 W19 补齐。
4. 离线复验：`go test -count=1 ./internal/admin ./internal/member ./pkg/wechat ./internal/router`。微信请求仅在测试中模拟；真机需分别验证重复登录、失效凭证、手机号授权、团长授撤并保留脱敏回执。过期授权码返回 `40001`，无权操作返回 `40301`。

### W03 商品、规格和媒体联调

在本地 SQLite 模式执行 `go run ./cmd/setup -test-catalog`，读取输出 `catalog` 中的 `category_id`、`zone_id` 和 `tag_id`。重复执行返回已有记录，不重置专区状态。下列后台路径均带 `/admin/v1` 前缀，示例编号需换成实际返回值。

1. `POST /products`：`{"name":"茶叶","category_id":1,"zone_id":1,"tag_ids":[1],"content":"避光保存"}`。新建商品默认下架。`PUT /products/{id}` 全量替换基础资料和标签，`GET /products?published=false` 查草稿及下架商品。
2. `POST /products/{id}/spec-groups`：`{"name":"净重"}`。用返回的组 ID 分别 `POST /spec-groups/{id}/values` 提交 `{"value":"50g"}` 和 `{"value":"100g"}`。所有维度非空时自动生成组合，每件商品最多 4 组、每组 32 值、合计 256 个当前 SKU。单规格也需建一组一值。
3. `GET /products/{id}/skus` 取得 SKU ID、`version` 和 `spec_key`（如 `|1:2|3:4|` 表示组 1 值 2、组 3 值 4）。逐条 `PUT /skus/{id}`，示例 `{"version":1,"price_cents":1000,"available":8}`。单价为正整数分，可订量为非负绝对值，可只改其中一项。旧版本返回 `40901`，需重新读取并确认。调整、流水与审计同时提交。
4. `POST /uploads` 用 `multipart/form-data` 的 `file` 上传单个 JPEG/PNG（≤5 MiB、2400 万像素）或 MP4（≤50 MiB）。`PUT /products/{id}/media` 提交 `{"items":[{"file_id":1,"usage":"cover"},{"file_id":2,"usage":"detail"}]}`，按数组顺序替换。最多 100 个不同文件，封面至多一张且必须是图片。`{"items":[]}` 清空。`DELETE /uploads/{id}` 仅允许删除已解除全部引用的文件。
5. `PATCH /products/{id}/status` 提交 `{"published":true}`；要求专区启用，至少有一个当前 SKU，且均已定价。`GET /products/{id}` 后台预览；小程序公开 `GET /api/v1/products/{id}`，返回正文、`spec_groups`、`skus`、`media`，下架、停用专区或删除后返回 `40401`。
6. 修改规格结构前先下架；新增维度不得遗留可订或冻结数量。被当前或历史 SKU 引用的规格值不可删。`DELETE /products/{id}` 软删除并保留原关联、SKU 和流水；若要回收媒体，请先解除引用。订单创建与历史快照将在订单阶段验证。

媒体默认落在 `uploads/`，可用 `KTT_MEDIA_DIR` 指定持久目录。`KTT_MEDIA_BASE_URL` 默认 `/media`，真机请配可访问的 HTTPS 前缀，如 `https://cdn.example.com/media`，将 CDN 回源指向服务端 `/media/{key}`，支持 GET、HEAD 和字节范围。多实例需要共享目录。MP4 类型检查和分段读取测试不等同于真机解码，仍需用真实视频验证。

本地复验：`go test -count=1 ./internal/router -run TestProductLifecycle`，`go test -count=1 ./internal/variant ./internal/media ./pkg/storage`。Windows 竞态检查可用 `go test -race -ldflags=-linkmode=external ./internal/variant ./internal/media ./internal/router ./pkg/storage`。

### W04 目录、首页及自提点联调

下列后台路径使用 `/admin/v1` 前缀和管理员或已授权运营令牌，公开查询使用 `/api/v1` 前缀。列表返回 `{list,total,page,page_size}`，排序字段 `sort` 越小越靠前，同排序按 ID 升序。

1. **商品目录**：后台 `/categories` 支持 `name,sort`，`/tags` 支持 `name`，`/zones` 提交 `{"name":"春茶","sort":1,"enabled":true,"image_file_id":1}`。图片引用 A28 返回的图片 ID，省略或置 0 解除引用。各资源用 GET/POST 查列表及新增，PUT/DELETE `/{id}` 全量修改及删除。商品仍在引用时不允许移除，包括软删商品的历史引用。
2. **商品筛选**：公开 `GET /products?zone_id=1&category_id=1&tag_id=1&page=1&page_size=20` 可按需组合条件，返回封面、起价（分）和当前 SKU 可订总量。停用专区后，入口、商品、指向这些目标的轮播都不再公开。关键词检索在 W19 接入。
3. **公告及代购说明**：后台 `POST /notices` 示例 `{"kind":"guide","title":"提货须知","content":"按通知时间到店","sort":1,"published":true}`，`kind` 为 `notice` 或 `guide`。公开 `GET /home/notices?kind=guide`、`GET /home/notices/{id}` 仅返回已发布内容。
4. **轮播**：后台 `POST /banners` 示例 `{"file_id":1,"target_type":"notice","target_id":1,"sort":1,"published":true}`。支持 `zone`、`product`、`notice` 和 `none`（ID 为 0）。`starts_at`、`ends_at` 可选，传带时区的 RFC3339 时间，包含开始、不含结束。`GET /home/banners` 在分页前排除尚未生效、已过期及目标不可见的轮播。后台 `PUT` 可改为未发布，`DELETE` 撤下并解除图片引用；商品、专区、其他轮播仍在使用的图片不能删除。
5. **自提点**：后台 `POST /pickup-points` 或 `PUT /pickup-points/{id}` 提交 `{"name":"东站","address":"示例路 1 号","phone":"010-00000001","business_hours":"09:00–18:00","enabled":true}`。公开 `GET /pickup-points` 和 `GET /pickup-points/{id}` 仅返回启用点位。停用后 A03 的有效点位立即变为 0，A10 仍保留已确认的绑定以便改绑。仍有账号引用时不可删除。W05 接入团范围前，C38 仅支持普通列表，传 `group_id` 返回 `40001`，不回退到全量点位。

复验：`go test -count=1 ./internal/directory ./internal/home ./internal/admin ./internal/router ./internal/store`。跨端测试覆盖商品卡片、共享图片、公告跳转、停用点位及核销员改绑。

## MySQL 8 与 Redis 7 隔离验证

仅用于 Docker Compose v2 测试环境。使用独立项目 `ktt-w01-test`、本机端口 13306 和 16379，数据为临时存储。不要让其他应用或后台任务同时使用测试栈。以下命令在新 PowerShell 中执行，测试只访问固定地址和 `ktt_test` 数据库，不读取业务 DSN。

```powershell
$env:KTT_TEST_PASSWORD = [guid]::NewGuid().ToString('N')
$env:KTT_REDIS_PASSWORD = [guid]::NewGuid().ToString('N')
docker compose -f compose.test.yaml up -d --wait
$env:KTT_INTEGRATION = '1'
go test -count=1 -v ./internal/store -run '^TestMySQLRedis$'
Remove-Item Env:KTT_INTEGRATION
docker compose -f compose.test.yaml down
```

测试包含 Redis 写读、事务回滚、并发同键提交、重复迁移保留结果、并发消费者认领。若要继续在该栈运行服务，先不要 `down`，在同一终端设置 `$env:KTT_MYSQL_DSN = "ktt_test:$($env:KTT_TEST_PASSWORD)@tcp(127.0.0.1:13306)/ktt_test"`、`$env:KTT_REDIS_ADDR = '127.0.0.1:16379'`，再按上文初始化管理员并启动，省略 `KTT_LOCAL_DB` 与 `-demo`。测试栈停止后数据会丢失。

## 配置与检查

- 默认使用 MySQL + Redis，不能与本地模式混用。指定 `KTT_CONFIG` 才读取 YAML，可参考 `config/config.example.yaml`。环境变量优先，`KTT_HTTP_ADDR` 配置监听地址，`KTT_REDIS_DB` 默认 0。API 必须通过环境注入至少 32 字节的 `KTT_JWT_SECRET`；不同 API 实例应使用同一受管密钥，本机示例每次重设密钥会使旧令牌失效。
- 服务不会在启动时迁移。先备份并在隔离库验证，单实例运行 `go run ./cmd/setup`；如需空库初始化才加 `-bootstrap`。当前共 23 张表，W04 新增 `t_home_banner`、`t_notice`、`t_pickup_point`，并扩展 `t_admin`、`t_zone`、`t_upload_file`。迁移会补齐管理员权限，不覆盖自定义角色授权。
- 示例任务由数据库条件更新认领，租约 1 分钟，失败 1 分钟后重试，连续失败 5 次转 `manual`。消费者事务以事件键去重，仅保证本地数据库效果，不能替代外部系统的去重机制。
- 验证：`go test -shuffle=on -count=1 -cover ./...`、`go vet ./...`。默认跳过真实 MySQL 和 Redis，需单独完成上面的隔离验证。
- Windows 构建：`go build -o ./bin/ktt.exe .`、`go build -o ./bin/setup.exe ./cmd/setup`。升级时停止旧 API 和 cron 进程，日常只运行 `ktt.exe`。
- 从模块根目录再生成文档：`go run github.com/swaggo/swag/cmd/swag@v1.16.4 init -d . -g main.go -o docs --outputTypes go,json`。
