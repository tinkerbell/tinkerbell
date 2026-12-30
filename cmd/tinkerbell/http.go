package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	dto "github.com/prometheus/client_model/go"
	"github.com/tinkerbell/tinkerbell/cmd/tinkerbell/flag"
	"github.com/tinkerbell/tinkerbell/pkg/constant"
	"github.com/tinkerbell/tinkerbell/pkg/http/handler"
	"github.com/tinkerbell/tinkerbell/pkg/http/middleware"
	httpserver "github.com/tinkerbell/tinkerbell/pkg/http/server"
	"github.com/tinkerbell/tinkerbell/smee"
	"github.com/tinkerbell/tinkerbell/tink/server"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

const (
	routeMetrics           = "/metrics"
	routeHealthcheck       = "/healthcheck"
	routeHealthz           = "/healthz"
	routeLivez             = "/livez"
	routeReadyz            = "/readyz"
	routeSmeeMetrics       = "/smee/metrics"
	routeTinkServerMetrics = "/tink-server/metrics"
	routeControllerMetrics = "/controllers/metrics"
	routeHTTPMetrics       = "/http/metrics"
	routeEC2Metadata       = "/2009-04-04/"
	routeTootles           = "/tootles/"
	routeHackMetadata      = "/metadata"
	routeISO               = smee.ISOURI
	routeISOV6             = smee.ISOURIV6
	routeIPXEBinary        = smee.IPXEBinaryURI
	routeIPXEScript        = smee.IPXEScriptURI
	routeBootstrap         = smee.BootstrapURI
)

// startHTTPServer registers all HTTP/HTTPS routes, applies middleware, and
// starts the consolidated HTTP server. readyChecks are the checks /readyz runs.
// It blocks until ctx is cancelled.
func startHTTPServer(ctx context.Context, globals *flag.GlobalConfig, s *flag.SmeeConfig, h *flag.TootlesConfig, uic *flag.UIConfig, startTime time.Time, readyChecks map[string]healthz.Checker) error {
	httpLog := getLogger(globals.LogLevel).WithName("http")
	routeList := &httpserver.Routes{}
	tlsEnabled := s.Config.TLS.GetCertificate != nil

	// Smee HTTP handlers
	if globals.EnableSmee {
		ll := ternary((s.LogLevel != 0), s.LogLevel, globals.LogLevel)
		smeeLog := getLogger(ll).WithName("smee")

		if bh := s.Config.BinaryHandler(smeeLog); bh != nil {
			routeList.Register(routeIPXEBinary,
				middleware.WithLogLevel(middleware.LogLevelAlways, bh),
				"smee iPXE binary handler",
			)
		}
		if sh := s.Config.ScriptHandler(smeeLog); sh != nil {
			routeList.Register(routeIPXEScript,
				middleware.WithLogLevel(middleware.LogLevelAlways, sh),
				"smee iPXE script handler",
			)
		}
		if err := registerISORoutes(routeList, s, smeeLog, globals.ListenerFamilies, tlsEnabled); err != nil {
			return err
		}
		if ph := s.Config.PXEHTTPHandler(smeeLog); ph != nil {
			routeList.Register(normalizeURLPrefix(s.Config.PXEHTTP.PathPrefix),
				middleware.WithLogLevel(middleware.LogLevelAlways, ph),
				"smee PXE-over-HTTP handler",
			)
		}
		if bsh := s.Config.BootstrapHandler(smeeLog); bsh != nil {
			routeList.Register(routeBootstrap,
				middleware.WithLogLevel(middleware.LogLevelAlways, bsh),
				"smee bootstrap data handler",
				httpserver.WithHTTPSEnabled(tlsEnabled),
			)
		}
	}

	// Tootles HTTP handlers
	if globals.EnableTootles {
		ec2H := middleware.WithLogLevel(middleware.LogLevelAlways, h.Config.EC2MetadataHandler())
		routeList.Register(routeEC2Metadata,
			ec2H,
			"EC2 metadata handler",
			httpserver.WithHTTPSEnabled(tlsEnabled),
			httpserver.WithRewriteHTTPToHTTPS(tlsEnabled),
		)
		if h.Config.InstanceEndpoint {
			routeList.Register(routeTootles,
				ec2H,
				"EC2 instance endpoint handler",
				httpserver.WithHTTPSEnabled(tlsEnabled),
				httpserver.WithRewriteHTTPToHTTPS(tlsEnabled),
			)
		}
		routeList.Register(routeHackMetadata,
			middleware.WithLogLevel(middleware.LogLevelAlways, h.Config.HackMetadataHandler()),
			"Hack metadata handler",
			httpserver.WithHTTPSEnabled(tlsEnabled),
			httpserver.WithRewriteHTTPToHTTPS(tlsEnabled),
		)
	}

	// UI HTTP handler
	if globals.EnableUI {
		ll := ternary((uic.LogLevel != 0), uic.LogLevel, globals.LogLevel)
		uiLog := getLogger(ll).WithName("ui")

		uiHandler, err := uic.Config.Handler(uiLog)
		if err != nil {
			return fmt.Errorf("failed to create ui handler: %w", err)
		}
		if uiHandler != nil {
			uiLog.Info("UI handler enabled", "urlPrefix", uic.Config.URLPrefix)
			routeUI := normalizeURLPrefix(uic.Config.URLPrefix)
			routeList.Register(routeUI,
				middleware.WithLogLevel(middleware.LogLevelDebug, uiHandler),
				"UI handler",
				httpserver.WithHTTPSEnabled(tlsEnabled),
				httpserver.WithRewriteHTTPToHTTPS(tlsEnabled),
			)
		}
	}

	// Per-service and combined metrics endpoints.
	gatherers := prometheus.Gatherers{prometheus.DefaultGatherer}

	if globals.EnableSmee {
		gatherers = append(gatherers, smee.MetricsRegistry())
		routeList.Register(routeSmeeMetrics,
			middleware.WithLogLevel(middleware.LogLevelNever, promhttp.HandlerFor(smee.MetricsRegistry(), promhttp.HandlerOpts{})),
			"Smee metrics handler",
		)
	}
	if globals.EnableTinkServer {
		gatherers = append(gatherers, server.Registry)
		routeList.Register(routeTinkServerMetrics,
			middleware.WithLogLevel(middleware.LogLevelNever, promhttp.HandlerFor(server.Registry, promhttp.HandlerOpts{})),
			"Tink server metrics handler",
		)
	}
	if globals.EnableTinkController || globals.EnableRufio {
		// controller-runtime's registry registers its own GoCollector and
		// ProcessCollector. Those duplicate the collectors already present
		// in prometheus.DefaultGatherer, so strip them for the combined
		// endpoint to avoid "collected before with the same name" errors.
		gatherers = append(gatherers, filteredGatherer{
			gatherer: crmetrics.Registry,
			excluded: []string{"go_", "process_"},
		})
		routeList.Register(routeControllerMetrics,
			middleware.WithLogLevel(middleware.LogLevelNever, promhttp.HandlerFor(crmetrics.Registry, promhttp.HandlerOpts{})),
			"Controller-runtime metrics handler (tink-controller + rufio)",
		)
	}
	gatherers = append(gatherers, middleware.Registry)
	routeList.Register(routeHTTPMetrics,
		middleware.WithLogLevel(middleware.LogLevelNever, promhttp.HandlerFor(middleware.Registry, promhttp.HandlerOpts{})),
		"HTTP middleware metrics handler",
	)

	routeList.Register(routeMetrics,
		middleware.WithLogLevel(middleware.LogLevelNever, promhttp.HandlerFor(gatherers, promhttp.HandlerOpts{})),
		"Combined Prometheus metrics handler",
	)

	routeList.Register(routeHealthcheck, middleware.WithLogLevel(middleware.LogLevelNever, handler.HealthCheck(httpLog, startTime)), "Healthcheck handler")
	registerProbes(routeList, readyChecks)

	redirectToHTTPS := !globals.TLS.DisableHTTPToHTTPSRedirect && tlsEnabled
	httpMux, httpsMux := routeList.Muxes(httpLog, globals.HTTPSPort, redirectToHTTPS)
	// The redirect names a port, so IPv6 needs its own mux when the families
	// listen for HTTPS on different ports.
	httpMuxV6, _ := routeList.Muxes(httpLog, globals.HTTPSPortV6, redirectToHTTPS)

	// Only wrap and pass the HTTPS handler when there are HTTPS routes
	// (which implies TLS is configured) — otherwise skip the HTTPS server.
	var httpsArg http.Handler
	if routeList.HasHTTPSRoutes() {
		httpsArg = httpsMux
	}

	httpHandler, httpsHandler, err := addMiddleware(httpLog, globals.TrustedProxies, httpMux, httpsArg, "")
	if err != nil {
		return fmt.Errorf("failed to add middleware: %w", err)
	}
	httpHandlerV6, httpsHandlerV6, err := addMiddleware(httpLog, globals.TrustedProxies, httpMuxV6, httpsArg, "-v6")
	if err != nil {
		return fmt.Errorf("failed to add middleware: %w", err)
	}

	opts := []httpserver.Option{
		func(c *httpserver.Config) {
			c.V4 = httpserver.Listener{Addr: globals.BindAddr, HTTPPort: globals.HTTPPort, HTTPSPort: globals.HTTPSPort, HTTPHandler: httpHandler, HTTPSHandler: httpsHandler, Enabled: globals.ListenerFamilies.HasV4()}
			c.V6 = httpserver.Listener{Addr: globals.BindAddrV6, HTTPPort: globals.HTTPPortV6, HTTPSPort: globals.HTTPSPortV6, HTTPHandler: httpHandlerV6, HTTPSHandler: httpsHandlerV6, Enabled: globals.ListenerFamilies.HasV6()}
			c.GetCertificate = s.Config.TLS.GetCertificate
		},
	}
	srv := httpserver.NewConfig(opts...)

	kvs := []any{
		"addrs", listenAddrs(srv),
		"enabledSchemes", func() []string {
			schemes := []string{"http"}
			if httpsHandler != nil {
				schemes = append(schemes, "https")
			}
			return schemes
		}(),
		"registeredRoutes", routeList,
	}
	httpLog.Info("starting HTTP server", kvs...)
	return srv.Serve(ctx, httpLog, httpHandler, httpsHandler)
}

// registerProbes registers the liveness and readiness endpoints. /readyz runs
// readyChecks. /livez, and /healthz for probes written before it existed, pass
// whenever the server answers. A component that can't start or bind already
// ends the process, and a check on anything outside it, such as the API server,
// would restart pods for outages a restart doesn't fix.
func registerProbes(routeList *httpserver.Routes, readyChecks map[string]healthz.Checker) {
	live := &healthz.Handler{Checks: map[string]healthz.Checker{"ping": healthz.Ping}}
	ready := &healthz.Handler{Checks: readyChecks}
	for _, p := range []struct {
		route   string
		handler http.Handler
		desc    string
	}{
		{routeLivez, live, "Liveness probe handler"},
		{routeHealthz, live, "Liveness probe handler (alias of /livez)"},
		{routeReadyz, ready, "Readiness probe handler"},
	} {
		// healthz.Handler serves every check at "/" and each one at "/<name>".
		h := middleware.WithLogLevel(middleware.LogLevelNever, http.StripPrefix(p.route, p.handler))
		routeList.Register(p.route, h, p.desc)
		routeList.Register(p.route+"/", h, p.desc+", one check per subpath")
	}
}

// registerISORoutes registers the ISO handler of every served family. An ISO is
// patched with endpoints of its own family, so a route for an unserved family
// could only hand out addresses nothing listens on.
func registerISORoutes(routeList *httpserver.Routes, s *flag.SmeeConfig, log logr.Logger, families constant.ListenerFamilies, tlsEnabled bool) error {
	for _, r := range []struct {
		route   string
		serve   bool
		name    string
		handler func(logr.Logger) (http.Handler, error)
	}{
		{routeISO, families.HasV4(), "smee ISO handler", s.Config.ISOHandler},
		{routeISOV6, families.HasV6(), "smee IPv6 ISO handler", s.Config.ISOHandlerV6},
	} {
		if !r.serve {
			continue
		}
		isoH, err := r.handler(log)
		if err != nil {
			return fmt.Errorf("failed to create %s: %w", r.name, err)
		}
		if isoH == nil {
			continue
		}
		routeList.Register(r.route,
			middleware.WithLogLevel(middleware.LogLevelNever, isoH),
			r.name,
			httpserver.WithHTTPSEnabled(tlsEnabled),
		)
	}

	return nil
}

// listenAddrs returns the HTTP listen address of every enabled family.
func listenAddrs(srv *httpserver.Config) []string {
	var addrs []string
	for _, l := range []httpserver.Listener{srv.V4, srv.V6} {
		if l.Enabled && l.Addr.IsValid() {
			addrs = append(addrs, net.JoinHostPort(l.Addr.String(), strconv.Itoa(l.HTTPPort)))
		}
	}
	return addrs
}

// addMiddleware applies the shared middleware stack to both the HTTP and
// HTTPS handlers. familySuffix keeps each family's traces distinguishable.
// The middleware executes in the following order on the
// request path:
//
//	Request  → SourceIP → XFF → RequestMetrics → Recovery → Logging → OTel → mux
//	Response ← SourceIP ← XFF ← RequestMetrics ← Recovery ← Logging ← OTel ← mux
func addMiddleware(log logr.Logger, trustedProxies []netip.Prefix, httpHandler, httpsHandler http.Handler, familySuffix string) (http.Handler, http.Handler, error) {
	// Convert trusted proxies once for both handlers.
	var proxies []string
	for _, p := range trustedProxies {
		proxies = append(proxies, p.String())
	}

	// RequestMetrics uses sync.Once internally, so calling it twice is
	// safe — metrics are registered only on the first call.
	metrics := middleware.RequestMetrics()

	wrap := func(h http.Handler, otelName string) (http.Handler, error) {
		h = middleware.OTel(otelName)(h)
		h = middleware.Logging(log)(h)
		h = middleware.Recovery(log)(h)
		h = metrics(h)
		if len(proxies) > 0 {
			xff, err := middleware.XFF(proxies)
			if err != nil {
				return nil, fmt.Errorf("failed to create XFF middleware: %w", err)
			}
			h = xff(h)
		}
		h = middleware.SourceIP()(h)
		return h, nil
	}

	var err error
	httpHandler, err = wrap(httpHandler, "tinkerbell-http"+familySuffix)
	if err != nil {
		return nil, nil, err
	}
	if httpsHandler != nil {
		httpsHandler, err = wrap(httpsHandler, "tinkerbell-https"+familySuffix)
		if err != nil {
			return nil, nil, err
		}
	}

	return httpHandler, httpsHandler, nil
}

// filteredGatherer wraps a prometheus.Gatherer and drops any MetricFamily
// whose name starts with one of the excluded prefixes.
type filteredGatherer struct {
	gatherer prometheus.Gatherer
	excluded []string
}

func (f filteredGatherer) Gather() ([]*dto.MetricFamily, error) {
	mfs, err := f.gatherer.Gather()
	filtered := mfs[:0]
	for _, mf := range mfs {
		skip := false
		for _, prefix := range f.excluded {
			if strings.HasPrefix(mf.GetName(), prefix) {
				skip = true
				break
			}
		}
		if !skip {
			filtered = append(filtered, mf)
		}
	}
	return filtered, err
}
