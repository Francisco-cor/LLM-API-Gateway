package tracing

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/Francisco-cor/LLM-API-Gateway/internal/version"
)

// Init sets up the global TracerProvider. If OTEL_EXPORTER_OTLP_ENDPOINT is
// set, spans are exported over OTLP/gRPC; otherwise the SDK still creates valid
// trace IDs locally for propagation and logging.
// Returns shutdown func.
func Init(serviceName string) (func(context.Context) error, error) {
	// Always set propagator for traceparent
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))

	res, err := buildResource(serviceName)
	if err != nil {
		// Do not silently install a no-op provider: the caller logs this and
		// still runs without exporting traces.
		return nil, fmt.Errorf("build tracing resource: %w", err)
	}

	providerOptions := []sdktrace.TracerProviderOption{
		sdktrace.WithResource(res),
		sdktrace.WithSampler(buildSampler()),
	}

	endpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	exporterMode := strings.TrimSpace(os.Getenv("OTEL_TRACES_EXPORTER"))
	if endpoint != "" && exporterMode != "none" {
		host, secure, err := normalizeEndpoint(endpoint)
		if err != nil {
			tp := sdktrace.NewTracerProvider(providerOptions...)
			otel.SetTracerProvider(tp)
			return tp.Shutdown, fmt.Errorf("invalid OTLP endpoint: %w", err)
		}
		exporterOptions := []otlptracegrpc.Option{otlptracegrpc.WithEndpoint(host)}
		if !secure {
			exporterOptions = append(exporterOptions, otlptracegrpc.WithInsecure())
		}
		exporter, err := otlptracegrpc.New(context.Background(), exporterOptions...)
		if err != nil {
			tp := sdktrace.NewTracerProvider(providerOptions...)
			otel.SetTracerProvider(tp)
			return tp.Shutdown, fmt.Errorf("create OTLP exporter: %w", err)
		}
		providerOptions = append(providerOptions, sdktrace.WithBatcher(exporter))
	}

	// Always use SDK provider so spans generate valid trace IDs (needed for logs
	// and traceparent propagation) even without an exporter configured.
	tp := sdktrace.NewTracerProvider(providerOptions...)

	otel.SetTracerProvider(tp)
	return tp.Shutdown, nil
}

// DefaultSampleRatio is used when OTEL_TRACES_SAMPLER is unset. Sampling every
// request is prohibitively expensive at production traffic levels; operators
// can override with the standard OTEL_TRACES_SAMPLER/SAMPLER_ARG pair.
const DefaultSampleRatio = 0.1

func buildResource(serviceName string) (*resource.Resource, error) {
	attrs := []attribute.KeyValue{semconv.ServiceNameKey.String(serviceName)}
	if version.Version != "" {
		attrs = append(attrs, semconv.ServiceVersionKey.String(version.Version))
	}
	if env := strings.TrimSpace(os.Getenv("GATEWAY_ENV")); env != "" {
		attrs = append(attrs, attribute.String("deployment.environment", env))
	}
	return resource.New(context.Background(),
		// OTEL_RESOURCE_ATTRIBUTES wins over the defaults below.
		resource.WithFromEnv(),
		resource.WithHost(),
		resource.WithProcess(),
		resource.WithAttributes(attrs...),
	)
}

// buildSampler maps the standard OTEL_TRACES_SAMPLER values onto SDK
// samplers. The default is a parent-based trace-id ratio so a sampled upstream
// trace stays sampled and a sample decision propagates to the whole trace.
// Unknown values fall back to the default instead of disabling tracing.
func buildSampler() sdktrace.Sampler {
	ratio := DefaultSampleRatio
	if raw := strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER_ARG")); raw != "" {
		if parsed, err := strconv.ParseFloat(raw, 64); err == nil && parsed >= 0 && parsed <= 1 {
			ratio = parsed
		}
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER"))) {
	case "always_on":
		return sdktrace.AlwaysSample()
	case "always_off":
		return sdktrace.NeverSample()
	case "traceidratio":
		return sdktrace.TraceIDRatioBased(ratio)
	case "parentbased_always_on":
		return sdktrace.ParentBased(sdktrace.AlwaysSample())
	case "parentbased_always_off":
		return sdktrace.ParentBased(sdktrace.NeverSample())
	case "", "parentbased_traceidratio":
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))
	default:
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(DefaultSampleRatio))
	}
}

func normalizeEndpoint(raw string) (host string, secure bool, err error) {
	if !strings.Contains(raw, "://") {
		if raw == "" {
			return "", false, fmt.Errorf("endpoint is empty")
		}
		return raw, false, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false, err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", false, fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	if u.Host == "" || u.Path != "" && u.Path != "/" {
		return "", false, fmt.Errorf("endpoint must contain only scheme and host")
	}
	return u.Host, u.Scheme == "https", nil
}

func Tracer(name string) trace.Tracer {
	return otel.Tracer(name)
}
