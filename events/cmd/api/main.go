package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"

	eventsv1 "soc-mvp-distribuido/events/gen/eventspb/events/v1"
	"soc-mvp-distribuido/events/internal/consul"
	"soc-mvp-distribuido/events/internal/consumer"
	"soc-mvp-distribuido/events/internal/controller"
	"soc-mvp-distribuido/events/internal/db"
	"soc-mvp-distribuido/events/internal/grpcserver"
	"soc-mvp-distribuido/events/internal/kafkax"
	"soc-mvp-distribuido/events/internal/mtls"
	"soc-mvp-distribuido/events/internal/obs"
	"soc-mvp-distribuido/events/internal/repository"
)

func main() {
	// logs en json, metricas y trazas, lo primero pa que todo lo demas ya salga estructurado
	shutdownObs := obs.Setup("events")
	defer shutdownObs(context.Background())

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		dsn = "host=localhost user=soc password=soc dbname=soc_events port=5432 sslmode=disable"
	}

	gormDB, err := db.Connect(dsn)
	if err != nil {
		log.Fatalf("db connect: %v", err)
	}

	var eventRepo repository.EventRepository = repository.NewGormEventRepository(gormDB)

	// ---- kafka ----
	// si hay KAFKA_BROKERS el repo se envuelve pa publicar en events.created cada evento que guarda
	// y arranca el consumidor que lee accounts.activity
	// si no hay todo sigue como antes
	appCtx, stopApp := context.WithCancel(context.Background())
	defer stopApp()
	if brokers := os.Getenv("KAFKA_BROKERS"); brokers != "" {
		writer := kafkax.NewWriter(strings.Split(brokers, ","), kafkax.TopicEventsCreated)
		eventRepo = repository.NewPublishingRepository(eventRepo, writer)
		consumer.StartAccountsConsumer(appCtx, brokers, eventRepo)
	}

	eventController := controller.NewEventController(eventRepo)

	// cada cuanto inventa un evento el generador
	// con 3 replicas en kubernetes se pone 45s pa que entre todas salga uno cada 15s
	genEvery := 15 * time.Second
	if v, err := time.ParseDuration(os.Getenv("GENERATOR_INTERVAL")); err == nil && v > 0 {
		genEvery = v
	}
	controller.StartGenerator(eventRepo, genEvery)

	r := chi.NewRouter()
	r.Use(obs.Observe("events"))
	r.Use(corsMiddleware)
	r.Handle("/metrics", obs.MetricsHandler())

	r.Get("/health", controller.Health)
	r.Route("/api/events", func(r chi.Router) {
		r.Post("/", eventController.Create)
		r.Get("/", eventController.List)
		r.Get("/{id}", eventController.Get)
	})

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	// ---- grpc ----
	// ahora el servicio tiene DOS puertos -> el http de siempre en el 8080 y este grpc
	// los dos usan el mismo repositorio y solo cambia como llegan las peticiones
	// aqui es donde accounts nos avisa de los logins llamando a CreateEvent
	grpcPort := os.Getenv("GRPC_PORT")
	if grpcPort == "" {
		grpcPort = "50051"
	}
	lis, err := net.Listen("tcp", ":"+grpcPort)
	if err != nil {
		log.Fatalf("grpc listen: %v", err)
	}
	grpcSrv := grpcserver.New()
	eventsv1.RegisterEventServiceServer(grpcSrv, grpcserver.NewEventServer(eventRepo))
	go func() {
		log.Printf("[%s] grpc listening on :%s", os.Getenv("SERVICE_ID"), grpcPort)
		if err := grpcSrv.Serve(lis); err != nil {
			log.Fatalf("grpc serve: %v", err)
		}
	}()

	// consul le pega a /health por http y al health de grpc cada 5s pa ver si seguimos vivos
	// son dos registros -> events y events-grpc
	if err := consul.Register("/health"); err != nil {
		log.Printf("WARNING: %v", err)
	}
	if err := consul.RegisterGRPC(); err != nil {
		log.Printf("WARNING: %v", err)
	}

	srv := &http.Server{Addr: ":" + port, Handler: obs.Wrap("events", r)}

	// con TLS_CERT_DIR la API sale por el 8443 exigiendo certificado de cliente
	// y se deja un puerto de operaciones 9100 SIN TLS solo pa probes y metricas
	// kubelet no tiene certificado cliente asi que no podria revisar el puerto 8443
	// si TLS_CERT_DIR esta puesto y faltan archivos el servicio se detiene y no cae a http plano
	tlsDir := mtls.Dir()
	if tlsDir != "" {
		tlsCfg, err := mtls.ServerConfig(tlsDir)
		if err != nil {
			log.Fatalf("mtls activado pero no se pudo cargar: %v", err)
		}

		ops := chi.NewRouter()
		ops.Handle("/metrics", obs.MetricsHandler())
		ops.Get("/health", controller.Health)
		go func() {
			log.Printf("[%s] operaciones sin TLS en :9100", os.Getenv("SERVICE_ID"))
			if err := http.ListenAndServe(":9100", ops); err != nil {
				log.Fatalf("puerto de operaciones: %v", err)
			}
		}()

		// solo el middleware puede hablarle a la API
		srv = &http.Server{
			Addr:      ":8443",
			Handler:   obs.Wrap("events", mtls.RequireCN("middleware")(r)),
			TLSConfig: tlsCfg,
			ErrorLog:  mtls.ErrorLogger(),
		}
	}

	// docker manda SIGTERM con "docker stop"
	// al recibirlo nos damos de baja de consul y apagamos los dos servidores sin cortar nada
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		// cancela el ctx y el consumidor de kafka termina
		stopApp()
		consul.Deregister()
		grpcSrv.GracefulStop()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(ctx)
	}()

	log.Printf("[%s] listening on :%s", os.Getenv("SERVICE_ID"), port)
	var serveErr error
	if tlsDir != "" {
		log.Printf("[%s] mTLS escuchando en %s", os.Getenv("SERVICE_ID"), srv.Addr)
		serveErr = srv.ListenAndServeTLS("", "")
	} else {
		serveErr = srv.ListenAndServe()
	}
	if serveErr != nil && serveErr != http.ErrServerClosed {
		log.Fatal(serveErr)
	}
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}
