package main

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/codes"
)

func TestLifecycleTraceUsesSampledHostParent(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	s := &dockerEngine{}
	provider := lifecycleProvider(context.Background(), &s.metrics.api)
	defer closeLifecycleProvider(provider)
	s.lifecycle = provider.Tracer("micropod.lifecycle")
	const id = "aabbccddeeff00112233445566778899"
	const parent = "0102030405060708"
	for _, test := range []struct {
		name   string
		host   bool
		parent string
		want   bool
	}{
		{"sampled", true, "00-" + id + "-" + parent + "-01", true},
		{"unsampled", true, "00-" + id + "-" + parent + "-00", false},
		{"invalid", true, "bad", false},
		{"delegated", false, "00-" + id + "-" + parent + "-01", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/v1.47/volumes/create", strings.NewReader("{}"))
			req = req.WithContext(withCacheOrigin(req.Context(), cacheOrigin{hostFacing: test.host}))
			req.Header.Set("traceparent", test.parent)
			req, span := s.traceLifecycleRequest(req)
			if got := span != nil && span.IsRecording(); got != test.want {
				t.Fatalf("recording = %v", got)
			}
			_, child := lifecycleStep(req.Context(), "volume.sync")
			if child != nil {
				child.SetStatus(codes.Error, "")
				child.End()
			}
			if span != nil {
				span.End()
			}
		})
	}
	spans := s.metrics.api.spans
	if len(spans) != 2 || spans[0].Name != "volume.sync" || spans[0].StatusOK || spans[1].Name != "POST /volumes/create" ||
		spans[1].ParentID != parent || spans[0].ParentID != spans[1].SpanID || spans[0].TraceID != id || spans[1].TraceID != id ||
		spans[0].Kind != 1 || spans[1].Kind != 2 {
		t.Fatalf("unexpected lifecycle tree: %+v", spans)
	}
}
