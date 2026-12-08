package telemetry

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"slices"
	"time"

	"github.com/microsoft/agent-host-protocol/clients/go/ahp"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	otellog "go.opentelemetry.io/otel/log"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	colmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	coltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/docker/docker-agent/pkg/ahphost/protocol"
	"github.com/docker/docker-agent/pkg/version"
)

const (
	logsChannel    = "ahp-otlp://logs"
	tracesChannel  = "ahp-otlp://traces"
	metricsChannel = "ahp-otlp://metrics"

	// relayEndpoint is where the OTLP exporters send; the relay transport
	// answers instead of the network.
	relayEndpoint = "http://ahp-relay"
)

// flushTimeout bounds the last export at shutdown.
const flushTimeout = 5 * time.Second

// Relay relays the host's OpenTelemetry signals to the clients that
// subscribe to its telemetry channels.
type Relay struct {
	capabilities ahptypes.TelemetryCapabilities
	shutdown     []func(context.Context) error
	restore      []func()
}

// Start exports traces, logs and metrics, every interval, to the
// telemetry channels. A process that already exports traces elsewhere
// (--otel) keeps its providers: only its traces are relayed too.
func Start(ctx context.Context, hub *protocol.Hub, interval time.Duration) (*Relay, error) {
	t := &Relay{}
	client := &http.Client{Transport: relay{hub: hub}}
	var err error
	hub.Do(func(tx *protocol.Tx) {
		for _, uri := range []string{logsChannel, tracesChannel, metricsChannel} {
			if err = tx.Add(uri, signalChannel{}); err != nil {
				return
			}
		}
	})
	if err != nil {
		return nil, err
	}

	spans, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(relayEndpoint+"/v1/traces"), otlptracehttp.WithHTTPClient(client), otlptracehttp.WithCompression(otlptracehttp.NoCompression))
	if err != nil {
		return nil, err
	}
	processor := sdktrace.NewBatchSpanProcessor(spans, sdktrace.WithBatchTimeout(interval))
	t.capabilities.Traces = new(tracesChannel)
	if existing, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); ok {
		existing.RegisterSpanProcessor(processor)
		t.restore = append(t.restore, func() { existing.UnregisterSpanProcessor(processor) })
		t.shutdown = append(t.shutdown, processor.Shutdown)
		return t, nil
	}

	res := resource.NewSchemaless(attribute.String("service.name", version.AppName), attribute.String("service.version", version.Version))
	tp := sdktrace.NewTracerProvider(sdktrace.WithResource(res), sdktrace.WithSpanProcessor(processor))
	logs, err := otlploghttp.New(ctx, otlploghttp.WithEndpointURL(relayEndpoint+"/v1/logs"), otlploghttp.WithHTTPClient(client), otlploghttp.WithCompression(otlploghttp.NoCompression))
	if err != nil {
		return nil, err
	}
	lp := sdklog.NewLoggerProvider(sdklog.WithResource(res), sdklog.WithProcessor(sdklog.NewBatchProcessor(logs, sdklog.WithExportInterval(interval))))
	metrics, err := otlpmetrichttp.New(ctx, otlpmetrichttp.WithEndpointURL(relayEndpoint+"/v1/metrics"), otlpmetrichttp.WithHTTPClient(client), otlpmetrichttp.WithCompression(otlpmetrichttp.NoCompression))
	if err != nil {
		return nil, err
	}
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithResource(res), sdkmetric.WithReader(sdkmetric.NewPeriodicReader(metrics, sdkmetric.WithInterval(interval))))

	prevTP, prevMP, prevLP, prevLog := otel.GetTracerProvider(), otel.GetMeterProvider(), otel.GetLoggerProvider(), slog.Default()
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	otel.SetLoggerProvider(lp)
	kept := prevLog.Handler()
	if reflect.TypeOf(kept).String() == "*slog.defaultHandler" {
		// The built-in handler writes through the log package, which
		// SetDefault sends back to slog: it would loop.
		kept = slog.NewTextHandler(os.Stderr, nil)
	}
	slog.SetDefault(slog.New(teeHandler{kept, &otelHandler{logger: lp.Logger(version.AppName)}}))
	t.restore = append(t.restore, func() {
		slog.SetDefault(prevLog)
		otel.SetLoggerProvider(prevLP)
		otel.SetMeterProvider(prevMP)
		otel.SetTracerProvider(prevTP)
	})
	t.shutdown = append(t.shutdown, tp.Shutdown, lp.Shutdown, mp.Shutdown)
	t.capabilities.Logs, t.capabilities.Metrics = new(logsChannel), new(metricsChannel)
	return t, nil
}

// Register lists the channels in every initialize result, and flushes the
// relay at shutdown.
func (t *Relay) Register(s *protocol.Server) {
	s.OnInitialize(func(r *ahptypes.InitializeResult) { r.Telemetry = &t.capabilities })
	s.OnClose(func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, flushTimeout)
		defer cancel()
		t.Stop(ctx)
	})
}

// signalChannel is a telemetry channel: its signals are notifications, so
// it has no state.
type signalChannel struct{}

func (signalChannel) Snapshot() ahptypes.SnapshotState {
	return ahptypes.SnapshotState{Empty: &ahptypes.EmptyState{}}
}

func (signalChannel) Reduce(ahptypes.StateAction) ahp.ReduceOutcome {
	return ahp.ReduceOutcomeOutOfScope
}

// Stop restores the process's providers and flushes what is left.
func (t *Relay) Stop(ctx context.Context) {
	for _, restore := range t.restore {
		restore()
	}
	for _, shutdown := range t.shutdown {
		_ = shutdown(ctx)
	}
}

// relay is the OTLP exporters' transport: it turns each export request
// into an otlp/export* notification of its telemetry channel.
type relay struct{ hub *protocol.Hub }

func (r relay) RoundTrip(req *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(req.Body)
	_ = req.Body.Close()
	if err != nil {
		return nil, err
	}
	var channel, method string
	var message proto.Message
	switch req.URL.Path {
	case "/v1/traces":
		channel, method, message = tracesChannel, "otlp/exportTraces", &coltrace.ExportTraceServiceRequest{}
	case "/v1/logs":
		channel, method, message = logsChannel, "otlp/exportLogs", &collogs.ExportLogsServiceRequest{}
	case "/v1/metrics":
		channel, method, message = metricsChannel, "otlp/exportMetrics", &colmetrics.ExportMetricsServiceRequest{}
	default:
		return nil, errors.New("unknown OTLP signal")
	}
	status := http.StatusOK
	if r.hub.Subscribed(channel) {
		if payload, err := otlpJSON(body, message); err != nil {
			// The exporter reports the failed export.
			status = http.StatusBadRequest
		} else {
			r.hub.Notify(channel, method, struct {
				Channel string          `json:"channel"`
				Payload json.RawMessage `json:"payload"`
			}{channel, payload})
		}
	}
	return &http.Response{
		StatusCode: status, Header: http.Header{"Content-Type": {"application/x-protobuf"}},
		Body: io.NopCloser(bytes.NewReader(nil)), Request: req,
	}, nil
}

// otlpJSON re-encodes an OTLP protobuf export request as OTLP/JSON, which
// spells enums as numbers and trace and span IDs in hex.
func otlpJSON(body []byte, message proto.Message) (json.RawMessage, error) {
	if err := proto.Unmarshal(body, message); err != nil {
		return nil, err
	}
	raw, err := protojson.MarshalOptions{UseEnumNumbers: true}.Marshal(message)
	if err != nil {
		return nil, err
	}
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		return nil, err
	}
	hexIDs(tree)
	return json.Marshal(tree)
}

func hexIDs(node any) {
	switch v := node.(type) {
	case map[string]any:
		for key, value := range v {
			if s, ok := value.(string); ok && (key == "traceId" || key == "spanId" || key == "parentSpanId") {
				if decoded, err := base64.StdEncoding.DecodeString(s); err == nil {
					v[key] = hex.EncodeToString(decoded)
				}
				continue
			}
			hexIDs(value)
		}
	case []any:
		for _, item := range v {
			hexIDs(item)
		}
	}
}

// otelHandler emits slog records as OpenTelemetry logs.
type otelHandler struct {
	logger otellog.Logger
	attrs  []attribute.KeyValue
	group  string
}

func (o *otelHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= slog.LevelInfo
}

func (o *otelHandler) Handle(ctx context.Context, r slog.Record) error {
	var rec otellog.Record
	rec.SetTimestamp(r.Time)
	rec.SetSeverity(severity(r.Level))
	rec.SetSeverityText(r.Level.String())
	rec.SetBody(attribute.StringValue(r.Message))
	rec.AddAttributes(o.attrs...)
	r.Attrs(func(a slog.Attr) bool {
		rec.AddAttributes(attribute.String(o.group+a.Key, a.Value.String()))
		return true
	})
	o.logger.Emit(ctx, rec)
	return nil
}

func (o *otelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := *o
	next.attrs = slices.Clone(o.attrs)
	for _, a := range attrs {
		next.attrs = append(next.attrs, attribute.String(o.group+a.Key, a.Value.String()))
	}
	return &next
}

func (o *otelHandler) WithGroup(name string) slog.Handler {
	next := *o
	next.group = o.group + name + "."
	return &next
}

func severity(level slog.Level) otellog.Severity {
	switch {
	case level >= slog.LevelError:
		return otellog.SeverityError
	case level >= slog.LevelWarn:
		return otellog.SeverityWarn
	case level >= slog.LevelInfo:
		return otellog.SeverityInfo
	}
	return otellog.SeverityDebug
}

// teeHandler sends records to two handlers.
type teeHandler struct{ a, b slog.Handler }

func (t teeHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return t.a.Enabled(ctx, level) || t.b.Enabled(ctx, level)
}

func (t teeHandler) Handle(ctx context.Context, r slog.Record) error {
	var errs []error
	for _, h := range []slog.Handler{t.a, t.b} {
		if h.Enabled(ctx, r.Level) {
			errs = append(errs, h.Handle(ctx, r.Clone()))
		}
	}
	return errors.Join(errs...)
}

func (t teeHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return teeHandler{t.a.WithAttrs(attrs), t.b.WithAttrs(attrs)}
}

func (t teeHandler) WithGroup(name string) slog.Handler {
	return teeHandler{t.a.WithGroup(name), t.b.WithGroup(name)}
}
