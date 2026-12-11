package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// The guest keeps sampled provisioning spans in its existing bounded diagnostics
// ring. A configured collector also receives them from the SDK's batch worker.
type lifecycleRing struct{ metrics *apiMetrics }

func (l lifecycleRing) OnStart(context.Context, sdk.ReadWriteSpan) {}
func (l lifecycleRing) Shutdown(context.Context) error             { return nil }
func (l lifecycleRing) ForceFlush(context.Context) error           { return nil }
func (l lifecycleRing) OnEnd(s sdk.ReadOnlySpan) {
	sp := guestTraceSpan{
		TraceID: s.SpanContext().TraceID().String(), SpanID: s.SpanContext().SpanID().String(),
		Name: s.Name(), Kind: int(s.SpanKind()), StartUnixNS: s.StartTime().UnixNano(),
		EndUnixNS: s.EndTime().UnixNano(), StatusOK: s.Status().Code != codes.Error,
		Attrs: make(map[string]string, len(s.Attributes())),
	}
	if parent := s.Parent(); parent.IsValid() {
		sp.ParentID = parent.SpanID().String()
	}
	for _, a := range s.Attributes() {
		sp.Attrs[string(a.Key)] = a.Value.Emit()
	}
	l.metrics.mu.Lock()
	l.metrics.appendSpanLocked(sp)
	l.metrics.mu.Unlock()
}

func lifecycleProvider(ctx context.Context, metrics *apiMetrics) *sdk.TracerProvider {
	rootSampler := sdk.NeverSample()
	opts := []sdk.TracerProviderOption{sdk.WithSpanProcessor(lifecycleRing{metrics}),
		sdk.WithResource(resource.NewSchemaless(attribute.String("service.name", "micropod-guest-runner")))}
	if os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" {
		exporter, err := otlptracehttp.New(ctx)
		if err != nil {
			log.Printf("cannot start lifecycle trace exporter: %v", err)
		} else {
			opts = append(opts, sdk.WithBatcher(exporter))
			rootSampler = sdk.AlwaysSample()
		}
	}
	return sdk.NewTracerProvider(append(opts, sdk.WithSampler(sdk.ParentBased(rootSampler)))...)
}

func (s *dockerEngine) traceLifecycleRequest(r *http.Request) (*http.Request, trace.Span) {
	if s.lifecycle == nil || !cacheOriginOf(r.Context()).hostFacing {
		return r, nil
	}
	route := normalizeDockerRoute(r.URL.Path)
	switch r.Method + " " + route {
	case "POST /containers/create", "POST /containers/{id}/start", "POST /containers/{id}/restart",
		"POST /containers/{id}/stop", "POST /volumes/create", "POST /images/create",
		"DELETE /containers/{id}", "DELETE /volumes/{id}":
	default:
		return r, nil
	}
	ctx := propagation.TraceContext{}.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	ctx, span := s.lifecycle.Start(ctx, r.Method+" "+route, trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String("http.route", route), attribute.String("http.request.method", r.Method)))
	return r.WithContext(ctx), span
}

func lifecycleStep(ctx context.Context, name string) (context.Context, trace.Span) {
	parent := trace.SpanFromContext(ctx)
	if !parent.IsRecording() {
		return ctx, nil
	}
	return parent.TracerProvider().Tracer("micropod.lifecycle").Start(ctx, name)
}

func endStep(span trace.Span, err error) {
	if span == nil {
		return
	}
	if err != nil {
		span.SetStatus(codes.Error, "")
	}
	span.End()
}

func closeLifecycleProvider(p *sdk.TracerProvider) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := p.Shutdown(ctx); err != nil {
		log.Printf("flush lifecycle traces: %v", err)
	}
}
