# wxpay · V3 直连商户渠道

对照《代购小程序后端接口开发计划V3》§3.2、§5.2 和《代购小程序后端开发任务书V3》W07–W10。当前工作分支 `main`。范围仅为单商户、单小程序、境内 JSAPI、人民币整数分；不注册路由，不访问数据库，不做业务入账。使用官方 `wechatpay-go v0.2.21` 的商户签名、应答验签、公钥验签和通知解密组件。不依赖 Gin、ORM 或全局配置。

## 装配与配置

启动时显式调用 `wxpay.NewFromEnv() (*Client, error)` 一次，将同一实例按需注入 `wxpay.Payments`、`wxpay.Refunds`、`wxpay.TradeBills`。构造不联网，不自动拉取证书。所有渠道方法首参为 `context.Context`，复用调用方的取消信号，每个 HTTP 请求另有 30 秒上限，不跟随重定向，不自动重试。

- `WXPAY_ENABLED`：缺省、空或 `false` 返回关闭实例和 nil，不读取其余变量；`Enabled()` 为 false，调用返回 `ErrDisabled`。仅 `true` 启用，拼写错误或启用后配置不全返回 `ErrConfig`。关闭渠道不应影响其它模块；业务停单应单独禁止预支付，保留旧单查退与回调。
- `WXPAY_APP_ID`（`wx` 加 16 位字母数字）、`WXPAY_MCH_ID`（数字）、`WXPAY_MCH_SERIAL_NO`（商户 API 证书序列号，十六进制）、`WXPAY_MCH_PRIVATE_KEY_PATH`（RSA 2048 PKCS#8 PEM 私钥文件）。
- `WXPAY_PUBLIC_KEY_ID`（`PUB_KEY_ID_` 加数字）、`WXPAY_PUBLIC_KEY_PATH`（微信支付 RSA 2048 PKIX PEM 公钥文件）、`WXPAY_API_V3_KEY`（原始 32 字节 APIv3 密钥）。仅公钥模式，轮换需重新装配；商户私钥与平台公钥不可混用。
- `WXPAY_NOTIFY_URL`、`WXPAY_REFUND_NOTIFY_URL`：HTTPS 完整地址，路径分别固定为 `/pay/wechat/notify`、`/pay/wechat/refund-notify`，不得带查询串、用户信息或片段。使用独立密钥挂载和环境注入；不提交、打印配置，不记录签名、回调原文、OpenID、下载 URL、账单或渠道错误正文。

## W07–W08：C34、CB01、查单与关单

- `Order{OutTradeNo, OpenID, Total}` 取自本地已持久化的支付尝试。`OutTradeNo` 为 6–32 位字母数字或 `_*-@`，`OpenID` 是该应用下的付款人，`Total int64` 是服务端锁定全款（1 至 2147483647 分）。先确认未截单、未关闭并持久化支付尝试，再释放数据库锁调用渠道。
- `Prepay(ctx, PrepayRequest{Order, Description, ExpiresAt}) (JSAPIParams, error)`：描述 1–127 字节，截止时间 `time.Time` 取有效支付期限。返回 `appId/timeStamp/nonceStr/package/signType/paySign`，`package` 为 `prepay_id=...`，签名为 RSA。客户端拉起结果绝不入账。
- `QueryOrder(ctx, Order)` 与 `PaymentNotify(ctx, *http.Request, OrderLookup)` 均返回 `(Payment, error)`。`OrderLookup(ctx, outTradeNo) (Order, error)` 必须查本地原单。返回原 `Order`、`MchID/AppID/Currency/TransactionID/State/SuccessTime/NotifyID`；`NotifyID` 仅回调有值。核对商户、应用、商户单号、CNY、全款；已付须为 JSAPI，付款人、微信交易号和成功时间有效。未付查询缺少可核对总额或币种也拒绝确认。
- `SUCCESS` 才进入幂等入账；`REFUND` 转退款核实；`NOTPAY/USERPAYING` 仍未确认收款；`CLOSED/REVOKED/PAYERROR` 由业务判断关闭与释放条件。`CloseOrder(ctx, outTradeNo) error` 只接受验签通过的空 204。关单结果不明保留在途，查原单；关单后晚到成功保留凭据并幂等原路退，不恢复订单。

## W09：A120、CB02 与原路退款

- `RefundRequest{Payment, OutRefundNo, Amount, RefundID}`：`Payment` 来自已验真的原支付（含原商户、应用、CNY、订单、交易号、成功时间及 `SUCCESS/REFUND` 状态），`OutRefundNo` 为本地唯一退款号（1–64 位字母数字或 `_-|*@`），`Amount int64` 为本次审批通过的退款金额（分），`0 < Amount <= Payment.Total`。调用方负责明细锁定、累计占用、防超退和审核。
- `Refund(ctx, RefundRequest)` 仅首次申请，`RefundID` 留空，按原微信交易号提交，不接受收款账户。`QueryRefund(ctx, RefundRequest)` 按原商户退款号查询；已获得的渠道退款号必须传入比对。不得因超时换号重退。
- `RefundNotify(ctx, *http.Request, RefundLookup)` 依赖 `RefundLookup(ctx, outRefundNo) (RefundRequest, error)` 返回本地退款及关联原支付，不可从回调拼装。直连退款通知必校验 `mchid`；协议通常不带 `appid` 和币种，因此同时绑定原支付商户、应用、CNY、原商户单号、微信交易号、本地退款号、原总额及本次退款额。响应中有对应字段时也必须一致；申请和查询响应要求 `currency=CNY` 且 `channel=ORIGINAL`。通知可能不带 `channel`。
- 三者均返回 `(Refund, error)`：内嵌 `RefundRequest` 并填入 `RefundID`，另有 `Status/SuccessTime/Channel/NotifyID`。`SUCCESS` 按渠道成功时间入账，`PROCESSING` 保留占用并查原退款号，`ABNORMAL` 转核实，`CLOSED` 交由业务确认终态。此阶段不支持渠道优惠拆分，成功报文如含实付、实退金额则必须与锁定金额一致，否则转人工核实。

## 回调与失败分支

CB01、CB02 由调用方独立挂载 POST，不要求用户 JWT。传未经解析的原始 `*http.Request`，该方法消费请求体（上限 1 MiB）。SDK 验证微信支付公钥 ID、RSA-SHA256 签名、时间偏差小于 300 秒，AES-256-GCM 解密后再查本地；仅接受匹配的 `TRANSACTION.SUCCESS` 或 `REFUND.SUCCESS/CLOSED/ABNORMAL`。时间窗不替代持久化去重。

查询和回调复用同一入账事务，按 `out_trade_no/transaction_id`、`refund_no/channel_refund_id` 唯一约束与状态条件更新，库存与本地事件同事务。首次处理提交或已确认幂等重放后才回 HTTP 200/204；其它情况按微信协议返回非 2xx，不能先应答成功。查库错误原样返回，调用方负责脱敏。

`ErrInput` 表示本地请求不合规；`ErrNotify` 表示通知未验真；`ErrMismatch` 表示交易或事件不匹配；`ErrChannel` 包括非预期 HTTP 状态、未验真或无法解释的应答。任何错误（包括超时/取消）都不构成收款、退款或关单证明。出站结果不明必须按原号查单，不直接释放库存或退款占用。

## W10：次日交易账单

`DownloadTradeBill(ctx, "YYYY-MM-DD") (TradeBill, error)` 按北京时间业务日申请 `ALL` 未压缩交易账单。先验签申请响应，仅接受官方 HTTPS 下载地址和固定路径；签名下载原文件，按验签清单指定的 SHA1 或 SHA256 核对全部字节，最大 32 MiB。地址、摘要或下载内容异常返回 `ErrBill`，不交付部分内容。返回 `Date/HashType/HashValue/Data`，`Data []byte` 是未经改写的原始文件。

调用方保留日期、摘要版本与导入幂等记录，解析并按商户单号、渠道号、退款号核对金额、状态与成功日；跨日退款、双向漏单和差异复核属对账模块。离线验证：`go test ./pkg/wxpay`。测试仅使用临时生成密钥、内存传输和签名密文，不代替商户关联、回调域名、获准小额收退款及次日账单的真实验收。
