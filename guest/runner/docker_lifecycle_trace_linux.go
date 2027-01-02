package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdk "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

type recordedPhase struct {
	name  string
	start time.Time
	end   time.Time
	ok    bool
}

const maxRecordedPhasesPerReq = 32

// phaseRecorder collects always-on per-phase timings for lifecycle API calls
// (both host-facing and delegated sockets). Every completed phase updates
// lock-free api.phases counters immediately; if the parent request turns out
// slow (>= 50ms) or errors, the buffered child phases are flushed into the
// guest trace ring alongside the parent span with zero OTLP collector needed.
type phaseRecorder struct {
	metrics *apiMetrics
	mu      sync.Mutex
	steps   []recordedPhase
}

func (p *phaseRecorder) add(name string, start, end time.Time, failed bool) {
	if p == nil {
		return
	}
	p.metrics.recordPhase(name, end.Sub(start), failed)
	p.mu.Lock()
	if len(p.steps) < maxRecordedPhasesPerReq {
		p.steps = append(p.steps, recordedPhase{
			name:  name,
			start: start,
			end:   end,
			ok:    !failed,
		})
	}
	p.mu.Unlock()
}

func (p *phaseRecorder) snapshot() []recordedPhase {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	out := make([]recordedPhase, len(p.steps))
	copy(out, p.steps)
	p.mu.Unlock()
	return out
}

type phaseRecorderKey struct{}

func withPhaseRecorder(ctx context.Context, rec *phaseRecorder) context.Context {
	if rec == nil {
		return ctx
	}
	return context.WithValue(ctx, phaseRecorderKey{}, rec)
}

func phaseRecorderFrom(ctx context.Context) *phaseRecorder {
	if ctx == nil {
		return nil
	}
	rec, _ := ctx.Value(phaseRecorderKey{}).(*phaseRecorder)
	return rec
}

func isLifecycleRoute(method, route string) bool {
	switch method + " " + route {
	case "POST /containers/create", "POST /containers/{id}/start", "POST /containers/{id}/restart",
		"POST /containers/{id}/stop", "POST /volumes/create", "POST /images/create",
		"DELETE /containers/{id}", "DELETE /volumes/{id}",
		"POST /networks/create", "DELETE /networks/{id}", "GET /system/df":
		return true
	default:
		return false
	}
}

func (s *dockerEngine) startPhaseRecorder(r *http.Request) (*http.Request, *phaseRecorder) {
	if s == nil {
		return r, nil
	}
	route := normalizeDockerRoute(r.URL.Path)
	if !isLifecycleRoute(r.Method, route) {
		return r, nil
	}
	rec := &phaseRecorder{
		metrics: &s.metrics.api,
		steps:   make([]recordedPhase, 0, 8),
	}
	return r.WithContext(withPhaseRecorder(r.Context(), rec)), rec
}

// phaseSpan wraps an optional OTel trace.Span so lifecycleStep always updates
// lock-free phase metrics and captures slow-request child spans even when OTLP
// tracing is not configured.
type phaseSpan struct {
	trace.Span
	inner  trace.Span
	rec    *phaseRecorder
	name   string
	start  time.Time
	failed bool
	ended  bool
}

func (p *phaseSpan) SetStatus(code codes.Code, description string) {
	if code == codes.Error {
		p.failed = true
	}
	if p.inner != nil {
		p.inner.SetStatus(code, description)
	}
}

func (p *phaseSpan) End(options ...trace.SpanEndOption) {
	if p.ended {
		return
	}
	p.ended = true
	if p.rec != nil {
		p.rec.add(p.name, p.start, time.Now(), p.failed)
	}
	if p.inner != nil {
		p.inner.End(options...)
	}
}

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
	if !isLifecycleRoute(r.Method, route) {
		return r, nil
	}
	ctx := propagation.TraceContext{}.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	ctx, span := s.lifecycle.Start(ctx, r.Method+" "+route, trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attribute.String("http.route", route), attribute.String("http.request.method", r.Method)))
	return r.WithContext(ctx), span
}

func lifecycleStep(ctx context.Context, name string) (context.Context, trace.Span) {
	rec := phaseRecorderFrom(ctx)
	parent := trace.SpanFromContext(ctx)
	if !parent.IsRecording() {
		if rec == nil {
			return ctx, nil
		}
		return ctx, &phaseSpan{
			Span:  noop.Span{},
			rec:   rec,
			name:  name,
			start: time.Now(),
		}
	}
	ctx, span := parent.TracerProvider().Tracer("micropod.lifecycle").Start(ctx, name)
	if rec == nil {
		return ctx, span
	}
	return ctx, &phaseSpan{
		Span:  span,
		inner: span,
		rec:   rec,
		name:  name,
		start: time.Now(),
	}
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
