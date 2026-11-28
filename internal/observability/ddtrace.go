//go:build !no_apm

package observability

import (
	"context"
	"database/sql"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"

	sqltrace "github.com/DataDog/dd-trace-go/contrib/database/sql/v2"
	httptrace "github.com/DataDog/dd-trace-go/contrib/net/http/v2"
	"github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
	"github.com/XSAM/otelsql"
	"github.com/jackc/pgx/v5/stdlib"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

const (
	ProviderNone    = "none"
	ProviderOTel    = "otel"
	ProviderDDTrace = "ddtrace"
)

// ResolveTracingProvider selects the active tracing backend with OTel-first
// mutual exclusion so HTTP handlers are never double-instrumented.
func ResolveTracingProvider() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("TRACING_PROVIDER"))) {
	case ProviderOTel:
		return ProviderOTel
	case ProviderDDTrace:
		return ProviderDDTrace
	case ProviderNone:
		return ProviderNone
	}

	if strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")) != "" &&
		!strings.EqualFold(strings.TrimSpace(os.Getenv("OTEL_SDK_DISABLED")), "true") {
		return ProviderOTel
	}

	if strings.TrimSpace(os.Getenv("DD_AGENT_HOST")) != "" &&
		!strings.EqualFold(strings.TrimSpace(os.Getenv("DD_TRACE_ENABLED")), "false") {
		return ProviderDDTrace
	}

	return ProviderNone
}

// DDTraceServiceName resolves the Datadog service name.
func DDTraceServiceName(defaultService string) string {
	return firstNonEmpty(os.Getenv("DD_SERVICE"), os.Getenv("OTEL_SERVICE_NAME"), defaultService)
}

// DDTraceAgentAddr builds host:port for DataKit DDTrace ingestion (default port 9529).
func DDTraceAgentAddr() string {
	host := firstNonEmpty(os.Getenv("DD_AGENT_HOST"), "datakit-service.datakit.svc")
	port := strings.TrimSpace(os.Getenv("DD_TRACE_AGENT_PORT"))
	if port == "" {
		port = "9529"
	}
	return net.JoinHostPort(host, port)
}

// ConfigureTracing initializes OTel or DDTrace according to ResolveTracingProvider.
func ConfigureTracing(ctx context.Context, defaultService string) (func(context.Context) error, string, error) {
	provider := ResolveTracingProvider()
	switch provider {
	case ProviderOTel:
		shutdown, err := Configure(ctx, defaultService)
		if err != nil {
			recordConfiguredTracingState(ProviderNone, defaultService)
			return nil, ProviderNone, err
		}
		recordConfiguredTracingState(ProviderOTel, defaultService)
		return shutdown, ProviderOTel, nil
	case ProviderDDTrace:
		opts := []tracer.StartOption{
			tracer.WithService(DDTraceServiceName(defaultService)),
			tracer.WithEnv(firstNonEmpty(
				os.Getenv("DD_ENV"),
				os.Getenv("OTEL_ENVIRONMENT"),
				os.Getenv("DEPLOY_ENV"),
				os.Getenv("RUNTIME_ENV"),
				os.Getenv("ENVIRONMENT"),
				"unknown",
			)),
			tracer.WithAgentAddr(DDTraceAgentAddr()),
		}
		if version := strings.TrimSpace(os.Getenv("DD_VERSION")); version != "" {
			opts = append(opts, tracer.WithServiceVersion(version))
		}
		if err := tracer.Start(opts...); err != nil {
			recordConfiguredTracingState(ProviderNone, defaultService)
			return nil, ProviderNone, err
		}
		recordConfiguredTracingState(ProviderDDTrace, DDTraceServiceName(defaultService))
		return func(context.Context) error {
			tracer.Stop()
			ddTracerStarted.Store(false)
			recordConfiguredTracingState(ProviderNone, defaultService)
			return nil
		}, ProviderDDTrace, nil
	default:
		recordConfiguredTracingState(ProviderNone, DDTraceServiceName(defaultService))
		return func(context.Context) error { return nil }, ProviderNone, nil
	}
}

// WrapHTTPHandler instruments next with OTel or DDTrace gated by live tracing toggle (Option C).
func WrapHTTPHandler(provider, defaultService, operation string, next http.Handler) http.Handler {
	otelH := otelhttp.NewHandler(next, operation)
	ddH := httptrace.WrapHandler(next, DDTraceServiceName(defaultService), operation)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !IsTracingEnabled() {
			next.ServeHTTP(w, r)
			return
		}
		runtimeTracingMu.Lock()
		active := runtimeActiveProvider
		runtimeTracingMu.Unlock()
		if active == ProviderNone {
			active = provider
		}
		switch active {
		case ProviderOTel:
			otelH.ServeHTTP(w, r)
		case ProviderDDTrace:
			ddH.ServeHTTP(w, r)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

type dynamicBillingTransport struct {
	base           http.RoundTripper
	otel           http.RoundTripper
	defaultService string
}

func (d *dynamicBillingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !IsTracingEnabled() {
		return d.base.RoundTrip(req)
	}
	runtimeTracingMu.Lock()
	active := runtimeActiveProvider
	runtimeTracingMu.Unlock()
	switch active {
	case ProviderOTel:
		return d.otel.RoundTrip(req)
	case ProviderDDTrace:
		return httptrace.WrapRoundTripper(d.base, httptrace.WithService(DDTraceServiceName(d.defaultService))).RoundTrip(req)
	default:
		return d.base.RoundTrip(req)
	}
}

// WrapHTTPClient instruments an outbound http.Client dynamically following live tracing state.
func WrapHTTPClient(client *http.Client, defaultService string) *http.Client {
	if client == nil {
		client = &http.Client{}
	}
	base := client.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	cloned := *client
	cloned.Transport = &dynamicBillingTransport{
		base:           base,
		otel:           otelhttp.NewTransport(base),
		defaultService: defaultService,
	}
	return &cloned
}

// DDTraceSpanAttrs returns trace/span IDs from an active DDTrace span when present.
func DDTraceSpanAttrs(ctx context.Context, defaultService string) []any {
	span, ok := tracer.SpanFromContext(ctx)
	if !ok {
		return nil
	}
	sc := span.Context()
	if sc == nil || sc.TraceID() == "" {
		return nil
	}
	attrs := RuntimeLogAttrs(defaultService)
	return append(attrs,
		"trace_id", sc.TraceID(),
		"span_id", sc.SpanID(),
		"dd.trace_id", sc.TraceID(),
		"dd.span_id", sc.SpanID(),
	)
}

var registerDDPGXOnce sync.Once

// OpenPostgres opens a PostgreSQL connection pool instrumented with OTel or DDTrace.
func OpenPostgres(dsn string) (*sql.DB, error) {
	switch ResolveTracingProvider() {
	case ProviderOTel:
		return otelsql.Open("pgx", dsn)
	case ProviderDDTrace:
		registerDDPGXOnce.Do(func() {
			sqltrace.Register("dd-pgx", &stdlib.Driver{}, sqltrace.WithService("postgres"))
		})
		return sqltrace.Open("dd-pgx", dsn)
	default:
		return sql.Open("pgx", dsn)
	}
}
