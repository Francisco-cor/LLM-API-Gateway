package tracing

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
)

// failingDetector stands in for the SDK's process-owner detector, which returns
// "user: unknown userid <uid>" when the runtime UID is absent from /etc/passwd.
type failingDetector struct{ err error }

func (d failingDetector) Detect(context.Context) (*resource.Resource, error) {
	return nil, d.err
}

func TestNormalizeEndpoint(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		host    string
		secure  bool
		wantErr bool
	}{
		{name: "host port", raw: "collector:4317", host: "collector:4317"},
		{name: "http", raw: "http://localhost:4317/", host: "localhost:4317"},
		{name: "https", raw: "https://collector.example:4317", host: "collector.example:4317", secure: true},
		{name: "path rejected", raw: "http://localhost:4318/v1/traces", wantErr: true},
		{name: "scheme rejected", raw: "ftp://localhost:4317", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, secure, err := normalizeEndpoint(tt.raw)
			if (err != nil) != tt.wantErr {
				t.Fatalf("normalizeEndpoint(%q) error = %v, wantErr %v", tt.raw, err, tt.wantErr)
			}
			if err == nil && (host != tt.host || secure != tt.secure) {
				t.Fatalf("normalizeEndpoint(%q) = (%q, %v), want (%q, %v)", tt.raw, host, secure, tt.host, tt.secure)
			}
		})
	}
}

func TestInitWithoutExporterStillProvidesShutdown(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	shutdown, err := Init("test-service")
	if err != nil {
		t.Fatalf("Init returned error: %v", err)
	}
	if shutdown == nil {
		t.Fatal("Init returned nil shutdown function")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := shutdown(ctx); err != nil {
		t.Fatalf("shutdown returned error: %v", err)
	}
}

func TestBuildSamplerDefaultsToParentBasedRatio(t *testing.T) {
	t.Setenv("OTEL_TRACES_SAMPLER", "")
	t.Setenv("OTEL_TRACES_SAMPLER_ARG", "")
	sampler := buildSampler()
	desc := sampler.Description()
	if !strings.Contains(desc, "ParentBased") || !strings.Contains(desc, "0.1") {
		t.Fatalf("default sampler = %q, want parent-based 0.1 ratio", desc)
	}
}

func TestBuildSamplerHonorsStandardEnv(t *testing.T) {
	t.Setenv("OTEL_TRACES_SAMPLER", "traceidratio")
	t.Setenv("OTEL_TRACES_SAMPLER_ARG", "0.25")
	if desc := buildSampler().Description(); !strings.Contains(desc, "0.25") {
		t.Fatalf("traceidratio sampler = %q, want ratio 0.25", desc)
	}

	t.Setenv("OTEL_TRACES_SAMPLER", "always_off")
	if got := buildSampler().ShouldSample(sdktrace.SamplingParameters{}); got.Decision != sdktrace.Drop {
		t.Fatalf("always_off decision = %v, want Drop", got.Decision)
	}

	t.Setenv("OTEL_TRACES_SAMPLER", "always_on")
	if got := buildSampler().ShouldSample(sdktrace.SamplingParameters{}); got.Decision != sdktrace.RecordAndSample {
		t.Fatalf("always_on decision = %v, want RecordAndSample", got.Decision)
	}

	// An unknown value must not disable tracing; it falls back to the default.
	t.Setenv("OTEL_TRACES_SAMPLER", "not-a-sampler")
	if desc := buildSampler().Description(); !strings.Contains(desc, "ParentBased") {
		t.Fatalf("unknown sampler = %q, want the default fallback", desc)
	}
}

func TestBuildResourceIncludesServiceAndEnvAttributes(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "team=platform")
	t.Setenv("GATEWAY_ENV", "")
	res, err := buildResource("gateway-test")
	if err != nil {
		t.Fatalf("buildResource: %v", err)
	}
	attrs := map[string]string{}
	for _, kv := range res.Attributes() {
		attrs[string(kv.Key)] = kv.Value.Emit()
	}
	if attrs["service.name"] != "gateway-test" {
		t.Errorf("service.name = %q, want gateway-test", attrs["service.name"])
	}
	if attrs["team"] != "platform" {
		t.Errorf("team = %q, want OTEL_RESOURCE_ATTRIBUTES to be honored", attrs["team"])
	}
}

func TestBuildResourceToleratesFailingDetector(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	res, err := buildResource("test-service", failingDetector{err: errors.New("user: unknown userid 1000")})
	if err == nil {
		t.Fatal("buildResource swallowed the detector error")
	}
	if res == nil {
		t.Fatal("buildResource returned a nil resource; callers would install a no-op provider")
	}
	if got, ok := res.Set().Value(semconv.ServiceNameKey); !ok || got.AsString() != "test-service" {
		t.Fatalf("service.name = %q (present %v), want test-service", got.AsString(), ok)
	}
	// Owner-free detectors still describe the process.
	if got, ok := res.Set().Value(attribute.Key("process.pid")); !ok || got.AsInt64() <= 0 {
		t.Fatalf("process.pid = %v (present %v), want the running PID", got.AsInterface(), ok)
	}
	if _, ok := res.Set().Value(attribute.Key("process.owner")); ok {
		t.Fatal("process.owner is present; buildResource must not read /etc/passwd")
	}
}

func TestInitInstallsProviderWhenDetectorFails(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_TRACES_EXPORTER", "none")
	shutdown, err := initTracer("test-service", failingDetector{err: errors.New("user: unknown userid 1000")})
	if err == nil {
		t.Fatal("initTracer should return the detector error so main can log a warning")
	}
	if shutdown == nil {
		t.Fatal("initTracer returned a nil shutdown function")
	}
	defer func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := shutdown(ctx); err != nil {
			t.Errorf("shutdown returned error: %v", err)
		}
	}()

	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); !ok {
		t.Fatalf("global provider = %T, want the SDK provider", otel.GetTracerProvider())
	}
	ctx, span := Tracer("test").Start(context.Background(), "test")
	defer span.End()
	if !span.SpanContext().IsValid() {
		t.Fatal("span context is invalid; tracing is still a no-op")
	}
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	if carrier.Get("traceparent") == "" {
		t.Fatal("traceparent was not injected; propagation is broken")
	}
}
