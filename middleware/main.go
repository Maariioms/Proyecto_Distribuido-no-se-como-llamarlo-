package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"soc-mvp-distribuido/middleware/internal/obs"
)

// una fila de routes.json -> los paths que empiezan con Prefix le tocan al servicio Service de consul
// las instancias ya NO viven aqui y antes estaban en services.json
// ahora el middleware se las pregunta a consul y eso lo vuelve discovery dinamico
type routeEntry struct {
	Prefix  string `json:"prefix"`
	Service string `json:"service"`
}

// reparte las peticiones entre las instancias SANAS de UN servicio
// el contador es un solo numero -> atomic
// la lista de instancias la leen muchas peticiones a la vez y solo se cambia cada 5s -> RWMutex
type balancer struct {
	prefix  string
	service string

	mu        sync.RWMutex
	instances []*url.URL
	next      atomic.Uint64

	// con mtls cada servicio tiene su transport con el certificado del middleware
	// nil = http normal como siempre
	transport http.RoundTripper
}

func (b *balancer) setInstances(instances []*url.URL) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if len(b.instances) != len(instances) {
		log.Printf("discovery: %s ahora tiene %d instancia(s) sana(s)", b.service, len(instances))
	}
	b.instances = instances
}

// regresa la siguiente instancia con round-robin o nil si no hay ninguna sana
func (b *balancer) pick() *url.URL {
	b.mu.RLock()
	defer b.mu.RUnlock()

	if len(b.instances) == 0 {
		return nil
	}
	i := b.next.Add(1) - 1
	return b.instances[i%uint64(len(b.instances))]
}

// lo unico que nos importa de la respuesta de consul y el json ignora el resto
type consulEntry struct {
	Service struct {
		Address string `json:"Address"`
		Port    int    `json:"Port"`
	} `json:"Service"`
}

// le pregunta a consul "dame las instancias de este servicio que pasan su health check"
// el ?passing=true es lo que filtra a las caidas
func queryConsul(consulAddr, service string) ([]*url.URL, error) {
	reqURL := fmt.Sprintf("%s/v1/health/service/%s?passing=true", consulAddr, service)
	client := http.Client{Timeout: 3 * time.Second}

	resp, err := client.Get(reqURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("consul respondio %d", resp.StatusCode)
	}

	var entries []consulEntry
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		return nil, err
	}

	instances := make([]*url.URL, 0, len(entries))
	for _, e := range entries {
		u, err := url.Parse(fmt.Sprintf("http://%s:%d", e.Service.Address, e.Service.Port))
		if err != nil {
			continue
		}
		instances = append(instances, u)
	}
	return instances, nil
}

// descubrimiento por DNS pa kubernetes
// un Service headless regresa la IP de CADA pod en vez de una sola
// asi el balancer reparte entre los pods y no deja que kube-proxy escoja por nosotros
// con DISCOVERY=dns esto reemplaza a consul y el balancer es el mismo
func queryDNS(service, scheme, port string) ([]*url.URL, error) {
	ips, err := net.LookupHost(service)
	if err != nil {
		return nil, err
	}
	// ordenadas pa que el round-robin no cambie de orden en cada consulta
	sort.Strings(ips)

	instances := make([]*url.URL, 0, len(ips))
	for _, ip := range ips {
		u, err := url.Parse(fmt.Sprintf("%s://%s", scheme, net.JoinHostPort(ip, port)))
		if err != nil {
			continue
		}
		instances = append(instances, u)
	}
	return instances, nil
}

// DISCOVERY=dns usa el DNS de kubernetes y cualquier otro valor usa consul
func discoveryDNS() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("DISCOVERY")), "dns")
}

// a donde le pega el middleware en cada pod
// http en 8080 por defecto y con mtls es https en 8443
func backendScheme() string {
	if v := strings.TrimSpace(os.Getenv("BACKEND_SCHEME")); v != "" {
		return v
	}
	return "http"
}

func backendPort() string {
	if v := strings.TrimSpace(os.Getenv("BACKEND_PORT")); v != "" {
		return v
	}
	return "8080"
}

// actualiza la lista de instancias de cada servicio
// si consul no contesta se queda con la lista anterior y no deja todo vacio
func refreshAll(balancers []*balancer, consulAddr string) {
	for _, b := range balancers {
		var instances []*url.URL
		var err error
		if discoveryDNS() {
			instances, err = queryDNS(b.service, backendScheme(), backendPort())
		} else {
			instances, err = queryConsul(consulAddr, b.service)
		}
		if err != nil {
			log.Printf("discovery: no se pudo consultar %q, sigo con la lista anterior: %v", b.service, err)
			continue
		}
		b.setInstances(instances)
	}
}

// refresca una vez de inmediato y luego cada `interval` en una goroutine aparte
// mismo patron del ticker del generador de events
func startDiscoveryLoop(balancers []*balancer, consulAddr string, interval time.Duration) {
	refreshAll(balancers, consulAddr)

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for range ticker.C {
			refreshAll(balancers, consulAddr)
		}
	}()
}

// lee routes.json y arma un balancer por ruta que todavia no tiene instancias
// se llama UNA vez en main
func loadRoutes(path string) []*balancer {
	data, err := os.ReadFile(path)
	if err != nil {
		log.Fatalf("reading routes file: %v", err)
	}

	var routes []routeEntry
	if err := json.Unmarshal(data, &routes); err != nil {
		log.Fatalf("parsing routes file: %v", err)
	}

	// si hay TLS_CERT_DIR el middleware le habla a los backends con mtls
	// y si faltan los archivos se detiene en vez de caer a http plano
	tlsDir := strings.TrimSpace(os.Getenv("TLS_CERT_DIR"))

	balancers := make([]*balancer, 0, len(routes))
	for _, route := range routes {
		b := &balancer{prefix: route.Prefix, service: route.Service}
		if tlsDir != "" {
			t, err := newMTLSTransport(tlsDir, route.Service)
			if err != nil {
				log.Fatalf("mtls activado pero no se pudo cargar: %v", err)
			}
			b.transport = t
		}
		balancers = append(balancers, b)
	}
	if tlsDir != "" {
		log.Printf("mtls activo, el middleware se presenta con su certificado a cada backend")
	}
	return balancers
}

// decide a que servicio le toca la peticion mirando el prefijo del path
// regresa el primero que calce
func findBalancer(balancers []*balancer, path string) *balancer {
	for _, b := range balancers {
		if strings.HasPrefix(path, b.prefix) {
			return b
		}
	}
	return nil
}

func main() {
	shutdownObs := obs.Setup("middleware")
	defer shutdownObs(context.Background())

	routesPath := os.Getenv("ROUTES_FILE")
	if routesPath == "" {
		routesPath = "./routes.json"
	}

	consulAddr := os.Getenv("CONSUL_HTTP_ADDR")
	if consulAddr == "" {
		consulAddr = "http://consul:8500"
	}

	balancers := loadRoutes(routesPath)
	startDiscoveryLoop(balancers, consulAddr, 5*time.Second)
	// el log dice de donde salen las instancias, consul en compose y el DNS de los Services en kubernetes
	if discoveryDNS() {
		log.Printf("loaded %d routes from %s, discovery via DNS de kubernetes, backends en %s puerto %s", len(balancers), routesPath, backendScheme(), backendPort())
	} else {
		log.Printf("loaded %d routes from %s, discovery via %s", len(balancers), routesPath, consulAddr)
	}

	// ---- grpc ----
	// pa grpc busca en consul los servicios "*-grpc" que registra cada backend con RegisterGRPC
	// es el mismo balancer y el mismo loop de arriba
	// solo cambian los nombres que pregunta
	// en kubernetes el proxy grpc no se levanta, ahi solo va http
	if !discoveryDNS() {
		accountsGRPC := &balancer{service: "accounts-grpc"}
		eventsGRPC := &balancer{service: "events-grpc"}
		statusGRPC := &balancer{service: "status-grpc"}
		startDiscoveryLoop([]*balancer{accountsGRPC, eventsGRPC, statusGRPC}, consulAddr, 5*time.Second)

		grpcPort := os.Getenv("GRPC_PORT")
		if grpcPort == "" {
			grpcPort = "9001"
		}
		startGRPCProxy(grpcPort, accountsGRPC, eventsGRPC, statusGRPC)
	}

	r := chi.NewRouter()
	r.Use(obs.Observe("middleware"))
	r.Handle("/metrics", obs.MetricsHandler())

	r.Handle("/*", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b := findBalancer(balancers, req.URL.Path)
		if b == nil {
			http.Error(w, "no service registered for this path", http.StatusNotFound)
			return
		}

		instance := b.pick()
		if instance == nil {
			http.Error(w, "no healthy instance available for "+b.service, http.StatusServiceUnavailable)
			return
		}
		log.Printf("dispatching %s %s -> %s", req.Method, req.URL.Path, instance)

		proxy := httputil.NewSingleHostReverseProxy(instance)
		// el transport lleva el certificado si hay mtls y ademas propaga la traza
		proxy.Transport = obs.Transport(b.transport)
		proxy.ServeHTTP(w, req)
	}))

	port := os.Getenv("PORT")
	if port == "" {
		port = "9000"
	}

	log.Printf("middleware listening on :%s", port)
	if err := http.ListenAndServe(":"+port, obs.Wrap("middleware", r)); err != nil {
		log.Fatal(err)
	}
}
