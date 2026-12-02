// obs -> los 3 pilares de observabilidad en un solo lugar
//
//	logs     -> zap en json
//	metricas -> prometheus, se leen en /metrics
//	trazas   -> opentelemetry mandando a jaeger
//
// mismo archivo en backend, events, status y middleware igual que consul.go
package obs

import (
	"context"
	"net/http"
	"os"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// metricas de http, las tienen los 4 servicios
// route es el patron de chi, ej /api/events/{id}, y no el path real
// si fuera el path real cada id crearia una serie nueva y prometheus se llenaria
var (
	httpRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "http_requests_total",
		Help: "peticiones http por servicio, metodo, ruta y status",
	}, []string{"service", "method", "route", "status"})

	httpDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "http_request_duration_seconds",
		Help:    "cuanto tarda cada peticion",
		Buckets: prometheus.DefBuckets,
	}, []string{"service", "method", "route"})
)

// metricas de negocio, cada servicio usa las suyas
// aqui estan juntas pa que el archivo sea el mismo en los 4 modulos
var (
	// accounts cuenta los logins
	LoginsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "logins_total",
		Help: "logins de accounts por resultado, success o failed",
	}, []string{"result"})

	// events cuenta cada evento que guarda
	EventsCreated = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "events_created_total",
		Help: "eventos guardados por severidad",
	}, []string{"severity"})

	// los consumidores de kafka cuentan lo que procesan
	KafkaMessages = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "kafka_messages_total",
		Help: "mensajes de kafka procesados por topico y resultado",
	}, []string{"topic", "result"})
)

// se llama UNA vez al inicio de main
// regresa una funcion pa cerrar bien al apagar
func Setup(service string) func(context.Context) {
	pod := os.Getenv("SERVICE_ID")
	if pod == "" {
		pod, _ = os.Hostname()
	}

	// ---- logs ----
	cfg := zap.NewProductionConfig()
	cfg.EncoderConfig.TimeKey = "ts"
	cfg.EncoderConfig.EncodeTime = zapcore.ISO8601TimeEncoder
	logger, err := cfg.Build()
	if err != nil {
		logger = zap.NewExample()
	}
	logger = logger.With(zap.String("service", service), zap.String("pod", pod))
	zap.ReplaceGlobals(logger)
	// todos los log.Printf que ya existen en el codigo salen ahora como json con service y pod
	// sin tener que reescribir ninguno
	zap.RedirectStdLog(logger)

	// ---- trazas ----
	// solo se activan si hay OTEL_EXPORTER_OTLP_ENDPOINT, ej http://jaeger:4318
	// sin eso no pasa nada y el servicio funciona igual
	var tp *sdktrace.TracerProvider
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" {
		exp, err := otlptracehttp.New(context.Background())
		if err != nil {
			zap.L().Warn("no se pudo armar el exporter de trazas", zap.Error(err))
		} else {
			res, _ := resource.New(context.Background(), resource.WithAttributes(
				semconv.ServiceName(service),
				semconv.ServiceInstanceID(pod),
			))
			tp = sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp), sdktrace.WithResource(res))
			otel.SetTracerProvider(tp)
			// W3C traceparent, es el header que lleva el trace_id de un servicio al siguiente
			otel.SetTextMapPropagator(propagation.TraceContext{})
			zap.L().Info("trazas activas", zap.String("endpoint", os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")))
		}
	}

	return func(ctx context.Context) {
		if tp != nil {
			tp.Shutdown(ctx)
		}
		logger.Sync()
	}
}

// el handler de /metrics que lee prometheus
func MetricsHandler() http.Handler {
	return promhttp.Handler()
}

// envuelve todo el servidor con opentelemetry
// crea un span por peticion y si llega el header traceparent lo continua
func Wrap(service string, h http.Handler) http.Handler {
	return otelhttp.NewHandler(h, service)
}

// envuelve el transport con que el middleware le habla a los backends
// asi cada llamada sale como un span hijo y viaja el header traceparent
// con nil usa el transport normal de go
func Transport(rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		rt = http.DefaultTransport
	}
	return otelhttp.NewTransport(rt)
}

// middleware de chi que reemplaza a middleware.Logger
// por cada peticion mide el tiempo, cuenta la metrica y escribe UNA linea de log en json
// con el trace_id pa poder saltar del log a la traza en jaeger
func Observe(service string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			ww := chimw.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(ww, r)

			// el patron de la ruta solo se conoce despues de que chi enruta
			route := "unknown"
			if rc := chi.RouteContext(r.Context()); rc != nil && rc.RoutePattern() != "" {
				route = rc.RoutePattern()
			}
			status := ww.Status()
			if status == 0 {
				status = http.StatusOK
			}
			elapsed := time.Since(start)

			httpRequests.WithLabelValues(service, r.Method, route, httpStatus(status)).Inc()
			httpDuration.WithLabelValues(service, r.Method, route).Observe(elapsed.Seconds())

			fields := []zap.Field{
				zap.String("method", r.Method),
				zap.String("path", r.URL.Path),
				zap.String("route", route),
				zap.Int("status", status),
				zap.Float64("duration_ms", float64(elapsed.Microseconds())/1000),
				zap.String("ip", r.RemoteAddr),
			}
			if sc := trace.SpanContextFromContext(r.Context()); sc.IsValid() {
				fields = append(fields, zap.String("trace_id", sc.TraceID().String()))
			}
			// quien se presento con certificado, es el audit de mtls
			if r.TLS != nil && len(r.TLS.PeerCertificates) > 0 {
				cert := r.TLS.PeerCertificates[0]
				fields = append(fields,
					zap.String("peer_cn", cert.Subject.CommonName),
					zap.String("peer_serial", cert.SerialNumber.Text(16)),
				)
			}
			zap.L().Info("peticion", fields...)
		})
	}
}

func httpStatus(code int) string {
	switch {
	case code >= 500:
		return "5xx"
	case code >= 400:
		return "4xx"
	case code >= 300:
		return "3xx"
	default:
		return "2xx"
	}
}
