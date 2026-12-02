# k8s-up.ps1 -> levanta todo el proyecto en kubernetes con minikube
#
# uso
#   .\scripts\k8s-up.ps1            construye imagenes, las carga a minikube, aplica y deja los port-forward
#   .\scripts\k8s-up.ps1 -SkipBuild solo aplica y port-forward, cuando no cambiaste codigo
#   .\scripts\k8s-up.ps1 -Down      borra el namespace y para los port-forward
#
# despues
#   dashboard  -> http://localhost:3000
#   middleware -> http://localhost:9000
#   prometheus -> http://localhost:9090
#   jaeger     -> http://localhost:16686

param(
    [switch]$SkipBuild,
    [switch]$Down
)

# Continue y no Stop pq docker y minikube escriben avisos normales en stderr
# y PowerShell 5.1 los trata como error y corta el script
# en su lugar se revisa el codigo de salida de cada paso importante con Ok
$ErrorActionPreference = "Continue"

function Ok($paso) {
    if ($LASTEXITCODE -ne 0) {
        Write-Host "fallo: $paso" -ForegroundColor Red
        exit 1
    }
}
$root = Split-Path -Parent $PSScriptRoot
$minikube = "C:\Program Files\Kubernetes\Minikube\minikube.exe"

# el kubectl de docker desktop es mucho mas viejo que el cluster, mejor el que trae minikube
function K { & $minikube kubectl -- @args }

function Stop-PortForwards {
    Get-CimInstance Win32_Process -Filter "Name = 'minikube.exe' OR Name = 'kubectl.exe'" -ErrorAction SilentlyContinue |
        Where-Object { $_.CommandLine -match "port-forward" } |
        ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }
}

Set-Location $root
Write-Host "== XSIAM-sito en kubernetes ==" -ForegroundColor Magenta

if ($Down) {
    Stop-PortForwards
    K delete namespace xsiam --ignore-not-found
    Write-Host "namespace borrado"
    exit 0
}

cmd /c "docker info >nul 2>&1"
if ($LASTEXITCODE -ne 0) {
    Write-Host "Docker no esta arriba, prende Docker Desktop" -ForegroundColor Red
    exit 1
}

# minikube, si ya esta corriendo no hace nada
$estado = & $minikube status --format "{{.Host}}" 2>$null
if ($estado -ne "Running") {
    Write-Host "arrancando minikube"
    & $minikube start --driver=docker --memory=3072 --cpus=4 --wait=apiserver,system_pods
    Ok "minikube start"
}

if (-not $SkipBuild) {
    Write-Host "construyendo imagenes en docker"
    docker compose build accounts events status middleware frontend
    if ($LASTEXITCODE -ne 0) { Write-Host "fallo el build, repite el comando" -ForegroundColor Red; exit 1 }

    # las imagenes se cargan a minikube desde el docker de la compu
    # asi no se vuelve a bajar nada y es mas rapido que construir adentro
    Write-Host "cargando imagenes a minikube, la primera vez tarda"
    $imagenes = @(
        "distribuido-accounts:latest", "distribuido-events:latest", "distribuido-status:latest",
        "distribuido-middleware:latest", "distribuido-frontend:latest",
        "postgres:16-alpine", "apache/kafka:3.8.0",
        "prom/prometheus:v2.54.1", "jaegertracing/all-in-one:1.62.0"
    )
    foreach ($img in $imagenes) {
        Write-Host "  $img"
        & $minikube image load $img
        Ok "cargar $img"
    }
}

Write-Host "aplicando manifiestos"
K apply -f k8s/00-namespace.yaml
Ok "namespace"

# certificados de mtls, se generan una sola vez y quedan en k8s/certs
# se corre openssl dentro de un contenedor pq en Windows no esta instalado
if (-not (Test-Path "k8s/certs/ca.crt")) {
    Write-Host "generando certificados con openssl"
    New-Item -ItemType Directory -Force k8s/certs | Out-Null
    docker run --rm --entrypoint sh -v "${root}\k8s\certs:/certs" -v "${root}\k8s\certs.sh:/certs.sh:ro" alpine/openssl /certs.sh
    if ($LASTEXITCODE -ne 0) { Write-Host "fallo la generacion de certificados" -ForegroundColor Red; exit 1 }
}

# un Secret por servicio con su certificado, su llave y la CA, como en el flujo del K8_Lab del profe
# se borra el viejo y se crea de nuevo pa que se pueda repetir sin que truene si ya existe
# ojo -> antes se hacia con "create --dry-run | apply -f -" pero en PowerShell la tuberia no llega
# adentro de la funcion K y apply recibia vacio sin avisar, y los pods quedaban esperando el Secret
foreach ($s in "accounts", "events", "status", "middleware") {
    K -n xsiam delete secret "tls-$s" --ignore-not-found | Out-Null
    K -n xsiam create secret generic "tls-$s" `
        --from-file="tls.crt=k8s/certs/$s.crt" `
        --from-file="tls.key=k8s/certs/$s.key" `
        --from-file="ca.crt=k8s/certs/ca.crt"
    Ok "secret tls-$s"
}
K apply -f k8s/10-postgres.yaml -f k8s/20-kafka.yaml -f k8s/50-observability.yaml
Ok "postgres y kafka"
K -n xsiam rollout status statefulset/postgres --timeout=180s
Ok "esperando postgres"
K -n xsiam rollout status statefulset/kafka --timeout=240s
Ok "esperando kafka"
K apply -f k8s/30-services.yaml -f k8s/40-edge.yaml
Ok "servicios"

# si cambiaste el codigo y las imagenes se llaman igual, hay que reiniciar pa que tomen la nueva
if (-not $SkipBuild) {
    K -n xsiam rollout restart deployment accounts events status middleware frontend
}

foreach ($d in "accounts", "events", "status", "middleware", "frontend", "prometheus", "jaeger") {
    K -n xsiam rollout status deployment/$d --timeout=240s
    Ok "esperando $d"
}

Write-Host ""
K -n xsiam get pods -o wide

# port-forward en segundo plano pa poder abrir el dashboard desde la compu
Stop-PortForwards
Start-Process -WindowStyle Hidden -FilePath $minikube -ArgumentList "kubectl", "--", "-n", "xsiam", "port-forward", "svc/middleware", "9000:9000"
Start-Process -WindowStyle Hidden -FilePath $minikube -ArgumentList "kubectl", "--", "-n", "xsiam", "port-forward", "svc/frontend", "3000:3000"
Start-Process -WindowStyle Hidden -FilePath $minikube -ArgumentList "kubectl", "--", "-n", "xsiam", "port-forward", "svc/prometheus", "9090:9090"
Start-Process -WindowStyle Hidden -FilePath $minikube -ArgumentList "kubectl", "--", "-n", "xsiam", "port-forward", "svc/jaeger", "16686:16686"

# usuario pa entrar al dashboard
# la base arranca vacia, y borrar el namespace borra tambien el volumen de postgres
# si ya existe el registro responde 409 y no pasa nada
Start-Sleep -Seconds 5
try {
    Invoke-WebRequest -Uri "http://localhost:9000/api/accounts/register" -Method Post -ContentType "application/json" `
        -Body '{"username":"analista.demo","password":"demo1234"}' -UseBasicParsing -TimeoutSec 10 | Out-Null
    Write-Host "usuario analista.demo creado, contrasena demo1234"
} catch {
    Write-Host "usuario analista.demo ya existia o no se pudo crear, se puede registrar a mano"
}

Write-Host ""
Write-Host "listo" -ForegroundColor Green
Write-Host "  dashboard  http://localhost:3000"
Write-Host "  middleware http://localhost:9000"
Write-Host "  prometheus http://localhost:9090"
Write-Host "  jaeger     http://localhost:16686"
