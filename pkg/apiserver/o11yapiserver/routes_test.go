package o11yapiserver

import (
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"hanzo.ai/o11y/pkg/alertmanager"
	"hanzo.ai/o11y/pkg/authz"
	"hanzo.ai/o11y/pkg/factory"
	"hanzo.ai/o11y/pkg/flagger"
	"hanzo.ai/o11y/pkg/gateway"
	"hanzo.ai/o11y/pkg/global"
	"hanzo.ai/o11y/pkg/http/middleware"
	"hanzo.ai/o11y/pkg/http/routing"
	"hanzo.ai/o11y/pkg/modules/cloudintegration"
	"hanzo.ai/o11y/pkg/modules/dashboard"
	"hanzo.ai/o11y/pkg/modules/errortracking"
	"hanzo.ai/o11y/pkg/modules/fields"
	"hanzo.ai/o11y/pkg/modules/inframonitoring"
	"hanzo.ai/o11y/pkg/modules/llmobs"
	"hanzo.ai/o11y/pkg/modules/llmpricingrule"
	"hanzo.ai/o11y/pkg/modules/metricreductionrule"
	"hanzo.ai/o11y/pkg/modules/metricsexplorer"
	"hanzo.ai/o11y/pkg/modules/organization"
	"hanzo.ai/o11y/pkg/modules/preference"
	"hanzo.ai/o11y/pkg/modules/promote"
	"hanzo.ai/o11y/pkg/modules/rawdataexport"
	"hanzo.ai/o11y/pkg/modules/rulestatehistory"
	"hanzo.ai/o11y/pkg/modules/sentry"
	"hanzo.ai/o11y/pkg/modules/serviceaccount"
	"hanzo.ai/o11y/pkg/modules/spanmapper"
	"hanzo.ai/o11y/pkg/modules/tracedetail"
	"hanzo.ai/o11y/pkg/modules/user"
	"hanzo.ai/o11y/pkg/querier"
	"hanzo.ai/o11y/pkg/ruler"
	"hanzo.ai/o11y/pkg/statsreporter"
	"hanzo.ai/o11y/pkg/zeus"
	"zap-proto.io/zip"
)

// THE API SERVER'S CENSUS.
//
// This package registers the larger half of the service's HTTP surface, and it
// registers it by calling 30 functions from one place. An uncalled func is legal
// Go, so a slice that stops being called compiles, passes every test it has, and
// serves nothing — which is exactly what this repo already shipped once, with 83
// typed ops present in the source and reaching no router at all. Only arithmetic
// catches that, so the arithmetic lives here.
//
// If this number moves, a route was added or removed and someone has to say
// which. It is not a target to satisfy by editing the constant.
//
// It was 233. Thirty-six routes left when the duplicate identity system did:
// twenty-four user routes (invites, passwords, reset tokens, member listing and
// editing, roles-on-users), seven session routes including the three /complete/*
// sign-in callbacks, and five SSO auth-domain routes. addSessionRoutes and
// addAuthDomainRoutes are not merely uncalled — the files are deleted, which is
// the only shape of removal this census can tell apart from the defect it
// exists to catch. Five more left with Sentry-wire ingest (four) and DSN-key
// rotation (one): errors enter through /v1/event only.
const wantAPIServerRoutes = 192

// every handler field satisfied by an embedded nil interface: the route table is
// a fact about REGISTRATION, and registration only takes method values off these
// — it never calls one. Standing up 33 real modules to count routes would test
// the modules, not the routes.
func censusProvider() *provider {
	return &provider{
		authzMiddleware:            middleware.NewAuthZ(slog.Default(), nil, nil),
		authzService:               struct{ authz.AuthZ }{},
		orgHandler:                 struct{ organization.Handler }{},
		userHandler:                struct{ user.Handler }{},
		preferenceHandler:          struct{ preference.Handler }{},
		globalHandler:              struct{ global.Handler }{},
		promoteHandler:             struct{ promote.Handler }{},
		flaggerHandler:             struct{ flagger.Handler }{},
		dashboardModule:            struct{ dashboard.Module }{},
		dashboardHandler:           struct{ dashboard.Handler }{},
		metricsExplorerHandler:     struct{ metricsexplorer.Handler }{},
		metricReductionRuleHandler: struct{ metricreductionrule.Handler }{},
		infraMonitoringHandler:     struct{ inframonitoring.Handler }{},
		gatewayHandler:             struct{ gateway.Handler }{},
		fieldsHandler:              struct{ fields.Handler }{},
		authzHandler:               struct{ authz.Handler }{},
		rawDataExportHandler:       struct{ rawdataexport.Handler }{},
		zeusHandler:                struct{ zeus.Handler }{},
		querierHandler:             struct{ querier.Handler }{},
		serviceAccountHandler:      struct{ serviceaccount.Handler }{},
		factoryHandler:             struct{ factory.Handler }{},
		cloudIntegrationHandler:    struct{ cloudintegration.Handler }{},
		ruleStateHistoryHandler:    struct{ rulestatehistory.Handler }{},
		spanMapperHandler:          struct{ spanmapper.Handler }{},
		alertmanagerHandler:        struct{ alertmanager.Handler }{},
		traceDetailHandler:         struct{ tracedetail.Handler }{},
		rulerHandler:               struct{ ruler.Handler }{},
		llmPricingRuleHandler:      struct{ llmpricingrule.Handler }{},
		llmObsHandler:              struct{ llmobs.Handler }{},
		errorTrackingHandler:       struct{ errortracking.Handler }{},
		sentryHandler:              struct{ sentry.Handler }{},
		statsHandler:               struct{ statsreporter.Handler }{},
	}
}

func TestEveryAPIServerRouteIsRegistered(t *testing.T) {
	app := zip.New(zip.Config{DisableStartupMessage: true})
	router := routing.New(app.Group(""), nil)
	censusProvider().AddToRouter(router)

	table := router.Table().Routes()
	if len(table) != wantAPIServerRoutes {
		t.Fatalf("AddToRouter registered %d routes, want %d", len(table), wantAPIServerRoutes)
	}

	// The table is what registration recorded; the router is what will answer.
	// They must be the same set, or the census is measuring the wrong thing.
	onRouter := 0
	for _, route := range app.Fiber().GetRoutes(true) {
		if route.Method == http.MethodHead || route.Method == http.MethodOptions {
			continue
		}
		onRouter++
	}
	if onRouter != len(table) {
		t.Fatalf("router holds %d routes, the table recorded %d", onRouter, len(table))
	}

	// Every route answers on one of the three public roots — the two faces and
	// the ingest endpoint — and carries no leftover spelling from the tree this
	// replaced.
	for _, route := range table {
		switch {
		case strings.HasPrefix(route.Path, "/v1/o11y"):
		case strings.HasPrefix(route.Path, "/v1/o11y/sentinel"):
		case strings.HasPrefix(route.Path, "/v1/event"):
		default:
			t.Errorf("%s %s is on none of the public roots", route.Method, route.Path)
		}
	}
}
