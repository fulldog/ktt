// Package business assembles the additional V3 operations for setup and HTTP.
package business

import (
	"net/http"
	"slices"

	"github.com/fulldog/ktt/daigou-backend/internal/endpoint"
	"github.com/fulldog/ktt/daigou-backend/internal/fulfillment"
	"github.com/fulldog/ktt/daigou-backend/internal/group"
	"github.com/fulldog/ktt/daigou-backend/internal/intent"
	"github.com/fulldog/ktt/daigou-backend/internal/marketing"
	"github.com/fulldog/ktt/daigou-backend/internal/media"
	"github.com/fulldog/ktt/daigou-backend/internal/notify"
	"github.com/fulldog/ktt/daigou-backend/internal/refund"
	"github.com/fulldog/ktt/daigou-backend/internal/report"
	"github.com/fulldog/ktt/daigou-backend/internal/settings"
	"github.com/fulldog/ktt/daigou-backend/internal/trade"
	"github.com/fulldog/ktt/daigou-backend/pkg/wxpay"
)

type Channel interface {
	wxpay.Payments
	wxpay.Refunds
	wxpay.TradeBills
}

func Models() []any {
	return slices.Concat(group.Models(), intent.Models(), marketing.Models(), notify.Models(),
		settings.Models(), trade.Models(), refund.Models(), fulfillment.Models())
}

func Routes(files *media.Service, channel Channel) []endpoint.Route {
	routes := slices.Concat(group.Routes(files), intent.Routes(), marketing.Routes(),
		notify.Routes(), settings.Routes(), trade.Routes(channel), refund.Routes(channel),
		fulfillment.Routes(), report.Routes())
	seen := make(map[string]bool, len(routes))
	for _, r := range routes {
		if len(r.Code) < 3 || (r.Code[0] != 'A' && r.Code[0] != 'C') ||
			r.Handler == nil || r.Name == "" || seen[r.Code] ||
			(r.Public && (r.Code[0] != 'C' || r.Method != http.MethodGet)) {
			panic("invalid V3 route " + r.Code)
		}
		seen[r.Code] = true
	}
	return routes
}
