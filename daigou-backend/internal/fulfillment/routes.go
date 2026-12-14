package fulfillment

import "github.com/fulldog/ktt/daigou-backend/internal/endpoint"

func Routes() []endpoint.Route {
	return []endpoint.Route{
		{Code: "C35", Method: "GET", Path: "/orders/:id/pickup-code", Name: "获取有效提货码", Handler: userPickupCode},
		{Code: "C40", Method: "GET", Path: "/verifications", Name: "本人待核销及已核销订单", Handler: userVerifications},
		{Code: "C41", Method: "GET", Path: "/verifications/:id", Name: "核销详情", Handler: userVerificationDetail},
		{Code: "C60", Method: "GET", Path: "/leader/groups/:id/purchase-plans", Name: "本团采购清单", Handler: leaderPurchasePlans},
		{Code: "C61", Method: "POST", Path: "/leader/purchase-plans/:id/shortages", Name: "团长报告缺货", Handler: leaderReportShortage},
		{Code: "C62", Method: "POST", Path: "/leader/purchase-plans/:id/confirm", Name: "团长签认采购量", Handler: leaderConfirmPlan},
		{Code: "A59", Method: "GET", Path: "/verifications", Name: "查询核销记录", Handler: adminVerifications},
		{Code: "A60", Method: "POST", Path: "/verifications/scan", Name: "扫码确认交货", Handler: adminScanVerify},
		{Code: "A61", Method: "POST", Path: "/verifications/direct", Name: "主管直接核销", Handler: adminDirectVerify},
		{Code: "A62", Method: "POST", Path: "/verifications/:id/exceptions", Name: "追加核销异常说明", Handler: adminAppendVerificationException},
		{Code: "A63", Method: "GET", Path: "/arrivals", Name: "查询到货批次", Handler: adminArrivals},
		{Code: "A64", Method: "POST", Path: "/arrivals", Name: "登记实收并分配", Handler: adminCreateArrival},
		{Code: "A65", Method: "GET", Path: "/arrivals/:id", Name: "到货批次详情", Handler: adminArrivalDetail},
		{Code: "A66", Method: "GET", Path: "/groups/:id/fulfillment", Name: "团履约核对汇总", Handler: adminGroupFulfillment},
		{Code: "A115", Method: "GET", Path: "/purchase-plans", Name: "查询采购清单", Handler: adminPurchasePlans},
		{Code: "A116", Method: "GET", Path: "/purchase-plans/:id", Name: "采购清单详情", Handler: adminPurchasePlanDetail},
		{Code: "A117", Method: "POST", Path: "/purchase-plans/:id/adjustments", Name: "采购缺货调整", Handler: adminCreateAdjustment},
		{Code: "A118", Method: "GET", Path: "/inventory-exceptions", Name: "库存异常列表", Handler: adminInventoryExceptions},
		{Code: "A119", Method: "POST", Path: "/inventory-exceptions/:id/resolve", Name: "处置库存异常", Handler: adminResolveException},
		{Code: "A126", Method: "POST", Path: "/verifications/preview", Name: "核销资格预览", Handler: adminPreviewVerification},
	}
}
