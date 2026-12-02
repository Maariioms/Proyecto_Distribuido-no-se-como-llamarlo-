package main

import (
	"context"
	"database/sql"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	_ "github.com/mattn/go-sqlite3"

	statusv1 "soc-mvp-distribuido/status/gen/statuspb/status/v1"
	"soc-mvp-distribuido/status/internal/consul"
	"soc-mvp-distribuido/status/internal/consumer"
	"soc-mvp-distribuido/status/internal/controller"
	"soc-mvp-distribuido/status/internal/grpcserver"
	"soc-mvp-distribuido/status/internal/mtls"
	"soc-mvp-distribuido/status/internal/obs"
)

func main() {
	// logs en json, metricas y trazas, lo primero pa que todo lo demas ya salga estructurado
	shutdownObs := obs.Setup("status")
	defer shutdownObs(context.Background())

	dbPath := os.Getenv("SQLITE_PATH")
	if dbPath == "" {
		dbPath = "./status.db"
	}

	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		log.Fatalf("opening sqlite: %v", err)
	}
	defer db.Close()

	if err := controller.InitTracker(db); err != nil {
		log.Fatalf("init tracker: %v", err)
	}

	// ---- kafka ----
	// si hay KAFKA_BROKERS arranca el consumidor que cuenta los eventos que va guardando events
	appCtx, stopApp := context.WithCancel(context.Background())
	defer stopApp()
	if brokers := os.Getenv("KAFKA_BROKERS"); brokers != "" {
		consumer.StartEventsConsumer(appCtx, brokers)
	}

	r := chi.NewRouter()
	r.Use(obs.Observe("status"))
	r.Use(corsMiddleware)
	r.Handle("/metrics", obs.MetricsHandler())

	r.Get("/health", controller.Status)
	r.Get("/heartbeat", controller.Heartbeat)

	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	// ---- grpc ----
	// ahora el servicio tiene DOS puertos -> el http de siempre en el 8080 y este grpc
	// los dos usan el mismo Tracker que es el Singleton y solo cambia como llegan las peticiones
	grpcPort := os.Getenv("GRPC_PORT")
	if grpcPort == "" {
		grpcPort = "50051"
	}
	lis, err := net.Listen("tcp", ":"+grpcPort)
	if err != nil {
		log.Fatalf("grpc listen: %v", err)
	}
	grpcSrv := grpcserver.New()
	statusv1.RegisterStatusServiceServer(grpcSrv, grpcserver.NewStatusServer())
	go func() {
		log.Printf("[%s] grpc listening on :%s", os.Getenv("SERVICE_ID"), grpcPort)
		if err := grpcSrv.Serve(lis); err != nil {
			log.Fatalf("grpc serve: %v", err)
		}
	}()

	// consul revisa /heartbeat y no /health cada 5s por http y el health de grpc por el otro puerto
	// son dos registros -> status y status-grpc
	if err := consul.Register("/heartbeat"); err != nil {
		log.Printf("WARNING: %v", err)
	}
	if err := consul.RegisterGRPC(); err != nil {
		log.Printf("WARNING: %v", err)
	}

	srv := &http.Server{Addr: ":" + port, Handler: obs.Wrap("status", r)}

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
		ops.Get("/heartbeat", controller.Heartbeat)
		go func() {
			log.Printf("[%s] operaciones sin TLS en :9100", os.Getenv("SERVICE_ID"))
			if err := http.ListenAndServe(":9100", ops); err != nil {
				log.Fatalf("puerto de operaciones: %v", err)
			}
		}()

		// solo el middleware puede hablarle a la API
		srv = &http.Server{
			Addr:      ":8443",
			Handler:   obs.Wrap("status", mtls.RequireCN("middleware")(r)),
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
