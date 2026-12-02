# XSIAM-sito

Mini SIEM con temática de centro de operaciones de seguridad. Recibe eventos, los guarda, los muestra en un tablero en vivo y reparte el trabajo entre microservicios que corren en Kubernetes. Proyecto de la materia de Sistemas Distribuidos.

| | |
|---|---|
| **Autor** | Mario Jesús Morales Santiago, matrícula 0261313 |
| **Materia** | Sistemas Distribuidos |
| **Estado** | Entrega final, corre en Kubernetes y en Docker Compose |

## Contenido

1. [Qué es](#1-qué-es)
2. [Arquitectura](#2-arquitectura)
3. [Módulos](#3-módulos)
4. [Tecnologías](#4-tecnologías)
5. [Dos modos de despliegue](#5-dos-modos-de-despliegue)
6. [Cómo correrlo](#6-cómo-correrlo)
7. [Seguridad](#7-seguridad)
8. [Observabilidad](#8-observabilidad)
9. [Estructura del repositorio](#9-estructura-del-repositorio)
10. [Pruebas](#10-pruebas)
11. [Limitaciones y trabajo futuro](#11-limitaciones-y-trabajo-futuro)
12. [Evidencia por etapa](#12-evidencia-por-etapa)

---

## 1. Qué es

Un SIEM junta eventos de seguridad de distintas fuentes, los guarda y le deja a un analista verlos y reaccionar. XSIAM-sito es una versión chica de eso, pensada para practicar cómo se arma un sistema distribuido.

La idea central es que **no es un programa grande sino varios programas chicos que se hablan entre sí**, y que si uno se cae los demás siguen funcionando.

Lo que tiene:

-   **3 microservicios** en Go, `accounts`, `events` y `status`, con **3 réplicas cada uno** en Kubernetes
-   Un **balanceador de carga** propio, el `middleware`, que reparte entre las réplicas
-   Un **tablero en vivo** en Next.js con eventos, filtros, avisos de eventos graves y detalle
-   **Mensajería asíncrona** con Apache Kafka entre los servicios
-   **mTLS** entre el balanceador y los servicios
-   **Observabilidad completa** con logs, métricas y trazas
-   Dos formas de correrlo, **Kubernetes** y **Docker Compose**

## 2. Arquitectura

```mermaid
flowchart TB
    user(["Analista"])

    subgraph k8s["Namespace xsiam · minikube"]
        direction TB

        subgraph edge["Entrada"]
            fe["frontend<br/>Next.js :3000"]
            mw["middleware<br/>balanceador :9000<br/>cliente mTLS"]
        end

        subgraph svc["Microservicios · 3 réplicas cada uno"]
            acc["accounts<br/>usuarios y login"]
            ev["events<br/>eventos de seguridad"]
            st["status<br/>salud y contadores"]
        end

        subgraph data["Datos y mensajería"]
            kafka[("Kafka<br/>accounts.activity<br/>events.created")]
            pg[("PostgreSQL")]
        end

        subgraph obs["Observabilidad"]
            prom["Prometheus :9090"]
            jaeger["Jaeger :16686"]
        end
    end

    user --> fe
    user --> mw
    mw -->|"mTLS :8443"| acc
    mw -->|"mTLS :8443"| ev
    mw -->|"mTLS :8443"| st
    acc --> pg
    ev --> pg
    acc -->|"publica"| kafka
    kafka -->|"lee"| ev
    ev -->|"publica"| kafka
    kafka -->|"lee"| st
    svc -.->|"/metrics :9100"| prom
    svc -.->|"trazas OTLP :4318"| jaeger
```

Hay **dos formas de comunicarse** y conviene distinguirlas:

| Forma | Quiénes | Cómo es |
|---|---|---|
| **Directa**, se espera la respuesta | Navegador con middleware, y middleware con los servicios | Se pide y se espera. Va con mTLS entre el middleware y los servicios |
| **Por mensajes**, no se espera | accounts con events, y events con status | Se deja el mensaje en Kafka y se sigue. Los servicios no se conocen entre sí |

Un inicio de sesión de punta a punta:

```mermaid
sequenceDiagram
    autonumber
    actor A as Analista
    participant MW as Middleware
    participant AC as accounts
    participant PG as PostgreSQL
    participant KF as Kafka
    participant EV as events
    participant ST as status

    A->>MW: POST /api/accounts/login
    MW->>AC: Reenvía por mTLS al puerto 8443
    AC->>PG: Busca el usuario y valida la contraseña
    PG-->>AC: Resultado
    AC-->>MW: 200 o 401
    MW-->>A: Respuesta
    AC--)KF: login_success o login_failed en accounts.activity
    KF--)EV: Entrega el mensaje
    EV->>PG: Guarda el evento
    EV--)KF: Aviso en events.created
    KF--)ST: Entrega el aviso
    ST->>ST: Suma al contador por severidad
    A->>MW: GET /api/events cada 3 segundos
    MW-->>A: Lista con el evento nuevo
```

Si `events` está apagado cuando alguien hace login, el login responde igual. Los mensajes esperan en Kafka y se guardan cuando `events` vuelve.

## 3. Módulos

| Módulo | Qué hace | Habla con |
|---|---|---|
| **frontend** | El tablero. Consulta cada 3 segundos y pinta eventos, contadores y avisos | Middleware |
| **middleware** | Recibe cada petición, elige una réplica sana del servicio que toca y la reparte por turnos | Frontend y los 3 servicios |
| **accounts** | Registra usuarios y valida el login. Avisa en Kafka cada registro y login | PostgreSQL y Kafka |
| **events** | Guarda y lista eventos. Lee los avisos de accounts, inventa eventos simulados y anuncia cada evento guardado | Kafka y PostgreSQL |
| **status** | Salud del sistema. Cuenta los eventos nuevos que le avisan por Kafka | Kafka y SQLite propio |
| **Kafka** | Buzón de mensajes entre servicios. Desacopla al que manda del que recibe | accounts, events y status |
| **PostgreSQL** | Guarda usuarios y eventos | accounts y events |
| **Prometheus** | Lee las métricas de cada pod | Todos los pods |
| **Jaeger** | Guarda y dibuja las trazas | Todos los servicios |

`accounts` y `events` siguen el patrón **controller, repositorio y modelo**, así que el controller no sabe si los datos vienen de PostgreSQL. `status` usa un Singleton, el `Tracker`. El aviso a otros servicios va por una interfaz, `Publisher`, que primero se implementó con gRPC y ahora con Kafka sin tocar el controller.

## 4. Tecnologías

| Capa | Tecnología |
|---|---|
| Servicios | Go 1.22, chi, GORM |
| Frontend | Next.js 16, React 19, Tailwind |
| Datos | PostgreSQL 16, SQLite |
| Mensajería | Apache Kafka 3.8 en modo KRaft, cliente segmentio/kafka-go |
| Contenedores | Docker, Docker Compose |
| Orquestación | Kubernetes sobre minikube |
| Descubrimiento | DNS de Kubernetes, o Consul en Docker Compose |
| Seguridad | TLS 1.3, certificados con openssl |
| Logs | Zap en JSON |
| Métricas | Prometheus |
| Trazas | OpenTelemetry y Jaeger |
| Otros protocolos | gRPC y Protocol Buffers, solo en Docker Compose |

## 5. Dos modos de despliegue

El proyecto creció por etapas y las dos formas de correrlo siguen funcionando.

| | Docker Compose | Kubernetes |
|---|---|---|
| Réplicas | 1 por servicio | **3 por microservicio** |
| Descubrimiento | Consul | DNS de los Services |
| Balanceo | Middleware y Nginx | Middleware |
| Entre servicios y middleware | Sin cifrar | **mTLS** |
| gRPC | Sí | No entra |
| Observabilidad | Logs de Docker | Logs JSON, métricas y trazas |
| Reemplazo de un servicio caído | Manual | Automático |

```mermaid
flowchart LR
    cli(["Cliente"]) --> ng["nginx :8000"]
    cli --> mw["middleware<br/>:9000 http · :9001 gRPC"]
    ng --> svc["accounts · events · status"]
    mw --> svc
    mw -->|"pregunta quién está vivo"| consul["Consul :8500"]
    svc -. "se registran" .-> consul
    svc --> kafka[("Kafka")]
    svc --> pg[("PostgreSQL")]
```

*Modo Docker Compose. En Kubernetes desaparecen Nginx y Consul porque el DNS de los Services ya cumple esa función.*

## 6. Cómo correrlo

### Con Kubernetes, la entrega final

Hace falta Docker Desktop y minikube. Un solo comando construye las imágenes, las carga, genera los certificados y despliega:

```powershell
.\scripts\k8s-up.ps1
kubectl get pods -n xsiam
```

| Qué | Dirección |
|---|---|
| Tablero | `http://localhost:3000` |
| Middleware | `http://localhost:9000` |
| Prometheus | `http://localhost:9090` |
| Jaeger | `http://localhost:16686` |

El script registra el usuario `analista.demo` con contraseña `demo1234` para entrar al tablero.

| Comando | Para qué |
|---|---|
| `.\scripts\k8s-up.ps1 -SkipBuild` | Volver a abrir los accesos sin reconstruir imágenes |
| `.\scripts\k8s-up.ps1 -Down` | Borrar el namespace. Se pierden usuarios y eventos |
| `.\scripts\k8s-demo.ps1 -Pause` | La demo completa, un paso a la vez |
| `.\scripts\simulate.ps1 -Mode normal` | Generar tráfico para ver el tablero moverse |
| `minikube stop` | Apagar el clúster y liberar memoria |

### Con Docker Compose

```bash
docker compose up -d --build
```

| Qué | Dirección |
|---|---|
| Tablero | `http://localhost:3000` |
| Middleware, http | `http://localhost:9000` |
| Middleware, gRPC | `localhost:9001` |
| Nginx | `http://localhost:8000` |
| Consul | `http://localhost:8500` |

## 7. Seguridad

El **mTLS** protege las llamadas directas, del middleware a cada servicio.

-   El middleware se conecta por HTTPS al puerto `8443` y presenta un certificado de cliente
-   Los servicios exigen un certificado firmado por la CA del proyecto, usan TLS 1.3 como mínimo y **solo aceptan la identidad `middleware`**
-   Los certificados los genera `k8s/certs.sh` con openssl y viven en Secrets de Kubernetes
-   Si faltan los certificados el servicio **se detiene**, no cae a HTTP en silencio
-   El puerto `9100` va sin TLS y solo sirve salud y métricas, porque `kubelet` y Prometheus no tienen certificado de cliente

```mermaid
flowchart LR
    ca["CA del proyecto<br/>ca.crt"]
    ca -->|"firma"| c1["Certificado cliente<br/>CN = middleware<br/>clientAuth"]
    ca -->|"firma"| s1["Certificados de servidor<br/>accounts · events · status<br/>serverAuth"]
    c1 --> mw["middleware"]
    s1 --> sv["servicios :8443"]
    mw ==>|"mTLS · TLS 1.3"| sv
    sv -->|"verifican CA e identidad"| mw
```

| Conexión | Protección |
|---|---|
| Middleware con los servicios | **mTLS** |
| Servicios con Kafka | Sin cifrar |
| Servicios con PostgreSQL | Sin cifrar |
| Navegador con tablero y middleware | Sin cifrar, por `localhost` |

## 8. Observabilidad

Tres cosas que contestan tres preguntas distintas, y se unen con el `trace_id`:

| Pilar | Pregunta | Herramienta | Dónde se ve |
|---|---|---|---|
| **Logs** | ¿Qué pasó exactamente? | Zap, JSON | `kubectl logs -n xsiam <pod>` |
| **Métricas** | ¿Cuántas veces y qué tan rápido? | Prometheus | `http://localhost:9090` |
| **Trazas** | ¿Por dónde pasó una petición y dónde tardó? | OpenTelemetry y Jaeger | `http://localhost:16686` |

Cada línea de log trae el `trace_id`. Se copia en Jaeger y abre la traza de esa petición.

Métricas propias: `http_requests_total`, `http_request_duration_seconds`, `logins_total`, `events_created_total`, `kafka_messages_total` y `mtls_handshake_failures_total`. Todo vive en `internal/obs`, el mismo paquete en los cuatro servicios.

## 9. Estructura del repositorio

```
.
├── backend/          servicio accounts
├── events/           servicio events
├── status/           servicio status
├── middleware/       balanceador de carga
├── nginx-gateway/    gateway alternativo, solo en Docker Compose
├── src/              frontend en Next.js
├── proto/            contratos gRPC
├── k8s/              manifiestos de Kubernetes y certs.sh
├── scripts/          k8s-up, k8s-demo y simulate
├── docker-compose.yml
└── plan.md           plan y estado de la entrega final
```

Los servicios de Go comparten la forma básica: `cmd/api` con el arranque, `internal/controller` y los paquetes transversales `consul`, `kafkax`, `mtls` y `obs`, que son el mismo archivo en cada servicio.

## 10. Pruebas

| Qué se probó | Resultado |
|---|---|
| 9 pods de los 3 microservicios en `Running` | 9 de 9 |
| Reparto del middleware entre las 3 réplicas | Contestan por turnos |
| mTLS sin certificado | Rechazado, `certificate required` |
| mTLS con el certificado del middleware | Responde |
| mTLS con el certificado de otra identidad | Rechazado, `bad certificate` |
| Tests automáticos de la PKI en Go | 6 de 6 |
| Login por el middleware | 200 con contraseña correcta y 401 con incorrecta |
| Eventos por Kafka | Llegan y se guardan |
| Borrar un pod mientras se hacen logins | Las 6 peticiones siguientes dan 200 |
| Destinos de Prometheus | 10 de 10 arriba |
| Trazas | Los 4 servicios mandan, y un login cruza middleware y accounts |

El detalle con las salidas reales está en la sección [Evidencia por etapa](#12-evidencia-por-etapa).

## 11. Limitaciones y trabajo futuro

-   La traza **se corta en Kafka**, el encabezado `traceparent` no viaja dentro de los mensajes
-   El mTLS cubre solo al middleware con los servicios, no a Kafka ni a PostgreSQL
-   No hay revocación ni rotación de certificados, duran 365 días
-   Kafka es un solo nodo y guarda en un volumen temporal
-   La entrega es **al menos una vez**, así que un evento puede duplicarse
-   El consumidor guarda la hora en que procesa y no la hora real del evento
-   El middleware es una sola réplica
-   El middleware responde 200 con el cuerpo de un error si el cliente manda `Expect: 100-continue`, como hace PowerShell 5.1. Los navegadores no lo mandan
-   Todo corre en una sola máquina con minikube, no en máquinas distintas

## 12. Evidencia por etapa

Cada etapa del proyecto dejó pruebas con salidas reales. Se conservan aquí tal como se hicieron.

### 12.1 Nginx

El contenedor `nginx-gateway/` es la imagen `nginx:alpine` con un `nginx.conf`, y escucha en el puerto `8000`.
Va entre el frontend y los backends, en paralelo al middleware en Go del puerto `9000`.

Los dos son reverse proxies. La diferencia es que en Nginx las direcciones de los backends estan escritas a mano en el archivo, y el middleware las descubre por Consul o por DNS.

```
cliente -> nginx-gateway (:8000) -> accounts / events / status
cliente -> middleware Go (:9000) -> accounts / events / status
```

-   Un bloque `upstream` por servicio -> `accounts_pool` `events_pool` y `status_pool`. Cada uno con `max_fails=3 fail_timeout=30s` que es health check pasivo
-   Un `location` por prefijo -> `/api/accounts` `/api/events` y `/health`
-   `GET /nginx-gateway-heartbeat` responde "nginx gateway alive"
-   Pa balancear solo se agregan mas lineas `server` dentro del `upstream` y por default es round-robin

Probar:

```bash
docker compose up --build
curl localhost:8000/nginx-gateway-heartbeat
curl localhost:8000/api/events
curl localhost:8000/health
```

### 12.2 gRPC y protobuf

-   Cada backend ahora tiene DOS puertos -> el http de siempre en el `8080` y uno grpc en el `50051`
-   Los dos usan el mismo repositorio y solo cambia como llegan las peticiones
-   El middleware abre su propio puerto grpc `9001` y reenvia a los backends

```
grpcurl / cliente -> middleware (:9001) -> accounts / events / status   LB <-> servicios
accounts --gRPC--> events                                                servicio <-> servicio
frontend / curl   -> middleware (:9000) -> http igual que antes
```

#### Como esta armado

-   `proto/<servicio>/v1/<servicio>.proto` -> los contratos `accounts.v1` `events.v1` y `status.v1`. Solo rpc unarios osea una peticion y una respuesta
-   `*/gen/` -> codigo generado con `protoc`. Ya esta commiteado asi que no hace falta instalar nada. Pa regenerarlo es `make proto` o `sh proto.sh` y corre todo dentro de docker
-   `*/internal/grpcserver/` -> el "controller" de grpc de cada backend. Tambien registra el health de grpc que usa consul y reflection que usa `grpcurl` pa no necesitar el `.proto`
-   `backend/internal/events/publisher.go` -> accounts le avisa a events cuando hay login o registro. Es una interfaz `Publisher` asi luego se cambia grpc por kafka sin tocar el controller. Si events esta caido el login sigue funcionando
-   `middleware/grpcproxy.go` -> el proxy grpc. Elige una instancia sana con round-robin y hace la misma llamada al backend
-   Consul -> cada backend se registra dos veces, `<nombre>` pa http y `<nombre>-grpc` con check tipo `GRPC`. El middleware busca los `*-grpc`

| Puerto host | Que es |
|---|---|
| `50051` `50052` `50053` | grpc directo de accounts, events y status |
| `9001` | grpc del middleware que es el load balancer |

#### Probar con grpcurl

No hace falta instalarlo. Se corre con docker dentro de la red del compose:

```bash
docker compose up -d --build
alias grpcurl='docker run --rm --network distribuido_default fullstorydev/grpcurl -plaintext'
```

Si ya lo tienes instalado queda como `grpcurl -plaintext localhost:50052 list`.

**1. Reflection, describe y health directo a los servicios**

```
$ grpcurl events:50051 list
events.v1.EventService
grpc.health.v1.Health
grpc.reflection.v1.ServerReflection
grpc.reflection.v1alpha.ServerReflection

$ grpcurl events:50051 describe events.v1.EventService
service EventService {
  rpc CreateEvent ( .events.v1.CreateEventRequest ) returns ( .events.v1.CreateEventResponse );
  rpc GetEvent ( .events.v1.GetEventRequest ) returns ( .events.v1.GetEventResponse );
  rpc ListEvents ( .events.v1.ListEventsRequest ) returns ( .events.v1.ListEventsResponse );
}

$ grpcurl accounts:50051 grpc.health.v1.Health/Check
{ "status": "SERVING" }

$ grpcurl status:50051 status.v1.StatusService/GetStatus
{ "status": "ok", "serviceId": "status-1", "uptime": "36s", "checksDone": "1" }
```

**2. Cuentas y codigos de error**

Equivalencias con http -> `AlreadyExists` es 409, `Unauthenticated` es 401, `InvalidArgument` es 400, `NotFound` es 404 y `Unavailable` es 503

```
$ grpcurl -d '{"username":"grpc.demo","password":"demo1234"}' accounts:50051 accounts.v1.AccountService/Register
{ "account": { "id": "4", "username": "grpc.demo", "createdAt": "2026-10-19T00:59:01.273259516Z" } }

# mismo usuario otra vez
ERROR: Code: AlreadyExists   Message: username already taken

# password de menos de 6 caracteres
ERROR: Code: InvalidArgument   Message: username is required and password must be at least 6 characters

$ grpcurl -d '{"username":"grpc.demo","password":"mala"}' accounts:50051 accounts.v1.AccountService/Login
ERROR: Code: Unauthenticated   Message: invalid username or password
```

**3. Eventos**

```
$ grpcurl -d '{"type":"prueba_grpcurl","severity":"high"}' events:50051 events.v1.EventService/CreateEvent
{ "event": { "id": "2354", "type": "prueba_grpcurl", "severity": "high", "createdAt": "2026-10-19T01:00:41.569472038Z" } }

$ grpcurl -d '{"id":99999}' events:50051 events.v1.EventService/GetEvent
ERROR: Code: NotFound   Message: event not found

$ grpcurl -d '{}' events:50051 events.v1.EventService/CreateEvent
ERROR: Code: InvalidArgument   Message: type and severity are required
```

**4. Comunicacion entre servicios, accounts -> events**

Hacer login en accounts por grpc o por http crea un evento en events

```
$ grpcurl -d '{"username":"grpc.demo","password":"demo1234"}' accounts:50051 accounts.v1.AccountService/Login   # grpc
$ grpcurl -d '{"username":"grpc.demo","password":"mala"}'     accounts:50051 accounts.v1.AccountService/Login   # grpc y falla
$ curl -X POST localhost:9000/api/accounts/login -H "Content-Type: application/json" -d '{"username":"grpc.demo","password":"demo1234"}'   # http

$ grpcurl events:50051 events.v1.EventService/ListEvents   # filtrado a los login_*
{"id":"2359","type":"login_success","severity":"low", ...}   # el del http
{"id":"2358","type":"login_failed","severity":"medium", ...} # el del password malo
{"id":"2357","type":"login_success","severity":"low", ...}   # el del grpc
```

**5. Load balancer, middleware `:9001`**

Las mismas llamadas pero pasando por el LB

```
$ grpcurl middleware:9001 list
accounts.v1.AccountService
events.v1.EventService
grpc.reflection.v1.ServerReflection
grpc.reflection.v1alpha.ServerReflection
status.v1.StatusService

$ grpcurl middleware:9001 status.v1.StatusService/GetStatus
{ "status": "ok", "serviceId": "status-1", "uptime": "3m10s", "checksDone": "2" }

$ grpcurl -d '{"id":99999}' middleware:9001 events.v1.EventService/GetEvent
ERROR: Code: NotFound   Message: event not found      # el error del backend pasa tal cual
```

Logs del middleware con `docker compose logs middleware`:

```
grpc dispatching status.v1.StatusService/GetStatus -> status:50051
grpc dispatching accounts.v1.AccountService/Login -> accounts:50051
grpc dispatching events.v1.EventService/CreateEvent -> events:50051
```

**6. Round-robin del LB con 2 instancias**

Se levanto una segunda instancia de events, `events-2`, temporal. Se registro sola en consul como `events-2-grpc`. Se hicieron 6 llamadas `GetEvent` por el LB y reparte alternando:

```
grpc dispatching events.v1.EventService/GetEvent -> events:50051
grpc dispatching events.v1.EventService/GetEvent -> events-2:50051
grpc dispatching events.v1.EventService/GetEvent -> events:50051
grpc dispatching events.v1.EventService/GetEvent -> events-2:50051
grpc dispatching events.v1.EventService/GetEvent -> events:50051
grpc dispatching events.v1.EventService/GetEvent -> events-2:50051
```

**7. Falla de un servicio con `docker compose stop events`**

```
$ grpcurl -d '{"id":1}' middleware:9001 events.v1.EventService/GetEvent
ERROR: Code: Unavailable   Message: no hay instancias sanas de events-grpc

$ grpcurl -d '{"username":"grpc.demo","password":"demo1234"}' middleware:9001 accounts.v1.AccountService/Login
{ "account": { "id": "4", "username": "grpc.demo", ... } }     # el login sigue funcionando

# en los logs de accounts:
no se pudo avisar a events (login_success): rpc error: code = Unavailable ...
```

#### Nota

Pa que `Register` regresara `AlreadyExists` y el http un 409 hubo que activar `TranslateError: true` en `backend/internal/db/db.go`. Sin eso gorm no convertia el error del username repetido y salia un 500.

### 12.3 Kafka

-   Cola de mensajeria asincrona entre los backends con `apache/kafka:3.8.0` en modo KRaft osea sin zookeeper, un solo nodo que es broker y controller
-   Mismo esquema del `kafka_example` del profe -> `segmentio/kafka-go` y un helper `kafkax` con `EnsureTopic` `NewWriter` `Consume` y `processWithRetry`
-   Antes accounts le avisaba a events por grpc y si events estaba caido el aviso se perdia. Ahora accounts deja el mensaje en la cola y events lo lee cuando puede

```
accounts --> [accounts.activity] --> events --> [events.created] --> status
                     |
                     +--> [accounts.activity.dlq]   los que fallan 3 veces
```

#### Topicos y quien los usa

| Topico | Productor | Consumidor, group | Pa que |
|---|---|---|---|
| `accounts.activity` | accounts | events, `events-writer` | `account_created` `login_success` `login_failed` y events los guarda en postgres |
| `events.created` | events | status, `status-counter` | cada evento guardado avisa y status los cuenta |
| `accounts.activity.dlq` | events | nadie | mensajes que fallaron todos los intentos |

-   3 particiones por topico y replication 1 pq es un solo broker
-   Mensaje json `{type, severity, at}` y la key es el `type` pa que el mismo tipo caiga en la misma particion y se mantenga el orden
-   Cada group tiene su propia copia de los mensajes. Si despues otro servicio se une con otro group tambien recibe todo

#### Como esta armado

-   `*/internal/kafkax/` -> el helper, igual en backend events y status como `consul.go`. `topics.go` tiene los nombres de topicos y groups
-   `backend/internal/events/kafka_publisher.go` -> implementa la interfaz `Publisher` que ya existia. Por eso el controller de accounts no cambio. Si hay `KAFKA_BROKERS` usa kafka, si no cae a grpc y si no hay nada usa `Noop`
-   `events/internal/consumer/` -> lee `accounts.activity` y llama `repo.Create`
-   `events/internal/repository/publishing_repository.go` -> envuelve al repo y despues de guardar publica en `events.created`. Asi el generador el http y el grpc tambien avisan sin saber de kafka
-   `status/internal/consumer/` -> lee `events.created` y sube contadores en el Tracker. Se ven en `events_seen` y `events_by_severity` del `/health`
-   El offset se confirma hasta que el handler termina bien. Es at-least-once y si el servicio se cae a la mitad el mensaje puede llegar dos veces. Un id unico por evento lo arreglaria pero cambia el esquema y no se hizo
-   Docker -> el servicio `kafka` tiene dos puertas. `kafka:9092` pa los contenedores y `localhost:29092` pa tu compu

#### Probar

```bash
docker compose up -d --build
```

**1. Topicos creados**

```
$ docker exec kafka /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --list
__consumer_offsets
accounts.activity
accounts.activity.dlq
events.created

$ docker exec kafka /opt/kafka/bin/kafka-topics.sh --bootstrap-server localhost:9092 --describe --topic accounts.activity
Topic: accounts.activity   PartitionCount: 3   ReplicationFactor: 1
	Partition: 0   Leader: 1   Replicas: 1   Isr: 1
	Partition: 1   Leader: 1   Replicas: 1   Isr: 1
	Partition: 2   Leader: 1   Replicas: 1   Isr: 1
```

**2. Registro y logins por el middleware, y mensajes crudos en la cola**

```
$ curl -X POST localhost:9000/api/accounts/register -H "Content-Type: application/json" -d '{"username":"kafka.demo","password":"demo1234"}'
$ curl -X POST localhost:9000/api/accounts/login ... "demo1234"    # bien
$ curl -X POST localhost:9000/api/accounts/login ... "mala"        # falla

$ docker exec kafka /opt/kafka/bin/kafka-console-consumer.sh --bootstrap-server localhost:9092 --topic accounts.activity --from-beginning --property print.key=true
login_success    {"type":"login_success","severity":"low","at":"2026-10-24T00:32:56.116023281Z"}
account_created  {"type":"account_created","severity":"low","at":"2026-10-24T00:32:55.882862288Z"}
login_failed     {"type":"login_failed","severity":"medium","at":"2026-10-24T00:32:56.326313271Z"}
```

Logs de events con `docker compose logs events`:

```
kafka: accounts.activity partition=2 offset=0 -> evento account_created guardado
kafka: accounts.activity partition=0 offset=0 -> evento login_success guardado
kafka: accounts.activity partition=1 offset=0 -> evento login_failed guardado
```

Y `GET /api/events` ya los muestra como `account_created` `login_success` y `login_failed`. Notar que cada tipo cayo en una particion distinta por la key.

**3. Status cuenta lo que pasa por `events.created`**

```
$ curl localhost:9000/health
{"checks_done":1,"events_by_severity":{"low":2,"medium":2},"events_seen":4,"service_id":"status-1","status":"ok","uptime":"29s"}
```

Sube solo con el generador de events cada 15s.

**4. Lo asincrono, events caido**

Esto es lo que grpc no podia. Se para events, se hacen 3 logins y siguen respondiendo 200. Los mensajes esperan en la cola, el `LAG` del group es lo que falta por leer:

```
$ docker compose stop events
$ curl ... /login    # x3
login 200
login 200
login 200

$ docker exec kafka /opt/kafka/bin/kafka-consumer-groups.sh --bootstrap-server localhost:9092 --describe --group events-writer
GROUP          TOPIC              PARTITION  CURRENT-OFFSET  LOG-END-OFFSET  LAG
events-writer  accounts.activity  0          1               4               3
events-writer  accounts.activity  1          1               1               0
events-writer  accounts.activity  2          1               1               0

$ docker compose start events
kafka: accounts.activity partition=0 offset=1 -> evento login_success guardado
kafka: accounts.activity partition=0 offset=2 -> evento login_success guardado
kafka: accounts.activity partition=0 offset=3 -> evento login_success guardado
```

Los 3 eventos aparecieron al volver y no se perdio ninguno.

#### Nota

-   La DLQ se crea pero no se probo forzando un fallo. Solo se usa si un mensaje falla 3 intentos seguidos
-   El grpc de accounts a events sigue en el codigo como fallback. En el compose esta comentado `EVENTS_GRPC_ADDR` pa que de verdad use kafka

### 12.4 Kubernetes, mTLS y observabilidad

Entrega final. Todo el proyecto corre en un cluster de Kubernetes con minikube dentro del namespace `xsiam`. El modo `docker compose` sigue funcionando igual que antes.

-   Los 3 microservicios `accounts` `events` y `status` son un `Deployment` cada uno con `replicas: 3` y eso da 9 pods
-   Postgres y Kafka corren como `StatefulSet`
-   Consul y Nginx no entran en k8s pq Kubernetes ya descubre servicios con el DNS de los Services. En compose siguen igual
-   gRPC tampoco entra en k8s pa acotar y sigue en el codigo y en compose

```
navegador -> frontend / middleware (port-forward)
middleware --mTLS :8443--> accounts x3 / events x3 / status x3
accounts --> Kafka --> events --> Kafka --> status
todos los pods -> /metrics a Prometheus, trazas a Jaeger, logs json por kubectl logs
```

#### Levantar

Hace falta Docker Desktop y minikube. Un solo comando construye, carga las imagenes, genera los certificados y despliega:

```powershell
.\scripts\k8s-up.ps1
kubectl get pods -n xsiam
```

| Que | Donde |
|---|---|
| Dashboard | `http://localhost:3000` |
| Prometheus | `http://localhost:9090` |
| Jaeger | `http://localhost:16686` |

Pa apagar es `.\scripts\k8s-up.ps1 -Down`. Los manifiestos estan en `k8s/`.

El script registra solo el usuario `analista.demo` con contrasena `demo1234` pa entrar al dashboard. Ojo que `-Down` borra el namespace y con el el volumen de postgres, asi que se pierden los usuarios y los eventos. Al levantar otra vez el script lo crea de nuevo.

#### Descubrimiento

Cada servicio tiene un Service **headless**, osea con `clusterIP: None`. Su nombre en el DNS regresa la IP de cada pod que esta listo. El middleware lo resuelve cada 5s y reparte con el mismo `balancer` round-robin de siempre. Es la misma funcion que antes hacia Consul y solo cambia de donde sale la lista.

Con `DISCOVERY=dns` usa DNS y sin esa variable usa Consul. Los pods se anotan solos en el `/health` de status con su nombre como `service_id`, asi se ve cual replica contesto.

#### mTLS

El middleware le habla a cada pod por https en el `8443` presentando un certificado. Los servicios exigen certificado firmado por la CA del proyecto, TLS 1.3 de minimo y ademas solo aceptan la identidad `middleware`.

-   `k8s/certs.sh` genera la CA y un certificado por servicio con openssl, dentro de un contenedor. Es la misma idea del `K8_Lab` del profe
-   Los servidores llevan `extendedKeyUsage=serverAuth` y el SAN con el nombre del Service. El cliente lleva `clientAuth`
-   Cada certificado vive en un Secret `tls-<servicio>` montado en `/etc/tls`
-   Si `TLS_CERT_DIR` esta puesto y faltan archivos el servicio **se detiene** y no cae a http plano
-   El puerto `9100` va sin TLS y solo sirve `/health` `/heartbeat` y `/metrics`. Hace falta pq kubelet y Prometheus no tienen certificado cliente
-   Con TLS 1.3 el cliente sin certificado no falla al conectar sino en la primera lectura, es normal

Pruebas en Go que arman una PKI en memoria, en `backend/internal/mtls/mtls_test.go`:

```
$ go test -v ./internal/mtls/
--- PASS: TestSinCertificadoFalla
--- PASS: TestCertificadoValidoPasa
--- PASS: TestCertificadoExpiradoFalla
--- PASS: TestOtraCAFalla
--- PASS: TestEKUEquivocadoFalla
--- PASS: TestCNNoAutorizadoRegresa403
PASS
```

#### Observabilidad

| Pilar | Con que | Donde se ve |
|---|---|---|
| Logs | Zap en json con `service` `pod` `trace_id` y `peer_cn` | `kubectl logs -n xsiam <pod>` |
| Metricas | Prometheus, `/metrics` de cada pod en el `9100` | `http://localhost:9090` |
| Trazas | OpenTelemetry mandando a Jaeger | `http://localhost:16686` |

Metricas propias: `http_requests_total` `http_request_duration_seconds` `logins_total` `events_created_total` `kafka_messages_total` y `mtls_handshake_failures_total`. El paquete `internal/obs` es el mismo en los 4 servicios como `consul.go`.

Los `log.Printf` que ya existian salen tambien en json gracias a `zap.RedirectStdLog`, sin reescribir ninguno.

#### Pruebas en el cluster

Todo esto se probo de verdad en minikube. El script `scripts/k8s-demo.ps1` corre los mismos pasos seguidos, y con `-Pause` se detiene en cada uno pa explicar.

**1. Los 9 pods y el reparto entre replicas**

```
$ kubectl get pods -n xsiam
accounts-865944bb69-bqfwx   1/1   Running
accounts-865944bb69-kh65f   1/1   Running
accounts-865944bb69-pcmcf   1/1   Running
events-6fdffdd5b8-...       1/1   Running   x3
status-bdf5c6ff8-...        1/1   Running   x3

# seis consultas a /health, contesta una replica distinta cada vez
  1 -> status-bdf5c6ff8-m842q
  2 -> status-bdf5c6ff8-d47m7
  3 -> status-bdf5c6ff8-dbkvq
  4 -> status-bdf5c6ff8-m842q
  ...
```

**2. mTLS directo a un pod de accounts**

```
a) sin certificado
curl: (56) OpenSSL SSL_read: tlsv13 alert certificate required

b) con el certificado del middleware
{"service_id":"accounts-865944bb69-kh65f","status":"ok"}

c) con el certificado de status, misma CA pero otra identidad
curl: (56) OpenSSL SSL_read: ssl/tls alert bad certificate
```

El `curl.exe` de Windows usa schannel y no acepta certificados pem de cliente. Por eso la prueba se corre con un `curl` de linux dentro de docker.

**3. Login por el middleware y eventos por kafka**

```
login con 'demo1234' -> 200
login con 'mala'     -> 401
#51 login_failed   medium
#50 login_success  low
```

**4. Self-healing**

Se borra un pod de accounts y se siguen haciendo logins. Las 6 peticiones dieron 200 y kubernetes creo otro pod solo.

Antes de arreglarlo una de las 6 se perdia. El middleware tarda hasta 5s en enterarse de que un pod salio del DNS y el pod moria antes. La solucion fue un `preStop` con `sleep 6` en los 3 servicios, pa que el pod siga atendiendo mientras el DNS se actualiza.

**5. Prometheus**

```
destinos arriba: 10 de 10     (los 9 pods y el middleware)
```

**6. Jaeger**

Los 4 servicios mandan trazas. Una traza de login trae un solo `trace_id` con spans de `middleware` y `accounts`.

#### Lo que no se hizo

-   Sin Grafana, las metricas se ven en la UI de Prometheus
-   Las trazas solo cubren http y el `traceparent` no viaja por los mensajes de Kafka
-   Sin mTLS hacia Kafka ni Postgres
-   Sin revocacion ni rotacion de certificados, duran 365 dias
-   Un solo broker de Kafka y con volumen temporal
-   El middleware responde 200 con el cuerpo del error si el cliente manda `Expect: 100-continue`, como hace PowerShell 5.1 por defecto. Los navegadores no lo mandan
